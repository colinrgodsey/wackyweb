package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"

	"github.com/colinrgodsey/wackyweb/internal/auth"
)

// maxLoginBody bounds the login request body; the token itself is short, so anything
// large is either a mistake or an attempt to waste server time decoding it.
const maxLoginBody = 4 << 10

// handleLogin takes a JSON body {"token":"..."} - never a query string or URL - and, on
// a match, sets an HttpOnly, SameSite=Strict (and Secure on HTTPS) session cookie.
// Failed attempts are rate limited per client address and logged without the token value.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	addr := s.clientAddr(r)
	if retryAfter := s.limiter.RetryAfter(addr); retryAfter > 0 {
		secs := int(math.Ceil(retryAfter.Seconds()))
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		http.Error(w, "too many attempts, try again shortly", http.StatusTooManyRequests)
		return
	}

	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLoginBody)).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if !auth.Equal(body.Token, s.token) {
		failures := s.limiter.Fail(addr)
		fmt.Fprintf(s.logWriter, "wackyweb: failed login attempt from %s (failures=%d)\n", addr, failures)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.limiter.Succeed(addr)

	id, err := s.sessions.Create()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.isHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(auth.SessionTTL.Seconds()),
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleLogout ends the caller's session and clears the cookie.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(auth.SessionCookieName); err == nil {
		s.sessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.isHTTPS(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	w.WriteHeader(http.StatusNoContent)
}
