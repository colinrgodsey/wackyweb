package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadValidAndStrict(t *testing.T) {
	dir := t.TempDir()
	validPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(validPath, []byte(`{"listen":"192.0.2.10:8787","token_file":"/tmp/tok","workspace":"/tmp/ws","wackypub_bin":"wackypub"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(validPath)
	if err != nil {
		t.Fatalf("Load(valid): %v", err)
	}
	if cfg.Listen != "192.0.2.10:8787" || cfg.TokenFile != "/tmp/tok" || cfg.Workspace != "/tmp/ws" || cfg.WackypubBin != "wackypub" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	// Unknown field must be rejected.
	badKey := filepath.Join(dir, "badkey.json")
	if err := os.WriteFile(badKey, []byte(`{"listn":":8787"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(badKey); err == nil {
		t.Fatal("expected error for unknown JSON key")
	}

	// Trailing garbage must be rejected.
	trailing := filepath.Join(dir, "trailing.json")
	if err := os.WriteFile(trailing, []byte(`{"lan":true} {"extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(trailing); err == nil {
		t.Fatal("expected error for trailing JSON")
	}

	// Valid external_links load cleanly.
	withLinks := filepath.Join(dir, "links.json")
	if err := os.WriteFile(withLinks, []byte(`{"external_links":[{"label":"Offline Docs","url":"http://192.0.2.10:8080"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgLinks, err := Load(withLinks)
	if err != nil {
		t.Fatalf("Load(withLinks): %v", err)
	}
	if len(cfgLinks.ExternalLinks) != 1 || cfgLinks.ExternalLinks[0].Label != "Offline Docs" {
		t.Fatalf("unexpected links: %+v", cfgLinks.ExternalLinks)
	}

	// Invalid external_links (missing label, javascript: scheme, missing host) are rejected.
	for _, raw := range []string{
		`{"external_links":[{"label":"","url":"http://192.0.2.10:8080"}]}`,
		`{"external_links":[{"label":"Bad","url":"javascript:alert(1)"}]}`,
		`{"external_links":[{"label":"Rel","url":"/local"}]}`,
		`{"external_links":[{"label":"Empty","url":""}]}`,
	} {
		p := filepath.Join(dir, "badlink.json")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatalf("expected error for invalid external_links %s", raw)
		}
	}

	// Remote mode + public proxy + data_dir + PWA/push config fields.
	remPath := filepath.Join(dir, "remote.json")
	if err := os.WriteFile(remPath, []byte(`{
		"listen": ":8787",
		"token_file": "/etc/wackyweb/login-token",
		"remote": "wss://bridge.example.test/v1/bridge",
		"remote_token_file": "/etc/wackyweb/remote-token",
		"public_origin": "https://chat.example.test/",
		"trusted_proxies": ["127.0.0.1", "10.0.0.0/8", "::1"],
		"data_dir": "/var/lib/wackyweb",
		"app_name": "my-agents",
		"vapid_subject": "mailto:ops@example.test",
		"push_allow_private_endpoints": true
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	remCfg, err := Load(remPath)
	if err != nil {
		t.Fatalf("Load(remote): %v", err)
	}
	if remCfg.Remote != "wss://bridge.example.test/v1/bridge" || remCfg.PublicOrigin != "https://chat.example.test" || len(remCfg.TrustedProxies) != 3 || remCfg.DataDir != "/var/lib/wackyweb" || remCfg.AppName != "my-agents" || remCfg.VAPIDSubject != "mailto:ops@example.test" || !remCfg.PushAllowPrivateEndpoints {
		t.Fatalf("unexpected remote cfg: %+v", remCfg)
	}

	// Invalid remote / proxy / origin / VAPID / mismatched mTLS pairs are rejected.
	for _, raw := range []string{
		`{"remote":"ftp://bridge.example.test/v1"}`,
		`{"remote":"wss://user:pass@bridge.example.test/v1/bridge"}`,
		`{"remote":"not-a-hostport"}`,
		`{"remote_tls_cert":"/etc/cert.pem"}`,
		`{"public_origin":"https://chat.example.test/subpath"}`,
		`{"trusted_proxies":["not-an-ip"]}`,
		`{"vapid_subject":"http://insecure.example.test"}`,
		`{"vapid_subject":"mailto:no-at-sign"}`,
	} {
		p := filepath.Join(dir, "badrem.json")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatalf("expected error for invalid config %s", raw)
		}
	}
}

func TestApplyEnv(t *testing.T) {
	t.Setenv("WACKYWEB_LISTEN", ":8080")
	t.Setenv("WACKYWEB_TOKEN_FILE", "/etc/wackyweb/token")
	t.Setenv("WACKYWEB_REMOTE", "https://bridge.example.test/v1/rpc")
	t.Setenv("WACKYWEB_REMOTE_TOKEN_FILE", "/etc/wackyweb/remote-token")
	t.Setenv("WACKYWEB_PUBLIC_ORIGIN", "https://chat.example.test/")
	t.Setenv("WACKYWEB_TRUSTED_PROXIES", "127.0.0.1, 10.244.0.0/16")
	t.Setenv("WACKYWEB_DATA_DIR", "/data")
	t.Setenv("WACKYWEB_APP_NAME", "env-agents")
	t.Setenv("WACKYWEB_VAPID_SUBJECT", "https://chat.example.test")
	t.Setenv("WACKYWEB_PUSH_ALLOW_PRIVATE_ENDPOINTS", "true")

	var cfg File
	if err := ApplyEnv(&cfg); err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}
	if cfg.Listen != ":8080" || cfg.Remote != "https://bridge.example.test/v1/rpc" || cfg.PublicOrigin != "https://chat.example.test" || len(cfg.TrustedProxies) != 2 || cfg.DataDir != "/data" || cfg.AppName != "env-agents" || cfg.VAPIDSubject != "https://chat.example.test" || !cfg.PushAllowPrivateEndpoints {
		t.Fatalf("unexpected env cfg: %+v", cfg)
	}
}

func TestResolveListen(t *testing.T) {
	tests := []struct {
		name      string
		cfg       File
		flagL     string
		flagLSet  bool
		flagLAN   bool
		flagLANSt bool
		wantAddr  string
		wantLAN   bool
		wantErr   bool
	}{
		{
			name:     "default stays loopback",
			wantAddr: DefaultListenAddr,
			wantLAN:  false,
		},
		{
			name:      "cli --lan enables wildcard LAN bind",
			flagLAN:   true,
			flagLANSt: true,
			wantAddr:  DefaultLANListenAddr,
			wantLAN:   true,
		},
		{
			name:      "cli --lan=false overrides config lan=true",
			cfg:       File{LAN: true},
			flagLAN:   false,
			flagLANSt: true,
			wantAddr:  DefaultListenAddr,
			wantLAN:   false,
		},
		{
			name:     "cli --listen overrides config lan=true",
			cfg:      File{LAN: true},
			flagL:    "127.0.0.1:9999",
			flagLSet: true,
			wantAddr: "127.0.0.1:9999",
			wantLAN:  false,
		},
		{
			name:     "cli --listen specific LAN IP",
			flagL:    "192.0.2.10:8787",
			flagLSet: true,
			wantAddr: "192.0.2.10:8787",
			wantLAN:  true,
		},
		{
			name:     "config listen loopback",
			cfg:      File{Listen: "localhost:8787"},
			wantAddr: "localhost:8787",
			wantLAN:  false,
		},
		{
			name:     "config listen ipv6 loopback",
			cfg:      File{Listen: "[::1]:8787"},
			wantAddr: "[::1]:8787",
			wantLAN:  false,
		},
		{
			name:     "config lan=true",
			cfg:      File{LAN: true},
			wantAddr: DefaultLANListenAddr,
			wantLAN:  true,
		},
		{
			name:     "config listen 0.0.0.0",
			cfg:      File{Listen: "0.0.0.0:8787"},
			wantAddr: "0.0.0.0:8787",
			wantLAN:  true,
		},
		{
			name:      "cli --lan and --listen conflict",
			flagL:     "192.0.2.10:8787",
			flagLSet:  true,
			flagLAN:   true,
			flagLANSt: true,
			wantErr:   true,
		},
		{
			name:    "config lan and listen conflict",
			cfg:     File{LAN: true, Listen: "192.0.2.10:8787"},
			wantErr: true,
		},
		{
			name:     "invalid listen missing port",
			flagL:    "192.0.2.10",
			flagLSet: true,
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addr, isLAN, err := ResolveListen(tc.cfg, tc.flagL, tc.flagLSet, tc.flagLAN, tc.flagLANSt)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got addr=%q isLAN=%v", addr, isLAN)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if addr != tc.wantAddr || isLAN != tc.wantLAN {
				t.Fatalf("got (%q, %v), want (%q, %v)", addr, isLAN, tc.wantAddr, tc.wantLAN)
			}
		})
	}
}
