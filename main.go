// Command wackyweb is a self-contained web UI for talking to wackypub agents.
// It is a gRPC AgentService client of a wackypub child process — either a local
// `wackypub stdio-serve` in a workspace directory or a remote `wackypub tcp-bridge`
// targeting a host:port, wss://.../v1/bridge, or https://.../v1/rpc endpoint.
// It never embeds wackypub's SDK. See README.md for setup.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/colinrgodsey/wackyweb/internal/auth"
	"github.com/colinrgodsey/wackyweb/internal/config"
	"github.com/colinrgodsey/wackyweb/internal/httpapi"
	"github.com/colinrgodsey/wackyweb/internal/wackyclient"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "wackyweb:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath     string
		wackypubBin    string
		wsFlag         string
		remoteAddr     string
		remoteTokFile  string
		remoteTLS      bool
		remoteTLSCA    string
		remoteTLSPin   string
		remoteTLSCert  string
		remoteTLSKey   string
		listenAddr     string
		lanBind        bool
		tokenFile      string
		publicOrigin   string
		dataDir        string
		healthcheckURL string
	)
	flag.StringVar(&configPath, "config", "", "optional JSON config file (or set WACKYWEB_CONFIG; CLI flags override config and env)")
	flag.StringVar(&wackypubBin, "wackypub-bin", wackyclient.DefaultWackypubBin, "path to the wackypub binary spawned to serve or bridge the agent protocol")
	flag.StringVar(&wsFlag, "ws", ".", "local wackypub workspace directory (mutually exclusive with --remote)")
	flag.StringVar(&remoteAddr, "remote", "", "remote wackypub tcp-serve address (host:port, wss://host/v1/bridge, or https://host/v1/rpc)")
	flag.StringVar(&remoteTokFile, "remote-token-file", "", "file holding the bearer token for --remote (must not be accessible by other users)")
	flag.BoolVar(&remoteTLS, "remote-tls", false, "enable TLS for a host:port --remote using system root CAs")
	flag.StringVar(&remoteTLSCA, "remote-tls-ca", "", "PEM CA file for verifying a host:port --remote")
	flag.StringVar(&remoteTLSPin, "remote-tls-fingerprint", "", "SHA-256 certificate fingerprint for a host:port --remote")
	flag.StringVar(&remoteTLSCert, "remote-tls-cert", "", "PEM client certificate for mTLS against a host:port --remote")
	flag.StringVar(&remoteTLSKey, "remote-tls-key", "", "PEM client key for --remote-tls-cert")
	flag.StringVar(&listenAddr, "listen", config.DefaultListenAddr, "address to serve HTTP on (loopback by default)")
	flag.BoolVar(&lanBind, "lan", false, "bind to all interfaces ("+config.DefaultLANListenAddr+") instead of loopback")
	flag.StringVar(&tokenFile, "token-file", "", "file holding the UI login token (required; refused if accessible by other users)")
	flag.StringVar(&publicOrigin, "public-origin", "", "optional external https:// origin when served behind a reverse proxy or tunnel")
	flag.StringVar(&dataDir, "data-dir", "", "optional writable data directory for persisted state (e.g. volume mount in containers)")
	flag.StringVar(&healthcheckURL, "healthcheck", "", "probe a running wackyweb /healthz URL and exit 0 if healthy (for distroless container HEALTHCHECK)")
	flag.Parse()

	if healthcheckURL != "" {
		return runHealthcheck(healthcheckURL)
	}

	seen := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) { seen[f.Name] = true })

	if !seen["config"] {
		if envCfg := os.Getenv("WACKYWEB_CONFIG"); envCfg != "" {
			configPath = envCfg
		}
	}

	var cfg config.File
	if configPath != "" {
		var err error
		cfg, err = config.Load(configPath)
		if err != nil {
			return err
		}
	}
	if err := config.ApplyEnv(&cfg); err != nil {
		return fmt.Errorf("environment config: %w", err)
	}

	if !seen["token-file"] && cfg.TokenFile != "" {
		tokenFile = cfg.TokenFile
	}
	if !seen["wackypub-bin"] && cfg.WackypubBin != "" {
		wackypubBin = cfg.WackypubBin
	}
	if !seen["remote"] && cfg.Remote != "" {
		remoteAddr = cfg.Remote
	}
	if !seen["remote-token-file"] && cfg.RemoteTokenFile != "" {
		remoteTokFile = cfg.RemoteTokenFile
	}
	if !seen["remote-tls"] {
		remoteTLS = cfg.RemoteTLS
	}
	if !seen["remote-tls-ca"] && cfg.RemoteTLSCA != "" {
		remoteTLSCA = cfg.RemoteTLSCA
	}
	if !seen["remote-tls-fingerprint"] && cfg.RemoteTLSFingerprint != "" {
		remoteTLSPin = cfg.RemoteTLSFingerprint
	}
	if !seen["remote-tls-cert"] && cfg.RemoteTLSCert != "" {
		remoteTLSCert = cfg.RemoteTLSCert
	}
	if !seen["remote-tls-key"] && cfg.RemoteTLSKey != "" {
		remoteTLSKey = cfg.RemoteTLSKey
	}
	if !seen["public-origin"] && cfg.PublicOrigin != "" {
		publicOrigin = cfg.PublicOrigin
	}
	if !seen["data-dir"] && cfg.DataDir != "" {
		dataDir = cfg.DataDir
	}

	wsExplicit := seen["ws"]
	if !wsExplicit && cfg.Workspace != "" {
		wsFlag = cfg.Workspace
		wsExplicit = true
	}

	if publicOrigin != "" {
		norm, err := config.NormalizeOrigin(publicOrigin)
		if err != nil {
			return fmt.Errorf("public-origin: %w", err)
		}
		publicOrigin = norm
	}

	effectiveListen, isLAN, err := config.ResolveListen(cfg, listenAddr, seen["listen"], lanBind, seen["lan"])
	if err != nil {
		return err
	}

	if tokenFile == "" {
		return fmt.Errorf("--token-file (or WACKYWEB_TOKEN_FILE / config token_file) is required: wackyweb never serves without a configured login token")
	}
	token, err := auth.LoadToken(tokenFile)
	if err != nil {
		return err
	}

	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return fmt.Errorf("prepare data-dir %s: %w", dataDir, err)
		}
	}

	trustedProxies, err := config.ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return fmt.Errorf("trusted_proxies: %w", err)
	}

	var (
		target     wackyclient.Target
		wsDir      string
		targetDesc string
	)
	if remoteAddr != "" {
		if wsExplicit {
			return fmt.Errorf("--remote and --ws (or config workspace) are mutually exclusive")
		}
		if err := config.ValidateRemote(remoteAddr); err != nil {
			return fmt.Errorf("remote: %w", err)
		}
		if (remoteTLSCert == "") != (remoteTLSKey == "") {
			return fmt.Errorf("--remote-tls-cert and --remote-tls-key must be set together")
		}
		if remoteTokFile != "" {
			// Verify permissions & non-empty content up front; pass only the path to tcp-bridge.
			if _, err := auth.LoadSecretFile(remoteTokFile); err != nil {
				return fmt.Errorf("remote %w", err)
			}
		}
		target = wackyclient.Target{
			Remote:         remoteAddr,
			TokenFile:      remoteTokFile,
			TLS:            remoteTLS,
			TLSCA:          remoteTLSCA,
			TLSFingerprint: remoteTLSPin,
			TLSCert:        remoteTLSCert,
			TLSKey:         remoteTLSKey,
		}
		targetDesc = "remote " + remoteAddr
	} else {
		wsDir, err = wackyclient.ResolveWorkspaceDir(wsFlag, wsExplicit)
		if err != nil {
			return fmt.Errorf("resolve workspace: %w", err)
		}
		target = wackyclient.Target{WorkspaceDir: wsDir}
		targetDesc = "workspace " + wsDir
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	server, err := wackyclient.SpawnTarget(ctx, wackypubBin, target)
	if err != nil {
		return fmt.Errorf("spawn wackypub client: %w", err)
	}
	defer server.Close()

	gateway := httpapi.NewWithOptions(server, wsDir, httpapi.Options{
		Token:          token,
		ExternalLinks:  cfg.ExternalLinks,
		PublicOrigin:   publicOrigin,
		TrustedProxies: trustedProxies,
	})

	lis, err := net.Listen("tcp", effectiveListen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", effectiveListen, err)
	}
	scope := "loopback"
	if isLAN {
		scope = "network, token auth enabled"
	}
	fmt.Fprintf(os.Stderr, "wackyweb: listening on %s (%s; %s)\n", lis.Addr(), scope, targetDesc)

	httpServer := &http.Server{
		Handler:           gateway,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.Serve(lis) }()

	select {
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "wackyweb: shutting down")
		shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shCancel()
		return httpServer.Shutdown(shCtx)
	case err := <-errCh:
		return err
	}
}

func runHealthcheck(targetURL string) error {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(targetURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s returned HTTP %d", targetURL, resp.StatusCode)
	}
	return nil
}
