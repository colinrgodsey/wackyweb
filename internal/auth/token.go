// Package auth holds the login token, session, and rate-limiting primitives for
// wackyweb's own HTTP surface. None of this talks to wackypub; it is the gate in front
// of the gateway's API routes.
package auth

import (
	"crypto/subtle"
	"fmt"
	"os"
	"strings"
)

// MinTokenLength is the minimum accepted length (in characters, after trimming
// surrounding whitespace) for the UI login token. Thirty-three random bytes encoded
// with base64 (`openssl rand -base64 33`) yields 44 characters (>= 192 bits of entropy).
const MinTokenLength = 32

// LoadToken reads the UI login token from path, refusing world-accessible files and
// tokens shorter than MinTokenLength characters.
func LoadToken(path string) (string, error) {
	token, err := LoadSecretFile(path)
	if err != nil {
		return "", err
	}
	if len(token) < MinTokenLength {
		return "", fmt.Errorf("token file %s contains a token shorter than %d characters (generate one with: openssl rand -base64 33)", path, MinTokenLength)
	}
	return token, nil
}

// LoadSecretFile reads a secret token from path (used for both the login token and the
// remote wackypub bearer token). It refuses non-regular files, empty files, and files
// with any world permission bits set (0o007).
//
// Group permission bits (0o070) are intentionally allowed because Kubernetes kubelet
// applies group-read (e.g. 0440) to mounted Secret volumes when a Pod sets
// securityContext.fsGroup (needed so a mounted writable data volume is writable by the
// non-root UID/GID). On standalone hosts, operators should still use mode 0600 or 0400.
func LoadSecretFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("token file %s must be a regular file", path)
	}
	if m := info.Mode().Perm() & 0o007; m != 0 {
		return "", fmt.Errorf("token file %s is world-accessible (mode 0%o); remove world permissions (e.g. chmod 600) before use", path, info.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token file: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return token, nil
}

// Equal compares a submitted token against the configured one in constant time, so a
// failed login can't be timed to learn how much of the token matched.
func Equal(submitted, configured string) bool {
	if submitted == "" || configured == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(submitted), []byte(configured)) == 1
}
