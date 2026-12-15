package web

import (
	"container/list"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

const (
	SessionCookieName       = "norisk_session"
	DefaultSessionTTL       = 12 * time.Hour
	preAuthSessionTTL       = 15 * time.Minute
	maxPreAuthSessions      = 2048
	maxAuthSessions         = 256
	defaultSessionCleanTick = 1 * time.Minute
	minSessionCleanTick     = 10 * time.Millisecond
)

// Session represents a server-side browser session.
type Session struct {
	ID            string
	OperatorName  string
	CSRFToken     string
	Authenticated bool
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

// SessionStore stores active sessions in memory with separate bounded pools for
// pre-auth and authenticated sessions, O(1) hot-path eviction, and background TTL cleanup.
type SessionStore struct {
	mu           sync.RWMutex
	preAuth      map[string]*list.Element
	preAuthOrder *list.List
	auth         map[string]*list.Element
	authOrder    *list.List
	ttl          time.Duration
	maxPreAuth   int
	maxAuth      int
	now          func() time.Time
	stopCh       chan struct{}
	doneCh       chan struct{}
	closeOnce    sync.Once
}

// NewSessionStore constructs a bounded in-memory session store with background TTL cleanup.
// Call Close on shutdown to stop the cleanup goroutine and wipe session state.
func NewSessionStore(ttl time.Duration) *SessionStore {
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}

	cleanupInterval := preAuthSessionTTL / 2
	if ttl/2 < cleanupInterval {
		cleanupInterval = ttl / 2
	}
	if cleanupInterval > defaultSessionCleanTick {
		cleanupInterval = defaultSessionCleanTick
	}
	if cleanupInterval < minSessionCleanTick {
		cleanupInterval = minSessionCleanTick
	}

	s := &SessionStore{
		preAuth:      make(map[string]*list.Element),
		preAuthOrder: list.New(),
		auth:         make(map[string]*list.Element),
		authOrder:    list.New(),
		ttl:          ttl,
		maxPreAuth:   maxPreAuthSessions,
		maxAuth:      maxAuthSessions,
		now:          func() time.Time { return time.Now().UTC() },
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	s.startCleanup(cleanupInterval)
	return s
}

func (s *SessionStore) startCleanup(interval time.Duration) {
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

// Close stops the background cleanup goroutine and wipes all sessions from memory.
func (s *SessionStore) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		close(s.stopCh)
		<-s.doneCh
		s.mu.Lock()
		clear(s.preAuth)
		s.preAuthOrder.Init()
		clear(s.auth)
		s.authOrder.Init()
		s.mu.Unlock()
	})
}

// WithClock overrides the clock used for timestamps and expiration checks (intended for tests).
func (s *SessionStore) WithClock(now func() time.Time) *SessionStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now != nil {
		s.now = now
	}
	return s
}

// CreatePreAuth issues a short-lived unauthenticated session carrying a CSRF token for /login.
// Reaching maxPreAuthSessions evicts only the oldest pre-auth session, never authenticated sessions.
func (s *SessionStore) CreatePreAuth() (Session, error) {
	return s.create("", false, preAuthSessionTTL)
}

// CreateAuthenticated issues a new authenticated session for an operator.
func (s *SessionStore) CreateAuthenticated(operatorName string) (Session, error) {
	return s.create(operatorName, true, s.ttl)
}

// RotateToAuthenticated invalidates oldID (preventing session fixation) and creates a new authenticated session.
func (s *SessionStore) RotateToAuthenticated(oldID, operatorName string) (Session, error) {
	id, err := randomHexToken(32)
	if err != nil {
		return Session{}, err
	}
	csrf, err := randomHexToken(32)
	if err != nil {
		return Session{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	sess := Session{
		ID:            id,
		OperatorName:  operatorName,
		CSRFToken:     csrf,
		Authenticated: true,
		CreatedAt:     now,
		ExpiresAt:     now.Add(s.ttl),
	}

	if oldID != "" {
		s.deleteLocked(oldID)
	}
	s.insertAuthLocked(sess)
	return sess, nil
}

// Get retrieves a valid, non-expired session by ID.
func (s *SessionStore) Get(id string) (Session, bool) {
	if id == "" {
		return Session{}, false
	}

	s.mu.RLock()
	elem, ok := s.auth[id]
	if !ok {
		elem, ok = s.preAuth[id]
	}
	var sess Session
	if ok {
		sess = elem.Value.(Session)
	}
	now := s.now()
	s.mu.RUnlock()

	if !ok {
		return Session{}, false
	}
	if !now.Before(sess.ExpiresAt) {
		s.Delete(id)
		return Session{}, false
	}
	return sess, true
}

// Delete removes a session from either pool in O(1) time.
func (s *SessionStore) Delete(id string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	s.deleteLocked(id)
	s.mu.Unlock()
}

// PruneExpired removes all expired sessions from both pools (invoked by the background ticker).
func (s *SessionStore) PruneExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	prunePoolLocked(s.preAuth, s.preAuthOrder, now)
	prunePoolLocked(s.auth, s.authOrder, now)
}

// Counts returns the current number of pre-auth and authenticated sessions.
func (s *SessionStore) Counts() (preAuthCount, authCount int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.preAuth), len(s.auth)
}

// AllSessionIDs returns a snapshot of all currently stored session IDs.
func (s *SessionStore) AllSessionIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.preAuth)+len(s.auth))
	for id := range s.preAuth {
		ids = append(ids, id)
	}
	for id := range s.auth {
		ids = append(ids, id)
	}
	return ids
}

func (s *SessionStore) create(operatorName string, authenticated bool, ttl time.Duration) (Session, error) {
	id, err := randomHexToken(32)
	if err != nil {
		return Session{}, err
	}
	csrf, err := randomHexToken(32)
	if err != nil {
		return Session{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	sess := Session{
		ID:            id,
		OperatorName:  operatorName,
		CSRFToken:     csrf,
		Authenticated: authenticated,
		CreatedAt:     now,
		ExpiresAt:     now.Add(ttl),
	}

	if authenticated {
		s.insertAuthLocked(sess)
	} else {
		s.insertPreAuthLocked(sess)
	}
	return sess, nil
}

func (s *SessionStore) insertPreAuthLocked(sess Session) {
	for len(s.preAuth) >= s.maxPreAuth {
		oldest := s.preAuthOrder.Front()
		if oldest == nil {
			break
		}
		oldSess := oldest.Value.(Session)
		s.preAuthOrder.Remove(oldest)
		delete(s.preAuth, oldSess.ID)
	}
	s.preAuth[sess.ID] = s.preAuthOrder.PushBack(sess)
}

func (s *SessionStore) insertAuthLocked(sess Session) {
	for len(s.auth) >= s.maxAuth {
		oldest := s.authOrder.Front()
		if oldest == nil {
			break
		}
		oldSess := oldest.Value.(Session)
		s.authOrder.Remove(oldest)
		delete(s.auth, oldSess.ID)
	}
	s.auth[sess.ID] = s.authOrder.PushBack(sess)
}

func (s *SessionStore) deleteLocked(id string) {
	if elem, ok := s.auth[id]; ok {
		s.authOrder.Remove(elem)
		delete(s.auth, id)
	}
	if elem, ok := s.preAuth[id]; ok {
		s.preAuthOrder.Remove(elem)
		delete(s.preAuth, id)
	}
}

func prunePoolLocked(pool map[string]*list.Element, order *list.List, now time.Time) {
	for elem := order.Front(); elem != nil; {
		next := elem.Next()
		sess := elem.Value.(Session)
		if !now.Before(sess.ExpiresAt) {
			order.Remove(elem)
			delete(pool, sess.ID)
		}
		elem = next
	}
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
