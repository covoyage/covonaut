package util

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var specialPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// Policy controls outbound URL and IP validation.
type Policy struct {
	AllowHTTP     bool
	AllowPrivate  bool
	AllowUserInfo bool
	AllowedHosts  []string
	MaxRedirects  int
	ErrorPrefix   string
}

func (p Policy) prefix() string {
	if p.ErrorPrefix != "" {
		return p.ErrorPrefix
	}
	return "safenet"
}

// IsPublicIP reports whether addr is a globally routable unicast IP address
// outside private, loopback, link-local, unspecified, multicast, CGNAT, and
// other special-purpose ranges.
func IsPublicIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Zone() != "" {
		return false
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, p := range specialPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// IsAllowedIP checks addr against policy.
func (p Policy) IsAllowedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.Zone() != "" && !p.AllowPrivate {
		return false
	}
	if p.AllowPrivate {
		return true
	}
	return IsPublicIP(addr)
}

// IsAllowedNetIP converts a net.IP and validates it against policy.
func (p Policy) IsAllowedNetIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return p.IsAllowedIP(addr)
}

// IsMetadataIP reports whether addr is a known cloud metadata address.
func IsMetadataIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	return addr == netip.MustParseAddr("169.254.169.254") ||
		addr == netip.MustParseAddr("100.100.100.200") ||
		addr == netip.MustParseAddr("fd00:ec2::254")
}

// ParseIPOrLegacy parses standard IPv4/IPv6 literals plus non-canonical IPv4
// encodings such as decimal integers (2130706433), hex (0x7f000001), octal
// (0177.0.0.1), and shortened dotted forms (127.1).
func ParseIPOrLegacy(host string) (netip.Addr, bool) {
	host = strings.TrimSpace(host)
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap(), true
	}
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	vals := make([]uint64, len(parts))
	for i, part := range parts {
		if part == "" {
			return netip.Addr{}, false
		}
		v, err := strconv.ParseUint(part, 0, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var ip uint32
	switch len(vals) {
	case 1:
		ip = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

// IsLocalHostname reports whether host is a local/metadata hostname alias.
func IsLocalHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" ||
		h == "metadata.goog"
}

// CheckURL validates scheme, authority, host allowlist, and literal IP rules.
func (p Policy) CheckURL(target *url.URL) error {
	if target == nil {
		return fmt.Errorf("%s: nil URL", p.prefix())
	}
	scheme := strings.ToLower(target.Scheme)
	if scheme != "https" && !(scheme == "http" && p.AllowHTTP) {
		return fmt.Errorf("%s: HTTPS is required", p.prefix())
	}
	host := target.Hostname()
	if host == "" || (!p.AllowUserInfo && target.User != nil) {
		return fmt.Errorf("%s: invalid URL authority", p.prefix())
	}
	if len(p.AllowedHosts) > 0 {
		allowed := false
		for _, h := range p.AllowedHosts {
			if strings.EqualFold(h, host) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("%s: host %q is not allowed", p.prefix(), host)
		}
	}
	if !p.AllowPrivate {
		if IsLocalHostname(host) {
			return fmt.Errorf("%s: non-public host is forbidden", p.prefix())
		}
		if addr, ok := ParseIPOrLegacy(host); ok && !p.IsAllowedIP(addr) {
			return fmt.Errorf("%s: non-public address is forbidden", p.prefix())
		}
	}
	return nil
}

// DialContext resolves host, checks every returned IP against policy, and dials
// the validated IP directly (preventing DNS rebinding).
func (p Policy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	var addresses []netip.Addr
	if addr, ok := ParseIPOrLegacy(host); ok {
		addresses = []netip.Addr{addr}
	} else {
		if !p.AllowPrivate && IsLocalHostname(host) {
			return nil, fmt.Errorf("%s: non-public host is forbidden", p.prefix())
		}
		addresses, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("%s: host has no addresses", p.prefix())
	}
	for _, ip := range addresses {
		if !p.IsAllowedIP(ip) {
			return nil, fmt.Errorf("%s: DNS resolved to a forbidden address", p.prefix())
		}
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range addresses {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// NewTransport creates an HTTP transport enforcing policy with Proxy disabled
// when AllowPrivate is false so proxy servers cannot bypass IP checks.
func (p Policy) NewTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if !p.AllowPrivate {
		t.Proxy = nil
	}
	t.DialContext = p.DialContext
	if t.ResponseHeaderTimeout == 0 {
		t.ResponseHeaderTimeout = 60 * time.Second
	}
	return t
}

// NewHTTPClient creates an HTTP client enforcing policy and redirect checks.
func (p Policy) NewHTTPClient(timeout time.Duration) *http.Client {
	maxRedirects := p.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = 5
	}
	return &http.Client{
		Transport: p.NewTransport(),
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("%s: redirect limit exceeded", p.prefix())
			}
			if err := p.CheckURL(req.URL); err != nil {
				return err
			}
			if len(via) > 0 && !EqualOrigin(via[len(via)-1].URL, req.URL) {
				StripAuthHeaders(req.Header)
			}
			return nil
		},
	}
}

// NewStreamHTTPClient returns an HTTP client tuned for SSE/streaming responses:
// connection, TLS handshake, and response header timeouts are bounded, while
// Client.Timeout is left at 0 so long-lived streams are not killed mid-body.
func NewStreamHTTPClient(headerTimeout time.Duration) *http.Client {
	if headerTimeout <= 0 {
		headerTimeout = 60 * time.Second
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 10 * time.Second
	t.ResponseHeaderTimeout = headerTimeout
	return &http.Client{
		Transport:     t,
		CheckRedirect: StripAuthOnCrossHostRedirect,
	}
}

// StripAuthOnCrossHostRedirect strips credential headers when redirecting
// across origins and limits redirects to 10 hops.
func StripAuthOnCrossHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if len(via) > 0 && !EqualOrigin(via[len(via)-1].URL, req.URL) {
		StripAuthHeaders(req.Header)
	}
	return nil
}

// StripAuthHeaders removes common auth credential headers.
func StripAuthHeaders(h http.Header) {
	if h == nil {
		return
	}
	for _, key := range []string{
		"Authorization",
		"Proxy-Authorization",
		"X-Api-Key",
		"X-Goog-Api-Key",
		"Cookie",
		"Mcp-Session-Id",
		"Mcp-Protocol-Version",
		"Last-Event-Id",
	} {
		h.Del(key)
	}
}

// Origin returns the normalized scheme://host[:port] origin for u.
func Origin(u *url.URL) string {
	if u == nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

// EqualOrigin reports whether a and b share the same normalized origin.
func EqualOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return Origin(a) == Origin(b)
}
