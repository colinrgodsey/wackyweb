// Package httpapi is wackyweb's own HTTP surface: static assets, /healthz, login/logout,
// and one route per AgentService RPC the UI uses. It is not a generic RPC proxy - there
// is no route that forwards an arbitrary method name, only a fixed, enumerable set of
// handlers that each call exactly one thing on wackyclient.AgentClient.
package httpapi

import (
	"io"
	"net/http"
	"net/netip"
	"os"

	"github.com/colinrgodsey/wackyweb/internal/auth"
	"github.com/colinrgodsey/wackyweb/internal/config"
	"github.com/colinrgodsey/wackyweb/internal/wackyclient"
	"github.com/colinrgodsey/wackyweb/internal/webassets"
)

// contentSecurityPolicy enforces offline-only runtime behavior in the browser: scripts,
// styles, fonts, and fetch/XHR connections may talk only to this origin.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

// Options configures optional gateway settings for reverse-proxy and container deployments.
type Options struct {
	Token          string
	ExternalLinks  []config.ExternalLink
	PublicOrigin   string
	TrustedProxies []netip.Prefix
	LogWriter      io.Writer
}

// Server is the HTTP gateway in front of a wackypub stdio-serve or tcp-bridge child.
type Server struct {
	agents         wackyclient.AgentClient
	wsDir          string
	token          string
	links          []config.ExternalLink
	publicOrigin   string
	trustedProxies []netip.Prefix
	logWriter      io.Writer
	sessions       *auth.Sessions
	limiter        *auth.LoginLimiter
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

// NewWithOptions builds the gateway with optional trusted-proxy and public-origin settings.
func NewWithOptions(agents wackyclient.AgentClient, wsDir string, opts Options) *Server {
	clonedLinks := make([]config.ExternalLink, len(opts.ExternalLinks))
	copy(clonedLinks, opts.ExternalLinks)
	clonedProxies := make([]netip.Prefix, len(opts.TrustedProxies))
	copy(clonedProxies, opts.TrustedProxies)
	logW := opts.LogWriter
	if logW == nil {
		logW = os.Stderr
	}
	s := &Server{
		agents:         agents,
		wsDir:          wsDir,
		token:          opts.Token,
		links:          clonedLinks,
		publicOrigin:   opts.PublicOrigin,
		trustedProxies: clonedProxies,
		logWriter:      logW,
		sessions:       auth.NewSessions(),
		limiter:        auth.NewLoginLimiter(),
	}
	s.mux = http.NewServeMux()
	s.routes()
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

	// Static assets (including index.html at "/") carry no secrets, so they are served
	// without a session - the login gate is in front of /api/*, not the page shell.
	s.mux.Handle("/", webassets.Handler())

	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	s.mux.HandleFunc("GET /api/links", s.requireSession(s.handleLinks))
	s.mux.HandleFunc("GET /api/agents", s.requireSession(s.handleAgents))
	s.mux.HandleFunc("GET /api/agents/{id}/history", s.requireSession(s.handleHistory))
	s.mux.HandleFunc("POST /api/agents/{id}/turns", s.requireSession(s.handleSendTurn))
	s.mux.HandleFunc("POST /api/agents/{id}/cancel", s.requireSession(s.handleCancelTurn))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads", s.requireSession(s.handleListScratchpads))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads/{entry}", s.requireSession(s.handleGetScratchpad))
	s.mux.HandleFunc("GET /api/agents/{id}/scratchpads/{entry}/search", s.requireSession(s.handleSearchScratchpad))
	s.mux.HandleFunc("POST /api/agents/{id}/media", s.requireSession(s.handleAddMedia))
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
		c, err := r.Cookie(auth.SessionCookieName)
		if err != nil || !s.sessions.Valid(c.Value) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
