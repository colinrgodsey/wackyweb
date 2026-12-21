package auth

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"
)

// SessionCookieName is the cookie holding the session id. It is set HttpOnly and
// SameSite=Strict (see httpapi), so page JS never reads it and it is never sent on a
// cross-site request.
const SessionCookieName = "wacky_web_session"

// SessionTTL bounds how long a session survives without a fresh login. There is no
// persistence across restarts by design: restarting the process invalidates every
// session, and that's an acceptable cost for not having a session store to secure.
const SessionTTL = 7 * 24 * time.Hour

// Sessions is an in-memory session store.
type Sessions struct {
	mu   sync.Mutex
	byID map[string]time.Time // session id -> expiry
}

// NewSessions returns an empty session store.
func NewSessions() *Sessions {
	return &Sessions{byID: make(map[string]time.Time)}
}

// Create mints a new session id (32 random bytes) and records its expiry.
func (s *Sessions) Create() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(buf)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.reapLocked()
	s.byID[id] = time.Now().Add(SessionTTL)
	return id, nil
}

// Valid reports whether id is a live, unexpired session.
func (s *Sessions) Valid(id string) bool {
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.byID[id]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.byID, id)
		return false
	}
	return true
}

// Delete ends a session (logout). Deleting an unknown id is a no-op.
func (s *Sessions) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
}

// RevokeAll invalidates every active session (for example when the login token is rotated).
func (s *Sessions) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.byID)
}

// reapLocked drops expired sessions. Called with mu held, opportunistically on Create,
// so the map doesn't grow unbounded without a separate background goroutine.
func (s *Sessions) reapLocked() {
	now := time.Now()
	for id, exp := range s.byID {
		if now.After(exp) {
			delete(s.byID, id)
		}
	}
}
