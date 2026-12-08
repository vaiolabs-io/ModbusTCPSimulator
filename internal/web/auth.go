package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie   = "mbsim_session"
	sessionLifetime = 12 * time.Hour
	maxSessions     = 256

	failureWindow = time.Minute
	maxFailures   = 10
	maxTrackedIPs = 1024
)

// authenticator checks the shared access token. Browsers trade the token for
// an HttpOnly, SameSite=Strict session cookie; scripts send
// "Authorization: Bearer <token>" on each request.
type authenticator struct {
	tokenHash [sha256.Size]byte
	enabled   bool

	mu       sync.Mutex
	sessions map[string]time.Time   // session id -> expiry
	failures map[string][]time.Time // remote IP -> recent failed attempts
	now      func() time.Time
}

func newAuthenticator(token string) *authenticator {
	return &authenticator{
		tokenHash: sha256.Sum256([]byte(token)),
		enabled:   token != "",
		sessions:  make(map[string]time.Time),
		failures:  make(map[string][]time.Time),
		now:       time.Now,
	}
}

// tokenMatches compares in constant time; hashing first hides the length.
func (a *authenticator) tokenMatches(candidate string) bool {
	sum := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(sum[:], a.tokenHash[:]) == 1
}

func (a *authenticator) authorized(r *http.Request) bool {
	if !a.enabled {
		return true
	}
	if header := r.Header.Get("Authorization"); header != "" {
		scheme, value, ok := strings.Cut(header, " ")
		if ok && strings.EqualFold(scheme, "Bearer") && !a.throttled(r) {
			return a.tokenMatches(strings.TrimSpace(value))
		}
		return false
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	expiry, ok := a.sessions[cookie.Value]
	if !ok {
		return false
	}
	if a.now().After(expiry) {
		delete(a.sessions, cookie.Value)
		return false
	}
	return true
}

func (a *authenticator) newSession() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw)

	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for key, expiry := range a.sessions {
		if now.After(expiry) {
			delete(a.sessions, key)
		}
	}
	// Bound memory: drop the session closest to expiry when full.
	for len(a.sessions) >= maxSessions {
		oldestKey := ""
		var oldest time.Time
		for key, expiry := range a.sessions {
			if oldestKey == "" || expiry.Before(oldest) {
				oldestKey, oldest = key, expiry
			}
		}
		delete(a.sessions, oldestKey)
	}
	a.sessions[id] = now.Add(sessionLifetime)
	return id, nil
}

func (a *authenticator) endSession(r *http.Request) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return
	}
	a.mu.Lock()
	delete(a.sessions, cookie.Value)
	a.mu.Unlock()
}

// throttled reports whether the caller's address has used up its failed
// attempts for the current window.
func (a *authenticator) throttled(r *http.Request) bool {
	ip := remoteIP(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.recentFailuresLocked(ip)) >= maxFailures
}

func (a *authenticator) recordFailure(r *http.Request) {
	ip := remoteIP(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	recent := a.recentFailuresLocked(ip)
	if len(a.failures) >= maxTrackedIPs && len(recent) == 0 {
		// Bound memory under address churn: forget everything and start over.
		a.failures = make(map[string][]time.Time)
	}
	a.failures[ip] = append(recent, a.now())
}

func (a *authenticator) recentFailuresLocked(ip string) []time.Time {
	cutoff := a.now().Add(-failureWindow)
	all := a.failures[ip]
	kept := all[:0]
	for _, at := range all {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	if len(kept) == 0 {
		delete(a.failures, ip)
		return nil
	}
	a.failures[ip] = kept
	return kept
}
