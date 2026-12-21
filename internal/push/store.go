package push

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	subscriptionsFilename = "subscriptions.json"
	maxSubscriptions      = 64
)

// Keys holds the browser-generated ECDH public key and auth secret from PushSubscription.
type Keys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// Subscription is one subscribed browser device stored server-side.
type Subscription struct {
	Endpoint  string    `json:"endpoint"`
	Keys      Keys      `json:"keys"`
	Label     string    `json:"label,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Store persists push subscriptions to <dataDir>/subscriptions.json with mode 0600.
type Store struct {
	mu                    sync.Mutex
	path                  string
	subs                  []Subscription
	allowHTTPURL          bool
	AllowPrivateEndpoints bool
}

// OpenStore loads existing subscriptions from <dataDir>/subscriptions.json (or initializes
// an empty store if the file does not exist yet).
func OpenStore(dataDir string) (*Store, error) {
	if dataDir == "" {
		return nil, errors.New("data directory is required for push subscriptions")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	path := filepath.Join(dataDir, subscriptionsFilename)
	s := &Store{path: path}
	fi, err := os.Stat(path)
	if err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("subscriptions file %s is not a regular file", path)
		}
		// Allow group bits (0o070) for Kubernetes fsGroup PVC mounts; refuse world bits.
		if fi.Mode().Perm()&0o007 != 0 {
			return nil, fmt.Errorf("subscriptions file %s is world-accessible (permissions %04o); remove world permissions (chmod 600)", path, fi.Mode().Perm())
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read subscriptions file: %w", err)
		}
		if len(strings.TrimSpace(string(b))) > 0 {
			if err := json.Unmarshal(b, &s.subs); err != nil {
				return nil, fmt.Errorf("parse subscriptions file: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat subscriptions file: %w", err)
	}
	return s, nil
}

// DecodeBase64URL decodes standard or raw base64url strings as browsers may omit or include padding.
func DecodeBase64URL(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	return base64.RawURLEncoding.DecodeString(s)
}

// ValidateSubscription checks endpoint scheme/host, private-IP policy, and cryptographic
// validity of p256dh + auth.
func ValidateSubscription(sub Subscription, allowHTTP, allowPrivate bool) error {
	ep := strings.TrimSpace(sub.Endpoint)
	if ep == "" || len(ep) > 2048 {
		return errors.New("endpoint is required and must be <= 2048 bytes")
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return errors.New("endpoint must be a valid URL")
	}
	if u.User != nil {
		return errors.New("endpoint must not embed credentials")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return errors.New("endpoint must use https://")
	}
	if !allowPrivate {
		if err := CheckEndpointHost(u.Hostname()); err != nil {
			return err
		}
	}
	pubBytes, err := DecodeBase64URL(sub.Keys.P256DH)
	if err != nil || len(pubBytes) != 65 || pubBytes[0] != 0x04 {
		return errors.New("keys.p256dh must be a 65-byte uncompressed P-256 public key")
	}
	if _, err := ecdh.P256().NewPublicKey(pubBytes); err != nil {
		return fmt.Errorf("invalid keys.p256dh point: %w", err)
	}
	authBytes, err := DecodeBase64URL(sub.Keys.Auth)
	if err != nil || len(authBytes) != 16 {
		return errors.New("keys.auth must be a 16-byte secret")
	}
	return nil
}

// Upsert inserts or updates a subscription keyed by endpoint and persists mode 0600.
func (s *Store) Upsert(sub Subscription) error {
	if err := ValidateSubscription(sub, s.allowHTTPURL, s.AllowPrivateEndpoints); err != nil {
		return err
	}
	sub.Endpoint = strings.TrimSpace(sub.Endpoint)
	sub.Label = trimLabel(sub.Label)
	if sub.CreatedAt.IsZero() {
		sub.CreatedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.subs {
		if s.subs[i].Endpoint == sub.Endpoint {
			sub.CreatedAt = s.subs[i].CreatedAt
			s.subs[i] = sub
			return s.saveLocked()
		}
	}
	if len(s.subs) >= maxSubscriptions {
		// Evict oldest subscription to keep store bounded.
		s.subs = s.subs[1:]
	}
	s.subs = append(s.subs, sub)
	return s.saveLocked()
}

// Delete removes the subscription matching endpoint (no-op if absent).
func (s *Store) Delete(endpoint string) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.subs[:0]
	removed := false
	for _, sub := range s.subs {
		if sub.Endpoint == endpoint {
			removed = true
			continue
		}
		kept = append(kept, sub)
	}
	if !removed {
		return nil
	}
	s.subs = kept
	return s.saveLocked()
}

// Prune removes every subscription whose endpoint is in endpoints.
func (s *Store) Prune(endpoints []string) (int, error) {
	if len(endpoints) == 0 {
		return 0, nil
	}
	drop := make(map[string]struct{}, len(endpoints))
	for _, ep := range endpoints {
		drop[ep] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]Subscription, 0, len(s.subs))
	pruned := 0
	for _, sub := range s.subs {
		if _, ok := drop[sub.Endpoint]; ok {
			pruned++
			continue
		}
		kept = append(kept, sub)
	}
	if pruned == 0 {
		return 0, nil
	}
	s.subs = kept
	return pruned, s.saveLocked()
}

// List returns a snapshot copy of all stored subscriptions.
func (s *Store) List() []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Subscription, len(s.subs))
	copy(out, s.subs)
	return out
}

// Count returns the number of stored subscriptions.
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs)
}

func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(s.subs, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic0600(s.path, b)
}

func trimLabel(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 80 {
		return s[:80]
	}
	return s
}
