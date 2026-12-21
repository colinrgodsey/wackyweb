package httpapi

import (
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/colinrgodsey/wackyweb/internal/config"
)

func (s *Server) isTrustedProxy(r *http.Request) bool {
	if len(s.trustedProxies) == 0 {
		return false
	}
	addr, ok := parseRemoteIP(r.RemoteAddr)
	if !ok {
		return false
	}
	for _, pfx := range s.trustedProxies {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// clientAddr returns the best client IP for rate-limiting and logging. Proxy headers
// (CF-Connecting-IP, X-Forwarded-For) are honoured ONLY when the TCP peer is in the
// configured trusted_proxies list; otherwise they are ignored to prevent spoofing.
func (s *Server) clientAddr(r *http.Request) string {
	peer, peerOK := parseRemoteIP(r.RemoteAddr)
	if s.isTrustedProxy(r) {
		if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
			if ip, err := netip.ParseAddr(cf); err == nil {
				return ip.Unmap().String()
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			var firstValid netip.Addr
			for i := len(parts) - 1; i >= 0; i-- {
				raw := strings.TrimSpace(parts[i])
				ip, err := netip.ParseAddr(raw)
				if err != nil {
					continue
				}
				ip = ip.Unmap()
				if !firstValid.IsValid() {
					firstValid = ip
				}
				if !s.addrInTrustedProxies(ip) {
					return ip.String()
				}
			}
			if firstValid.IsValid() {
				return firstValid.String()
			}
		}
	}
	if peerOK {
		return peer.String()
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) addrInTrustedProxies(ip netip.Addr) bool {
	for _, pfx := range s.trustedProxies {
		if pfx.Contains(ip) {
			return true
		}
	}
	return false
}

// isHTTPS reports whether the client reached wackyweb over HTTPS, either directly or
// through a configured trusted proxy that set X-Forwarded-Proto: https.
func (s *Server) isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !s.isTrustedProxy(r) {
		return false
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if idx := strings.IndexByte(proto, ','); idx != -1 {
		proto = proto[:idx]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// checkOrigin enforces Origin/CSRF protection on state-changing requests. Allows only
// the configured public_origin or the local/LAN origin of the request itself.
func (s *Server) checkOrigin(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		return true
	}
	origin, err := config.NormalizeOrigin(rawOrigin)
	if err != nil {
		return false
	}
	if s.publicOrigin != "" && origin == s.publicOrigin {
		return true
	}

	scheme := "http"
	if s.isHTTPS(r) {
		scheme = "https"
	}
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if host == "" {
		return false
	}
	if origin != scheme+"://"+host {
		return false
	}
	if s.publicOrigin != "" {
		return isLANOrLoopbackHostPort(host)
	}
	return true
}

func isLANOrLoopbackHostPort(hostport string) bool {
	h := hostport
	if parsedHost, _, err := net.SplitHostPort(hostport); err == nil {
		h = parsedHost
	} else {
		h = strings.Trim(hostport, "[]")
	}
	if strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(h), ".local") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func parseRemoteIP(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = strings.Trim(remoteAddr, "[]")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
