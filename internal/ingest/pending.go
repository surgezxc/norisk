package ingest

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"sync"
	"time"

	"norisk/internal/domain"
)

const (
	DefaultPendingTTL        = 10 * time.Minute
	defaultMaxPendingEntries = 16
	defaultCleanupInterval   = 1 * time.Minute
	minCleanupInterval       = 10 * time.Millisecond
)

var (
	ErrPendingNotFound        = errors.New("pending import token not found")
	ErrPendingExpired         = errors.New("pending import token expired")
	ErrPendingSessionMismatch = errors.New("pending import token belongs to another session")
	ErrPendingStale           = errors.New("database changed since snapshot was paused for confirmation")
)

// PendingImport stores an in-memory parsed CSV snapshot awaiting operator confirmation.
// Raw CSV bytes with PII are never written to disk.
type PendingImport struct {
	SessionID          string
	Snapshot           *domain.ParsedSnapshot
	Source             string
	AsOf               time.Time
	BaseScoreRunID     int64
	PrevActiveCount    int
	MissingActiveCount int
	ControlPercent     *int
	CreatedAt          time.Time
	ExpiresAt          time.Time
}

// PendingStore is a thread-safe bounded in-memory store for awaiting_confirm snapshots
// with background TTL cleanup to avoid keeping expired PII in memory.
type PendingStore struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	entries    map[string]PendingImport
	stopCh     chan struct{}
	doneCh     chan struct{}
	closeOnce  sync.Once
}

// NewPendingStore creates a PendingStore with the given TTL and starts background expiration cleanup.
// Call Close when shutting down to stop the cleanup goroutine and release any buffered snapshots.
func NewPendingStore(ttl time.Duration) *PendingStore {
	if ttl <= 0 {
		ttl = DefaultPendingTTL
	}
	cleanupInterval := ttl / 2
	if cleanupInterval > defaultCleanupInterval {
		cleanupInterval = defaultCleanupInterval
	}
	if cleanupInterval < minCleanupInterval {
		cleanupInterval = minCleanupInterval
	}

	s := &PendingStore{
		ttl:        ttl,
		maxEntries: defaultMaxPendingEntries,
		now:        func() time.Time { return time.Now().UTC() },
		entries:    make(map[string]PendingImport),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	s.startCleanup(cleanupInterval)
	return s
}

func (s *PendingStore) startCleanup(interval time.Duration) {
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		defer close(s.doneCh)
		for {
			select {
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.PruneExpired()
			}
		}
	}()
}

// Close stops the background cleanup goroutine and wipes all buffered snapshots from RAM.
func (s *PendingStore) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
		s.mu.Lock()
		clear(s.entries)
		s.mu.Unlock()
	})
}

// PruneExpired removes all expired snapshots from memory immediately.
func (s *PendingStore) PruneExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(s.now().UTC())
}

// Len returns the number of currently buffered pending snapshots.
func (s *PendingStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// WithClock overrides the clock used for expiration checks (intended for tests).
func (s *PendingStore) WithClock(now func() time.Time) *PendingStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now != nil {
		s.now = now
	}
	return s
}

// Put stores a parsed snapshot in memory and returns a cryptographically random one-time token.
func (s *PendingStore) Put(sessionID string, entry PendingImport) (string, error) {
	token, err := generateRandomToken(32)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	s.pruneExpiredLocked(now)

	// Enforce max 1 pending snapshot per session: a new upload replaces the previous one.
	if sessionID != "" {
		for k, v := range s.entries {
			if subtle.ConstantTimeCompare([]byte(v.SessionID), []byte(sessionID)) == 1 {
				delete(s.entries, k)
			}
		}
	}

	for len(s.entries) >= s.maxEntries {
		// Evict oldest entry to keep RAM bounded (max 16 globally).
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, v := range s.entries {
			if first || v.CreatedAt.Before(oldestTime) || (v.CreatedAt.Equal(oldestTime) && k < oldestKey) {
				oldestKey = k
				oldestTime = v.CreatedAt
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.entries, oldestKey)
	}

	entry.SessionID = sessionID
	entry.CreatedAt = now
	entry.ExpiresAt = now.Add(s.ttl)
	s.entries[token] = entry
	return token, nil
}

// Consume validates and atomically removes a pending import bound to sessionID.
func (s *PendingStore) Consume(token, sessionID string) (PendingImport, error) {
	if token == "" {
		return PendingImport{}, ErrPendingNotFound
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now().UTC()
	entry, ok := s.entries[token]
	if !ok {
		s.pruneExpiredLocked(now)
		return PendingImport{}, ErrPendingNotFound
	}

	if now.After(entry.ExpiresAt) {
		delete(s.entries, token)
		s.pruneExpiredLocked(now)
		return PendingImport{}, ErrPendingExpired
	}

	if subtle.ConstantTimeCompare([]byte(entry.SessionID), []byte(sessionID)) != 1 {
		return PendingImport{}, ErrPendingSessionMismatch
	}

	delete(s.entries, token)
	s.pruneExpiredLocked(now)
	return entry, nil
}

// DeleteBySession removes all pending snapshots owned by the specified session (e.g., on logout).
func (s *PendingStore) DeleteBySession(sessionID string) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.entries {
		if subtle.ConstantTimeCompare([]byte(v.SessionID), []byte(sessionID)) == 1 {
			delete(s.entries, k)
		}
	}
}

// PurgeExternalID immediately removes all buffered pending snapshots containing externalID (152-FZ).
func (s *PendingStore) PurgeExternalID(externalID string) {
	if s == nil || externalID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, entry := range s.entries {
		if entry.Snapshot == nil {
			continue
		}
		found := false
		for _, acc := range entry.Snapshot.Accounts {
			if acc.ExternalID == externalID {
				found = true
				break
			}
		}
		if found {
			entry.Snapshot.Accounts = nil
			entry.Snapshot.ServicesByID = nil
			entry.Snapshot = nil
			s.entries[k] = entry
			delete(s.entries, k)
		}
	}
}

// Clear wipes all buffered pending snapshots across all sessions (e.g., on demo reset).
func (s *PendingStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.entries)
}

func (s *PendingStore) pruneExpiredLocked(now time.Time) {
	for k, v := range s.entries {
		if now.After(v.ExpiresAt) {
			delete(s.entries, k)
		}
	}
}

func generateRandomToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
