// Command wackyweb is a self-contained web UI and installable PWA for talking to
// wackypub agents. It is a gRPC AgentService client of a wackypub child process — either
// a local `wackypub stdio-serve` in a workspace directory or a remote `wackypub
// tcp-bridge` targeting a host:port, wss://.../v1/bridge, or https://.../v1/rpc
// endpoint. It never embeds wackypub's SDK. See README.md for setup.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/colinrgodsey/wackyweb/internal/auth"
	"github.com/colinrgodsey/wackyweb/internal/config"
	"github.com/colinrgodsey/wackyweb/internal/httpapi"
	"github.com/colinrgodsey/wackyweb/internal/push"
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
		configPath       string
		wackypubBin      string
		wsFlag           string
		remoteAddr       string
		remoteTokFile    string
		remoteTLS        bool
		remoteTLSCA      string
		remoteTLSPin     string
		remoteTLSCert    string
		remoteTLSKey     string
		listenAddr       string
		lanBind          bool
		tokenFile        string
		publicOrigin     string
		dataDir          string
		appName          string
		vapidSubject     string
		pushAllowPrivate bool
		healthcheckURL   string
	)
	flag.StringVar(&configPath, "config", "", "optional JSON config file (or set WACKYWEB_CONFIG; CLI flags override config and env)")
	flag.StringVar(&wackypubBin, "wackypub-bin", wackyclient.DefaultWackypubBin, "path to the wackypub binary spawned to serve or bridge the agent protocol")
	flag.StringVar(&wsFlag, "ws", ".", "local wackypub workspace directory (mutually exclusive with --remote)")
	flag.StringVar(&remoteAddr, "remote", "", "remote wackypub tcp-serve address (host:port, wss://host/v1/bridge, or https://host/v1/rpc)")
	flag.StringVar(&remoteTokFile, "remote-token-file", "", "file holding the bearer token for --remote (must not be world-accessible)")
	flag.BoolVar(&remoteTLS, "remote-tls", false, "enable TLS for a host:port --remote using system root CAs")
	flag.StringVar(&remoteTLSCA, "remote-tls-ca", "", "PEM CA file for verifying a host:port --remote")
	flag.StringVar(&remoteTLSPin, "remote-tls-fingerprint", "", "SHA-256 certificate fingerprint for a host:port --remote")
	flag.StringVar(&remoteTLSCert, "remote-tls-cert", "", "PEM client certificate for mTLS against a host:port --remote")
	flag.StringVar(&remoteTLSKey, "remote-tls-key", "", "PEM client key for --remote-tls-cert")
	flag.StringVar(&listenAddr, "listen", config.DefaultListenAddr, "address to serve HTTP on (loopback by default)")
	flag.BoolVar(&lanBind, "lan", false, "bind to all interfaces ("+config.DefaultLANListenAddr+") instead of loopback")
	flag.StringVar(&tokenFile, "token-file", "", "file holding the UI login token (required; >= 32 chars, refused if world-accessible)")
	flag.StringVar(&publicOrigin, "public-origin", "", "optional external https:// origin when served behind a reverse proxy or tunnel")
	flag.StringVar(&dataDir, "data-dir", "", "writable data directory for VAPID keys and push subscriptions (mounted volume in containers)")
	flag.StringVar(&appName, "app-name", "", "application name shown in manifest.webmanifest (default \"wackyweb\")")
	flag.StringVar(&vapidSubject, "vapid-subject", "", "RFC 8292 VAPID subject URI (mailto: or https://) to enable Web Push")
	flag.BoolVar(&pushAllowPrivate, "push-allow-private-endpoints", false, "allow Web Push endpoints on loopback/private addresses (for local testing only; unsafe in production)")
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
	if !seen["app-name"] && cfg.AppName != "" {
		appName = cfg.AppName
	}
	if !seen["vapid-subject"] && cfg.VAPIDSubject != "" {
		vapidSubject = cfg.VAPIDSubject
	}
	if !seen["push-allow-private-endpoints"] {
		pushAllowPrivate = cfg.PushAllowPrivateEndpoints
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
	if vapidSubject != "" {
		if err := config.ValidateVAPIDSubject(vapidSubject); err != nil {
			return fmt.Errorf("vapid-subject: %w", err)
		}
	}

	effectiveListen, isLAN, err := config.ResolveListen(cfg, listenAddr, seen["listen"], lanBind, seen["lan"])
	if err != nil {
		return err
	}

	if tokenFile == "" {
		return fmt.Errorf("--token-file (or WACKYWEB_TOKEN_FILE / config token_file) is required: wackyweb never serves without a configured login token")
	}
	tokenStore, err := auth.NewFileTokenStore(tokenFile, nil)
	if err != nil {
		return err
	}

	if dataDir == "" && configPath != "" && vapidSubject != "" {
		dataDir = filepath.Dir(configPath)
	}
	if vapidSubject != "" && dataDir == "" {
		return fmt.Errorf("--data-dir (or WACKYWEB_DATA_DIR / config data_dir) is required when vapid_subject is set so VAPID keys and subscriptions persist on a writable volume")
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

	// SIGHUP reloads the login token file and revokes all active sessions if changed.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighup:
				rotated, err := tokenStore.Reload()
				if err != nil {
					fmt.Fprintf(os.Stderr, "wackyweb: token reload failed: %v\n", err)
				} else if rotated {
					fmt.Fprintln(os.Stderr, "wackyweb: login token rotated; all active sessions revoked")
				}
			}
		}
	}()

	server, err := wackyclient.SpawnTarget(ctx, wackypubBin, target)
	if err != nil {
		return fmt.Errorf("spawn wackypub client: %w", err)
	}
	defer server.Close()

	var (
		pushSender  *push.Sender
		pushWatcher *push.Watcher
	)
	if vapidSubject != "" {
		vapidKeys, err := push.LoadOrGenerateVAPID(dataDir)
		if err != nil {
			return fmt.Errorf("init VAPID keys: %w", err)
		}
		subStore, err := push.OpenStore(dataDir)
		if err != nil {
			return fmt.Errorf("open push subscriptions: %w", err)
		}
		subStore.AllowPrivateEndpoints = pushAllowPrivate
		pushSender = push.NewSenderWithOptions(vapidKeys, subStore, vapidSubject, push.SenderOptions{
			AllowPrivateEndpoints: pushAllowPrivate,
		})
		pushWatcher = push.NewWatcher(server, wsDir, pushSender)
		pushWatcher.Start(ctx)
		defer pushWatcher.Wait()
	}

	queueJournal := ""
	if dataDir != "" {
		queueJournal = filepath.Join(dataDir, "queue-journal.jsonl")
	} else if home, herr := os.UserHomeDir(); herr == nil {
		queueJournal = filepath.Join(home, ".wackyweb", "queue-journal.jsonl")
	}
	gateway := httpapi.NewWithOptions(server, wsDir, httpapi.Options{
		TokenStore:       tokenStore,
		ExternalLinks:    cfg.ExternalLinks,
		AppName:          appName,
		PublicOrigin:     publicOrigin,
		TrustedProxies:   trustedProxies,
		PushSender:       pushSender,
		PushWatcher:      pushWatcher,
		QueueJournalPath: queueJournal,
	})

	lis, err := net.Listen("tcp", effectiveListen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", effectiveListen, err)
	}
	scope := "loopback"
	if isLAN {
		scope = "network, token auth enabled"
	}
	pushNote := "push disabled (set vapid_subject to enable)"
	if pushSender != nil {
		pushNote = fmt.Sprintf("push enabled (%d subscriptions)", pushSender.Store.Count())
		if pushAllowPrivate {
			pushNote = fmt.Sprintf("push enabled (%d subscriptions; WARNING: private endpoints allowed)", pushSender.Store.Count())
		}
	}
	fmt.Fprintf(os.Stderr, "wackyweb: listening on %s (%s; %s; %s)\n", lis.Addr(), scope, pushNote, targetDesc)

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
