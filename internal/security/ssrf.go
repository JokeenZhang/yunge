package security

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

const (
	// MaxRedirects limits HTTP redirects followed per fetch.
	MaxRedirects = 5
)

var (
	// ErrBlockedIP is returned when a dial target resolves to a disallowed address range.
	ErrBlockedIP = errors.New("blocked destination IP address")
	// ErrTooManyRedirects is returned when a request exceeds MaxRedirects hops.
	ErrTooManyRedirects = errors.New("too many redirects")
	// ErrDisallowedScheme is returned for non-http(s) URLs.
	ErrDisallowedScheme = errors.New("disallowed URL scheme")
)

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// IsBlockedIP reports whether addr belongs to loopback, private, link-local,
// CGNAT, multicast, broadcast, unspecified, or documentation ranges.
func IsBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	unmapped := addr.Unmap()
	if unmapped.IsLoopback() ||
		unmapped.IsPrivate() ||
		unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() ||
		unmapped.IsMulticast() ||
		unmapped.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(unmapped) {
			return true
		}
	}
	return false
}

// ValidateTargetAddress checks a host:port socket address string used by net.Dialer.Control.
func ValidateTargetAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid address %q", ErrBlockedIP, address)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: unparseable IP %q", ErrBlockedIP, host)
	}
	if IsBlockedIP(addr) {
		return fmt.Errorf("%w: %s", ErrBlockedIP, addr.String())
	}
	return nil
}

// ValidateURLScheme allows only http and https URLs.
func ValidateURLScheme(scheme string) error {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "http", "https":
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrDisallowedScheme, scheme)
	}
}

// NewSafeTransport creates an http.Transport enforcing socket-level SSRF checks
// right before connect inside net.Dialer.Control (immune to DNS rebinding).
func NewSafeTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			return ValidateTargetAddress(address)
		},
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
	}
}

// NewSafeHTTPClient returns an HTTP client enforcing socket-level SSRF protection
// and hop-by-hop redirect validation up to MaxRedirects.
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: NewSafeTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= MaxRedirects {
				return fmt.Errorf("%w: exceeded %d hops", ErrTooManyRedirects, MaxRedirects)
			}
			if err := ValidateURLScheme(req.URL.Scheme); err != nil {
				return err
			}
			// Reject embedded credentials on redirect targets to prevent secret leakage or auth confusion.
			if req.URL.User != nil {
				return fmt.Errorf("%w: redirect URL must not contain embedded credentials", ErrDisallowedScheme)
			}
			// Also pre-validate literal IP redirects before dialing.
			if addr, err := netip.ParseAddr(req.URL.Hostname()); err == nil && IsBlockedIP(addr) {
				return fmt.Errorf("%w: redirect to %s", ErrBlockedIP, addr.String())
			}
			return nil
		},
	}
}
