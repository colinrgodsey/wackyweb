// Package httpapi is wackyweb's own HTTP surface: static assets, manifest, /healthz,
// login/logout, push subscription routes, and one route per AgentService RPC the UI
// uses. It is not a generic RPC proxy - there is no route that forwards an arbitrary
// method name, only a fixed, enumerable set of handlers that each call exactly one thing
// on wackyclient.AgentClient.
package httpapi

import (
	"io"
	"net/http"
	"net/netip"
	"os"

	"github.com/colinrgodsey/wackyweb/internal/auth"
	"github.com/colinrgodsey/wackyweb/internal/config"
	"github.com/colinrgodsey/wackyweb/internal/push"
	"github.com/colinrgodsey/wackyweb/internal/wackyclient"
	"github.com/colinrgodsey/wackyweb/internal/webassets"
)

// contentSecurityPolicy enforces offline-only runtime behavior in the browser: scripts,
// styles, fonts, manifest, service worker, and fetch/XHR connections may talk only to
// this origin.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; manifest-src 'self'; worker-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

// Options configures optional gateway settings for reverse-proxy, container, PWA, and
// Web Push deployments.
type Options struct {
	Token            string
	TokenStore       *auth.TokenStore
	ExternalLinks    []config.ExternalLink
	AppName          string
	PublicOrigin     string
	TrustedProxies   []netip.Prefix
	PushSender       *push.Sender
	PushWatcher      *push.Watcher
	LogWriter        io.Writer
	QueueJournalPath string
}

// Server is the HTTP gateway in front of a wackypub stdio-serve or tcp-bridge child.
type Server struct {
	agents         wackyclient.AgentClient
	wsDir          string
	tokens         *auth.TokenStore
	links          []config.ExternalLink
	appName        string
	publicOrigin   string
	trustedProxies []netip.Prefix
	pushSender     *push.Sender
	pushWatcher    *push.Watcher
	logWriter      io.Writer
	sessions       *auth.Sessions
	limiter        *auth.LoginLimiter
	busy           busyCache
	jobs           *jobStore
	journal        *turnJournal
	watches        watchTracker
	spTextCache    scratchpadTextCache
	mux            *http.ServeMux
}

// New builds the gateway. token is the configured login token (read from --token-file by
// the caller); wsDir is handed to wackypub as every request's workspace_dir (empty in
// remote mode); optional external links are served via GET /api/links after login.
func New(agents wackyclient.AgentClient, wsDir, token string, links ...config.ExternalLink) *Server {
	return NewWithOptions(agents, wsDir, Options{
		Token:         token,
		ExternalLinks: links,
	})
}

// NewWithOptions builds the gateway with optional proxy, token-rotation, PWA, and push settings.
func NewWithOptions(agents wackyclient.AgentClient, wsDir string, opts Options) *Server {
	clonedLinks := make([]config.ExternalLink, len(opts.ExternalLinks))
	copy(clonedLinks, opts.ExternalLinks)
	clonedProxies := make([]netip.Prefix, len(opts.TrustedProxies))
	copy(clonedProxies, opts.TrustedProxies)

	sessions := auth.NewSessions()
	tokStore := opts.TokenStore
	if tokStore == nil {
		tokStore = auth.NewStaticTokenStore(opts.Token)
	}
	tokStore.SetOnRotate(sessions.RevokeAll)

	logW := opts.LogWriter
	if logW == nil {
		logW = os.Stderr
	}
	appName := opts.AppName
	if appName == "" {
		appName = config.DefaultAppName
	}

	s := &Server{
		agents:         agents,
		wsDir:          wsDir,
		tokens:         tokStore,
		links:          clonedLinks,
		appName:        appName,
		publicOrigin:   opts.PublicOrigin,
		trustedProxies: clonedProxies,
		pushSender:     opts.PushSender,
		pushWatcher:    opts.PushWatcher,
		logWriter:      logW,
		sessions:       sessions,
		limiter:        auth.NewLoginLimiter(),
	}
	s.mux = http.NewServeMux()
	s.routes()
	s.jobs = newJobStore()
	s.journal = newTurnJournal(opts.QueueJournalPath)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")

	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
		if !s.checkOrigin(r) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	// Liveness probe for containers/orchestrators: no auth required, reveals nothing.
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)

	// Static assets (including index.html at "/", sw.js, icons, and manifest.webmanifest)
	// carry no secrets, so they are served without a session - the login gate is in front
	// of /api/*, not the page shell.
	s.mux.HandleFunc("GET /manifest.webmanifest", s.handleManifest)
	s.mux.Handle("/", webassets.Handler())

	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	s.mux.HandleFunc("GET /api/links", s.requireSession(s.handleLinks))
	s.mux.HandleFunc("GET /api/agents", s.requireSession(s.handleAgents))
	s.mux.HandleFunc("GET /api/agents/busy", s.requireSession(s.handleAgentsBusy))
	s.mux.HandleFunc("GET /api/agents/{id}/history", s.requireSession(s.handleHistory))
	s.mux.HandleFunc("GET /api/agents/{id}/watch", s.requireSession(s.handleWatchSession))
	s.mux.HandleFunc("POST /api/agents/{id}/turns", s.requireSession(s.handleEnqueueTurn))
	s.mux.HandleFunc("GET /api/agents/{id}/turns/waiting", s.requireSession(s.handleWaitingList))
	s.mux.HandleFunc("GET /api/agents/{id}/turns/{job}/events", s.requireSession(s.handleTurnEvents))
	s.mux.HandleFunc("DELETE /api/agents/{id}/turns/{job}", s.requireSession(s.handleWithdrawTurn))
	s.mux.HandleFunc("GET /api/agents/{id}/turns/lost", s.requireSession(s.handleLostTurns))
	s.mux.HandleFunc("DELETE /api/agents/{id}/turns/lost/{job}", s.requireSession(s.handleDismissLost))
	s.mux.HandleFunc("POST /api/agents/{id}/cancel", s.requireSession(s.handleCancelTurn))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads", s.requireSession(s.handleListScratchpads))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads/{entry}", s.requireSession(s.handleGetScratchpad))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads/{entry}/search", s.requireSession(s.handleSearchScratchpad))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads/{entry}/raw", s.requireSession(s.handleGetScratchpadRaw))
	s.mux.HandleFunc("POST /api/agents/{id}/media", s.requireSession(s.handleAddMedia))

	s.mux.HandleFunc("GET /api/push/config", s.requireSession(s.handlePushConfig))
	s.mux.HandleFunc("POST /api/push/subscribe", s.requireSession(s.handlePushSubscribe))
	s.mux.HandleFunc("DELETE /api/push/subscribe", s.requireSession(s.handlePushUnsubscribe))
	s.mux.HandleFunc("POST /api/push/test", s.requireSession(s.handlePushTest))
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

// requireSession rejects a request with no valid session cookie before next runs.
func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.tokens.CheckRotation()
		c, err := r.Cookie(auth.SessionCookieName)
		if err != nil || !s.sessions.Valid(c.Value) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
