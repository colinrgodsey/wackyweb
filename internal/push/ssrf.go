package push

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

// blockedPushPrefixes lists non-public IP ranges that are not already covered by
// netip.Addr's IsLoopback / IsPrivate / IsLinkLocal* / IsMulticast / IsUnspecified checks.
var blockedPushPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 "this host on this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // RFC 6598 CGNAT / shared address space
	netip.MustParsePrefix("192.0.0.0/24"),   // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // RFC 1112 reserved / future use
	netip.MustParsePrefix("100::/64"),       // RFC 6666 discard-only
	netip.MustParsePrefix("64:ff9b::/96"),   // RFC 6052 NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"), // RFC 8215 NAT64 local-use prefix
}

// CheckPublicIP refuses loopback, private (RFC 1918 and ULA), link-local, CGNAT,
// unspecified, multicast, and other non-public addresses (including IPv4-mapped IPv6 forms).
func CheckPublicIP(addr netip.Addr) error {
	if !addr.IsValid() {
		return errors.New("push endpoint IP address is invalid")
	}
	if addr.Zone() != "" {
		return fmt.Errorf("push endpoint address %s is not allowed: scoped/link-local address", addr)
	}
	addr = addr.Unmap()
	switch {
	case addr.IsUnspecified():
		return fmt.Errorf("push endpoint address %s is not allowed: unspecified address", addr)
	case addr.IsLoopback():
		return fmt.Errorf("push endpoint address %s is not allowed: loopback address", addr)
	case addr.IsPrivate():
		return fmt.Errorf("push endpoint address %s is not allowed: private address", addr)
	case addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast():
		return fmt.Errorf("push endpoint address %s is not allowed: link-local address", addr)
	case addr.IsMulticast():
		return fmt.Errorf("push endpoint address %s is not allowed: multicast address", addr)
	case !addr.IsGlobalUnicast():
		return fmt.Errorf("push endpoint address %s is not allowed: non-global address", addr)
	}
	for _, pfx := range blockedPushPrefixes {
		if pfx.Contains(addr) {
			return fmt.Errorf("push endpoint address %s is not allowed: reserved range %s", addr, pfx)
		}
	}
	return nil
}

// CheckEndpointHost rejects literal non-public IP addresses and localhost names at
// subscribe time. DNS-resolved hosts are additionally verified at dial time via
// PushDialControl so internal DNS names and DNS rebinding cannot bypass the guard.
func CheckEndpointHost(host string) error {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return errors.New("endpoint host is required")
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return fmt.Errorf("push endpoint host %q is not allowed: loopback host", host)
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return CheckPublicIP(addr)
	}
	return nil
}

// PushDialControl is a net.Dialer Control hook invoked after DNS resolution and before
// connect(), ensuring Web Push deliveries can never dial internal/private addresses.
func PushDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("refusing push connection to unparseable address %q: %w", address, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("refusing push connection to non-IP address %q: %w", host, err)
	}
	return CheckPublicIP(addr)
}

// NewDialer constructs a net.Dialer for Web Push requests. Unless allowPrivate is true,
// PushDialControl refuses any connection whose resolved IP is non-public.
func NewDialer(allowPrivate bool) *net.Dialer {
	d := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if !allowPrivate {
		d.Control = PushDialControl
	}
	return d
}

// NewTransport constructs an http.Transport for Web Push requests. Proxy is explicitly
// nil so HTTP_PROXY / HTTPS_PROXY environment variables cannot bypass the dial-time guard.
func NewTransport(allowPrivate bool) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           NewDialer(allowPrivate).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// NewHTTPClient builds a bounded, non-redirecting, proxy-ignoring HTTP client for Web Push.
func NewHTTPClient(allowPrivate bool) *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: NewTransport(allowPrivate),
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
