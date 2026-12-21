package web

import (
	"container/list"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	defaultLoginMaxFailures     = 10
	defaultLoginRateWindow      = 5 * time.Minute
	defaultLoginMaxTrackedIPs   = 4096
	defaultRateLimiterCleanTick = 1 * time.Minute
	minRateLimiterCleanTick     = 10 * time.Millisecond
)

type rateLimitEntry struct {
	key      string
	failures []time.Time
	lastSeen time.Time
}

// loginRateLimiter is a thread-safe, memory-bounded sliding-window rate limiter
// for failed POST /login attempts keyed by client IP.
type loginRateLimiter struct {
	mu          sync.Mutex
	maxFailures int
	window      time.Duration
	maxEntries  int
	now         func() time.Time
	entries     map[string]*list.Element
	order       *list.List
	stopCh      chan struct{}
	doneCh      chan struct{}
	closeOnce   sync.Once
}

func newLoginRateLimiter(maxFailures int, window time.Duration, maxEntries int) *loginRateLimiter {
	if maxFailures <= 0 {
		maxFailures = defaultLoginMaxFailures
	}
	if window <= 0 {
		window = defaultLoginRateWindow
	}
	if maxEntries <= 0 {
		maxEntries = defaultLoginMaxTrackedIPs
	}

	cleanupInterval := window / 2
	if cleanupInterval > defaultRateLimiterCleanTick {
		cleanupInterval = defaultRateLimiterCleanTick
	}
	if cleanupInterval < minRateLimiterCleanTick {
		cleanupInterval = minRateLimiterCleanTick
	}

	l := &loginRateLimiter{
		maxFailures: maxFailures,
		window:      window,
		maxEntries:  maxEntries,
		now:         func() time.Time { return time.Now().UTC() },
		entries:     make(map[string]*list.Element),
		order:       list.New(),
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	l.startCleanup(cleanupInterval)
	return l
}

func (l *loginRateLimiter) startCleanup(interval time.Duration) {
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		defer close(l.doneCh)
		for {
			select {
			case <-l.stopCh:
				return
			case <-ticker.C:
				l.PruneExpired()
			}
		}
	}()
}

// Close stops the background cleanup goroutine and releases tracked IP state.
func (l *loginRateLimiter) Close() {
	if l == nil {
		return
	}
	l.closeOnce.Do(func() {
		close(l.stopCh)
		<-l.doneCh
		l.mu.Lock()
		clear(l.entries)
		l.order.Init()
		l.mu.Unlock()
	})
}

// Allow checks whether key may attempt login right now.
// When blocked, retryAfter indicates how long until the oldest failure leaves the window.
func (l *loginRateLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	elem, ok := l.entries[key]
	if !ok {
		return true, 0
	}

	now := l.now()
	ent := elem.Value.(*rateLimitEntry)
	ent.failures = pruneTimestamps(ent.failures, now.Add(-l.window))
	if len(ent.failures) == 0 {
		l.order.Remove(elem)
		delete(l.entries, key)
		return true, 0
	}

	if len(ent.failures) >= l.maxFailures {
		retryAfter := ent.failures[0].Add(l.window).Sub(now)
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter
	}
	return true, 0
}

// AllowAndRecord atomically checks whether key is within the sliding-window
// limit and, if allowed, records the current event timestamp.
func (l *loginRateLimiter) AllowAndRecord(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-l.window)

	if elem, ok := l.entries[key]; ok {
		ent := elem.Value.(*rateLimitEntry)
		ent.failures = pruneTimestamps(ent.failures, cutoff)
		if len(ent.failures) >= l.maxFailures {
			retryAfter := ent.failures[0].Add(l.window).Sub(now)
			if retryAfter < time.Second {
				retryAfter = time.Second
			}
			return false, retryAfter
		}
		ent.failures = append(ent.failures, now)
		ent.lastSeen = now
		l.order.MoveToBack(elem)
		return true, 0
	}

	for len(l.entries) >= l.maxEntries {
		oldest := l.order.Front()
		if oldest == nil {
			break
		}
		oldEnt := oldest.Value.(*rateLimitEntry)
		l.order.Remove(oldest)
		delete(l.entries, oldEnt.key)
	}

	ent := &rateLimitEntry{
		key:      key,
		failures: []time.Time{now},
		lastSeen: now,
	}
	l.entries[key] = l.order.PushBack(ent)
	return true, 0
}

// RecordFailure records a failed login attempt for key and returns the current
// failure count within the active window.
func (l *loginRateLimiter) RecordFailure(key string) int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-l.window)

	if elem, ok := l.entries[key]; ok {
		ent := elem.Value.(*rateLimitEntry)
		ent.failures = append(pruneTimestamps(ent.failures, cutoff), now)
		ent.lastSeen = now
		l.order.MoveToBack(elem)
		return len(ent.failures)
	}

	for len(l.entries) >= l.maxEntries {
		oldest := l.order.Front()
		if oldest == nil {
			break
		}
		oldEnt := oldest.Value.(*rateLimitEntry)
		l.order.Remove(oldest)
		delete(l.entries, oldEnt.key)
	}

	ent := &rateLimitEntry{
		key:      key,
		failures: []time.Time{now},
		lastSeen: now,
	}
	l.entries[key] = l.order.PushBack(ent)
	return 1
}

// Reset clears recorded failures for key after a successful authentication.
func (l *loginRateLimiter) Reset(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if elem, ok := l.entries[key]; ok {
		l.order.Remove(elem)
		delete(l.entries, key)
	}
}

// PruneExpired removes entries whose failures have all aged out of the window.
func (l *loginRateLimiter) PruneExpired() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := l.now().Add(-l.window)
	for elem := l.order.Front(); elem != nil; {
		next := elem.Next()
		ent := elem.Value.(*rateLimitEntry)
		ent.failures = pruneTimestamps(ent.failures, cutoff)
		if len(ent.failures) == 0 {
			l.order.Remove(elem)
			delete(l.entries, ent.key)
		}
		elem = next
	}
}

// Len returns the number of currently tracked IP entries.
func (l *loginRateLimiter) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

func pruneTimestamps(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && !ts[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	if idx == len(ts) {
		return ts[:0]
	}
	copy(ts, ts[idx:])
	return ts[:len(ts)-idx]
}

func retryAfterSeconds(d time.Duration) int {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 1 {
		return 1
	}
	return secs
}

// clientIPFromRemoteAddr extracts the host part from r.RemoteAddr without trusting
// client-spoofable forwarding headers.
func clientIPFromRemoteAddr(r *http.Request) string {
	raw := strings.TrimSpace(r.RemoteAddr)
	if raw == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(raw); err == nil && host != "" {
		return host
	}
	return raw
}

// clientIPFromRequest extracts the client IP for rate limiting.
// When r.RemoteAddr is not in trustedProxies (including when trustedProxies is empty),
// X-Forwarded-For and X-Real-IP are ignored completely.
// When r.RemoteAddr is a trusted proxy, X-Forwarded-For is scanned from right to left
// to return the rightmost untrusted IP, falling back to X-Real-IP and finally RemoteAddr.
func clientIPFromRequest(r *http.Request, trustedProxies []netip.Prefix) string {
	remoteStr := clientIPFromRemoteAddr(r)
	remoteAddr, err := netip.ParseAddr(remoteStr)
	if err != nil {
		return remoteStr
	}
	remoteAddr = remoteAddr.Unmap()

	if len(trustedProxies) == 0 || !isTrustedProxy(remoteAddr, trustedProxies) {
		return remoteAddr.String()
	}

	var xffParts []string
	for _, hdr := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(hdr, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				xffParts = append(xffParts, trimmed)
			}
		}
	}
	for i := len(xffParts) - 1; i >= 0; i-- {
		ip, err := netip.ParseAddr(xffParts[i])
		if err != nil {
			break
		}
		ip = ip.Unmap()
		if !isTrustedProxy(ip, trustedProxies) {
			return ip.String()
		}
	}

	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		if ip, err := netip.ParseAddr(realIP); err == nil {
			ip = ip.Unmap()
			if !isTrustedProxy(ip, trustedProxies) {
				return ip.String()
			}
		}
	}

	return remoteAddr.String()
}

func isTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
