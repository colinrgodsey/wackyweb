// Package push implements RFC 8291 (aes128gcm payload encryption), RFC 8292 (VAPID
// ES256 authentication), subscription storage, push delivery with 404/410 pruning, and
// a background session watcher for completed agent turns — using only the Go standard
// library.
package push

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const (
	vapidFilename = "vapid.json"
	vapidJWTTTL   = 12 * time.Hour
)

// VAPIDKeys holds the P-256 keypair used to sign RFC 8292 VAPID Authorization headers.
// Key material is persisted only to a mode-0600 file and is never logged.
type VAPIDKeys struct {
	PublicKey  string `json:"public_key"`  // 65-byte uncompressed P-256 point, base64url unpadded
	PrivateKey string `json:"private_key"` // 32-byte P-256 scalar, base64url unpadded

	priv *ecdsa.PrivateKey
}

// GenerateVAPID creates a new P-256 VAPID keypair in memory.
func GenerateVAPID() (*VAPIDKeys, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate P-256 key: %w", err)
	}
	ecdhKey, err := priv.ECDH()
	if err != nil {
		return nil, fmt.Errorf("convert P-256 key: %w", err)
	}
	return &VAPIDKeys{
		PublicKey:  base64.RawURLEncoding.EncodeToString(ecdhKey.PublicKey().Bytes()),
		PrivateKey: base64.RawURLEncoding.EncodeToString(ecdhKey.Bytes()),
		priv:       priv,
	}, nil
}

// LoadOrGenerateVAPID loads <dataDir>/vapid.json if it exists (refusing overly broad
// permissions), or generates and atomically writes a fresh mode-0600 keypair on first run.
func LoadOrGenerateVAPID(dataDir string) (*VAPIDKeys, error) {
	if dataDir == "" {
		return nil, errors.New("data directory is required for VAPID keys")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	path := filepath.Join(dataDir, vapidFilename)
	fi, err := os.Stat(path)
	if err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("VAPID key file %s is not a regular file", path)
		}
		// Allow group bits (0o070) because Kubernetes fsGroup on a mounted PVC may add
		// group permissions on restart; still refuse any world-accessible file (0o007).
		if fi.Mode().Perm()&0o007 != 0 {
			return nil, fmt.Errorf("VAPID key file %s is world-accessible (permissions %04o); remove world permissions (chmod 600)", path, fi.Mode().Perm())
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read VAPID key file: %w", err)
		}
		var keys VAPIDKeys
		if err := json.Unmarshal(raw, &keys); err != nil {
			return nil, fmt.Errorf("parse VAPID key file: %w", err)
		}
		if err := keys.hydrate(); err != nil {
			return nil, fmt.Errorf("invalid VAPID key file: %w", err)
		}
		return &keys, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat VAPID key file: %w", err)
	}

	keys, err := GenerateVAPID()
	if err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if err := writeFileAtomic0600(path, data); err != nil {
		return nil, fmt.Errorf("write VAPID key file: %w", err)
	}
	return keys, nil
}

func (k *VAPIDKeys) hydrate() error {
	privBytes, err := base64.RawURLEncoding.DecodeString(k.PrivateKey)
	if err != nil || len(privBytes) != 32 {
		return errors.New("private_key must be a 32-byte base64url P-256 scalar")
	}
	priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), privBytes)
	if err != nil {
		return fmt.Errorf("parse P-256 private key: %w", err)
	}
	pubBytes, err := priv.PublicKey.Bytes()
	if err != nil {
		return fmt.Errorf("encode P-256 public key: %w", err)
	}
	wantPub := base64.RawURLEncoding.EncodeToString(pubBytes)
	if k.PublicKey != "" && k.PublicKey != wantPub {
		return errors.New("public_key does not match private_key")
	}
	k.PublicKey = wantPub
	k.priv = priv
	return nil
}

// AuthorizationHeader signs an RFC 8292 VAPID ES256 JWT for endpoint and subject,
// returning the full HTTP Authorization header value: "vapid t=<jwt>, k=<pub>".
func (k *VAPIDKeys) AuthorizationHeader(endpoint, subject string, now time.Time) (string, error) {
	if k == nil || k.priv == nil {
		return "", errors.New("VAPID keys not initialized")
	}
	if subject == "" {
		return "", errors.New("VAPID subject is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid push endpoint URL")
	}
	aud := u.Scheme + "://" + u.Host

	hdrJSON := `{"typ":"JWT","alg":"ES256"}`
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{
		Aud: aud,
		Exp: now.Add(vapidJWTTTL).Unix(),
		Sub: subject,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." +
		base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, digest[:])
	if err != nil {
		return "", fmt.Errorf("sign VAPID JWT: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])

	jwt := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	return "vapid t=" + jwt + ", k=" + k.PublicKey, nil
}

func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
