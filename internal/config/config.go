// Package config loads wackyweb's optional JSON configuration file and resolves
// listen/bind, local/remote wackypub target, proxy, and storage settings with safe
// defaults (loopback unless explicitly overridden).
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	// DefaultListenAddr binds loopback only so the server is never exposed beyond the
	// local host by accident.
	DefaultListenAddr = "127.0.0.1:8787"

	// DefaultLANListenAddr is the wildcard bind used when the operator opts into
	// non-loopback exposure via --lan or {"lan": true} without naming an interface.
	DefaultLANListenAddr = ":8787"

	// DefaultAppName is used in manifest.webmanifest when app_name is not configured.
	DefaultAppName = "wackyweb"
)

// ExternalLink is an operator-configured shortcut (for example, a local offline
// library or companion tool) shown in the UI navigation after login.
type ExternalLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// File holds optional operator configuration stored outside the repository. CLI flags
// explicitly passed on the command line override values from this file and env vars.
type File struct {
	Listen                    string         `json:"listen,omitempty"`
	LAN                       bool           `json:"lan,omitempty"`
	TokenFile                 string         `json:"token_file,omitempty"`
	Workspace                 string         `json:"workspace,omitempty"`
	Remote                    string         `json:"remote,omitempty"`
	RemoteTokenFile           string         `json:"remote_token_file,omitempty"`
	RemoteTLS                 bool           `json:"remote_tls,omitempty"`
	RemoteTLSCA               string         `json:"remote_tls_ca,omitempty"`
	RemoteTLSFingerprint      string         `json:"remote_tls_fingerprint,omitempty"`
	RemoteTLSCert             string         `json:"remote_tls_cert,omitempty"`
	RemoteTLSKey              string         `json:"remote_tls_key,omitempty"`
	WackypubBin               string         `json:"wackypub_bin,omitempty"`
	PublicOrigin              string         `json:"public_origin,omitempty"`
	TrustedProxies            []string       `json:"trusted_proxies,omitempty"`
	DataDir                   string         `json:"data_dir,omitempty"`
	AppName                   string         `json:"app_name,omitempty"`
	VAPIDSubject              string         `json:"vapid_subject,omitempty"`
	PushAllowPrivateEndpoints bool           `json:"push_allow_private_endpoints,omitempty"`
	ExternalLinks             []ExternalLink `json:"external_links,omitempty"`
}

// Load reads and strictly decodes a JSON configuration file. Unknown fields are rejected
// so a typo in a key name fails at startup rather than silently falling back to defaults.
func Load(path string) (File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return File{}, fmt.Errorf("reading config file: %w", err)
	}
	var cfg File
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return File{}, fmt.Errorf("parsing config file %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return File{}, fmt.Errorf("parsing config file %s: unexpected trailing data", path)
	}
	if err := Validate(&cfg); err != nil {
		return File{}, fmt.Errorf("config file %s: %w", path, err)
	}
	return cfg, nil
}

// ApplyEnv overlays optional WACKYWEB_* environment variables onto cfg and validates
// the result. Explicit CLI flags still take precedence over env vars.
func ApplyEnv(cfg *File) error {
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_LISTEN")); v != "" {
		cfg.Listen = v
		cfg.LAN = false
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_LAN")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("WACKYWEB_LAN: %w", err)
		}
		cfg.LAN = b
		if b {
			cfg.Listen = ""
		}
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_TOKEN_FILE")); v != "" {
		cfg.TokenFile = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_WORKSPACE")); v != "" {
		cfg.Workspace = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE")); v != "" {
		cfg.Remote = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE_TOKEN_FILE")); v != "" {
		cfg.RemoteTokenFile = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE_TLS")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("WACKYWEB_REMOTE_TLS: %w", err)
		}
		cfg.RemoteTLS = b
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE_TLS_CA")); v != "" {
		cfg.RemoteTLSCA = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE_TLS_FINGERPRINT")); v != "" {
		cfg.RemoteTLSFingerprint = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE_TLS_CERT")); v != "" {
		cfg.RemoteTLSCert = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_REMOTE_TLS_KEY")); v != "" {
		cfg.RemoteTLSKey = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_WACKYPUB_BIN")); v != "" {
		cfg.WackypubBin = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_PUBLIC_ORIGIN")); v != "" {
		cfg.PublicOrigin = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_TRUSTED_PROXIES")); v != "" {
		var list []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				list = append(list, p)
			}
		}
		cfg.TrustedProxies = list
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_DATA_DIR")); v != "" {
		cfg.DataDir = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_APP_NAME")); v != "" {
		cfg.AppName = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_VAPID_SUBJECT")); v != "" {
		cfg.VAPIDSubject = v
	}
	if v := strings.TrimSpace(os.Getenv("WACKYWEB_PUSH_ALLOW_PRIVATE_ENDPOINTS")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("WACKYWEB_PUSH_ALLOW_PRIVATE_ENDPOINTS: %w", err)
		}
		cfg.PushAllowPrivateEndpoints = b
	}
	return Validate(cfg)
}

// Validate normalizes and validates operator-supplied fields on cfg.
func Validate(cfg *File) error {
	if err := ValidateLinks(cfg.ExternalLinks); err != nil {
		return err
	}
	if cfg.PublicOrigin != "" {
		norm, err := NormalizeOrigin(cfg.PublicOrigin)
		if err != nil {
			return fmt.Errorf("public_origin: %w", err)
		}
		cfg.PublicOrigin = norm
	}
	if len(cfg.TrustedProxies) > 0 {
		if _, err := ParseTrustedProxies(cfg.TrustedProxies); err != nil {
			return fmt.Errorf("trusted_proxies: %w", err)
		}
	}
	if cfg.Remote != "" {
		if err := ValidateRemote(cfg.Remote); err != nil {
			return fmt.Errorf("remote: %w", err)
		}
	}
	if (cfg.RemoteTLSCert == "") != (cfg.RemoteTLSKey == "") {
		return fmt.Errorf("remote_tls_cert and remote_tls_key must be set together")
	}
	if cfg.VAPIDSubject != "" {
		if err := ValidateVAPIDSubject(cfg.VAPIDSubject); err != nil {
			return fmt.Errorf("vapid_subject: %w", err)
		}
	}
	return nil
}

// ValidateVAPIDSubject verifies s is a valid RFC 8292 VAPID subject URI: either a
// mailto: address or an https:// URL.
func ValidateVAPIDSubject(s string) error {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "mailto:") {
		addr := strings.TrimPrefix(s, "mailto:")
		if addr == "" || !strings.Contains(addr, "@") || strings.ContainsAny(addr, " \t\r\n") {
			return fmt.Errorf("mailto: subject must include an email address")
		}
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("must be a mailto: address or an https:// URL")
	}
	return nil
}

// ValidateRemote accepts the same remote forms supported by `wackypub tcp-bridge`:
// host:port, wss://host/path (or ws://), and https://host/path (or http://).
func ValidateRemote(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Errorf("empty remote address")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return fmt.Errorf("invalid remote URL %q", raw)
		}
		switch u.Scheme {
		case "wss", "ws", "https", "http":
			if u.User != nil {
				return fmt.Errorf("remote URL must not embed credentials; use --remote-token-file")
			}
			return nil
		default:
			return fmt.Errorf("unsupported remote scheme %q (expected wss, https, or host:port)", u.Scheme)
		}
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" || port == "" {
		return fmt.Errorf("must be host:port, wss://..., or https://... (got %q)", raw)
	}
	return nil
}

// NormalizeOrigin verifies raw is an http:// or https:// origin with a host and no path,
// query, fragment, or userinfo, returning the canonical scheme://host form.
func NormalizeOrigin(raw string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("must be a valid http:// or https:// origin")
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("must contain only scheme and host (no path, query, fragment, or credentials)")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// ParseTrustedProxies parses IP addresses (treated as /32 or /128) and CIDR prefixes.
func ParseTrustedProxies(entries []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(entries))
	for i, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil, fmt.Errorf("[%d]: empty entry", i)
		}
		if strings.Contains(s, "/") {
			pfx, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("[%d] %q: %w", i, raw, err)
			}
			out = append(out, pfx.Masked())
			continue
		}
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("[%d] %q: %w", i, raw, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// ValidateLinks ensures every configured external link has a non-empty label and an
// http:// or https:// URL with a host, rejecting script/data schemes and malformed URLs.
func ValidateLinks(links []ExternalLink) error {
	for i, l := range links {
		if strings.TrimSpace(l.Label) == "" {
			return fmt.Errorf("external_links[%d]: label is required", i)
		}
		raw := strings.TrimSpace(l.URL)
		if raw == "" {
			return fmt.Errorf("external_links[%d] (%q): url is required", i, l.Label)
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("external_links[%d] (%q): url must be a valid http:// or https:// URL", i, l.Label)
		}
	}
	return nil
}

// ResolveListen determines the effective listen address and whether it exposes the server
// beyond loopback. Explicit CLI flags override config file values.
func ResolveListen(cfg File, flagListen string, flagListenSet, flagLAN, flagLANSet bool) (addr string, isLAN bool, err error) {
	if flagListenSet && flagLANSet && flagLAN {
		return "", false, fmt.Errorf("--lan and --listen are mutually exclusive; specify only one")
	}
	if !flagListenSet && !flagLANSet && cfg.LAN && cfg.Listen != "" {
		return "", false, fmt.Errorf("config sets both \"lan\" and \"listen\"; specify only one")
	}

	switch {
	case flagListenSet:
		addr = flagListen
	case flagLANSet:
		if flagLAN {
			addr = DefaultLANListenAddr
		} else {
			addr = DefaultListenAddr
		}
	case cfg.Listen != "":
		addr = cfg.Listen
	case cfg.LAN:
		addr = DefaultLANListenAddr
	default:
		addr = DefaultListenAddr
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false, fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if port == "" {
		return "", false, fmt.Errorf("invalid listen address %q: port is required", addr)
	}
	return addr, !IsLoopbackHost(host), nil
}

// IsLoopbackHost reports whether host refers exclusively to the local loopback interface.
// An empty host (as in ":8787"), "0.0.0.0", "::", and any LAN IP return false.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
