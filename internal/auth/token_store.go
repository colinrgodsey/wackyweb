package auth

import (
	"os"
	"sync"
	"time"
)

// TokenStore holds the active login token and optionally tracks a mode-0600 token file
// so rotating the file on disk (or sending SIGHUP) immediately switches the accepted
// token and invokes onRotate to revoke all existing sessions.
type TokenStore struct {
	mu       sync.Mutex
	token    string
	path     string
	modTime  time.Time
	size     int64
	onRotate func()
}

// NewStaticTokenStore returns a TokenStore backed by an in-memory token string.
func NewStaticTokenStore(token string) *TokenStore {
	return &TokenStore{token: token}
}

// NewFileTokenStore loads the initial token from path (enforcing 0600 permissions) and
// records its stat metadata so subsequent rotations are detected automatically.
func NewFileTokenStore(path string, onRotate func()) (*TokenStore, error) {
	tok, err := LoadToken(path)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return &TokenStore{
		token:    tok,
		path:     path,
		modTime:  fi.ModTime(),
		size:     fi.Size(),
		onRotate: onRotate,
	}, nil
}

// SetOnRotate sets or replaces the callback fired when a token rotation is detected.
func (ts *TokenStore) SetOnRotate(fn func()) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.onRotate = fn
}

// CheckRotation stats the token file (if file-backed) and reloads when modified.
// Returns true if the token value actually changed.
func (ts *TokenStore) CheckRotation() bool {
	ts.mu.Lock()
	if ts.path == "" {
		ts.mu.Unlock()
		return false
	}
	fi, err := os.Stat(ts.path)
	if err != nil {
		ts.mu.Unlock()
		return false
	}
	if fi.ModTime().Equal(ts.modTime) && fi.Size() == ts.size {
		ts.mu.Unlock()
		return false
	}
	path := ts.path
	ts.mu.Unlock()

	tok, err := LoadToken(path)
	if err != nil {
		// Keep previous valid token rather than failing open if an operator is mid-edit
		// or accidentally loosened permissions.
		return false
	}

	ts.mu.Lock()
	changed := !Equal(tok, ts.token)
	ts.token = tok
	ts.modTime = fi.ModTime()
	ts.size = fi.Size()
	cb := ts.onRotate
	ts.mu.Unlock()

	if changed && cb != nil {
		cb()
	}
	return changed
}

// Reload forces a re-read of the backing token file (e.g. on SIGHUP). Returns an error
// if the file cannot be read or fails the 0600 permission check.
func (ts *TokenStore) Reload() (rotated bool, err error) {
	ts.mu.Lock()
	path := ts.path
	ts.mu.Unlock()
	if path == "" {
		return false, nil
	}
	tok, err := LoadToken(path)
	if err != nil {
		return false, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	ts.mu.Lock()
	changed := !Equal(tok, ts.token)
	ts.token = tok
	ts.modTime = fi.ModTime()
	ts.size = fi.Size()
	cb := ts.onRotate
	ts.mu.Unlock()

	if changed && cb != nil {
		cb()
	}
	return changed, nil
}

// Equal compares candidate against the currently active token in constant time, first
// checking for any on-disk rotation.
func (ts *TokenStore) Equal(candidate string) bool {
	ts.CheckRotation()
	ts.mu.Lock()
	active := ts.token
	ts.mu.Unlock()
	return Equal(candidate, active)
}
