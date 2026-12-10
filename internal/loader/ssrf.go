package loader

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	maxBodyBytes = 20 << 20 // 20 MiB
	maxRedirects = 5
)

// bodyReadLimit is a package-level variable so tests can override the limit
// without allocating 20 MiB.
var bodyReadLimit int64 = maxBodyBytes

var (
	cgnatPrefix   = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix = netip.MustParsePrefix("0.0.0.0/8")
)

var blockedHostnames = map[string]bool{
	"metadata.google.internal": true,
}

// ValidateURL checks that rawURL uses http or https, has a non-empty host,
// contains no userinfo, and does not reference a blocked hostname or IP literal.
func ValidateURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("blocked URL scheme %q: only http and https are allowed", u.Scheme)
	}

	if u.User != nil {
		return fmt.Errorf("blocked URL: userinfo is not allowed")
	}

	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("blocked URL: empty host")
	}

	normalizedHost := strings.TrimSuffix(strings.ToLower(host), ".")
	if blockedHostnames[normalizedHost] || normalizedHost == "localhost" || strings.HasSuffix(normalizedHost, ".localhost") {
		return fmt.Errorf("blocked address %q: host not allowed", host)
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("blocked address %q: private or reserved IP not allowed", host)
		}
		return nil
	}

	if ip, ok := parseLegacyIPv4(host); ok {
		if isBlockedIP(ip) {
			return fmt.Errorf("blocked address %q: private or reserved IP not allowed", host)
		}
		return nil
	}

	return nil
}

type resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// ValidateURLResolved runs ValidateURL and, for non-IP-literal hostnames, resolves
// the host via r and rejects the URL if resolution fails or any returned IP is blocked.
//
// Residual risk: the SingleFile browser re-resolves the hostname and follows redirects
// itself, so this narrows DNS-rebinding and static-DNS bypasses but does not close them.
func ValidateURLResolved(ctx context.Context, rawURL string, r resolver) error {
	if err := ValidateURL(rawURL); err != nil {
		return err
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if _, ok := parseLegacyIPv4(host); ok {
		return nil
	}

	if r == nil {
		r = net.DefaultResolver
	}
	addrs, err := r.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("blocked address %q: DNS lookup failed: %w", host, err)
	}
	if len(addrs) == 0 {
		return fmt.Errorf("blocked address %q: DNS lookup returned no addresses", host)
	}
	for _, addr := range addrs {
		if isBlockedIP(addr) {
			return fmt.Errorf("blocked address %q: resolves to private or reserved IP %s", host, addr)
		}
	}
	return nil
}

// isBlockedIP reports whether ip falls into loopback, private, link-local,
// unspecified, multicast, CGNAT, or other non-public ranges.
func isBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap().WithZone("")
	return ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsUnspecified() ||
		ip.IsMulticast() ||
		cgnatPrefix.Contains(ip) ||
		thisNetPrefix.Contains(ip)
}

// parseLegacyIPv4 parses non-canonical inet_aton IPv4 literals such as
// decimal (2130706433), octal (0177.0.0.1), hex (0x7f000001), or shorthand (127.1).
func parseLegacyIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}

	vals := make([]uint64, len(parts))
	for i, part := range parts {
		v, ok := parseInetAtonPart(part)
		if !ok {
			return netip.Addr{}, false
		}
		vals[i] = v
	}

	var addr uint32
	switch len(vals) {
	case 1:
		if vals[0] > 0xffffffff {
			return netip.Addr{}, false
		}
		addr = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		addr = uint32((vals[0] << 24) | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		addr = uint32((vals[0] << 24) | (vals[1] << 16) | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		addr = uint32((vals[0] << 24) | (vals[1] << 16) | (vals[2] << 8) | vals[3])
	}

	return netip.AddrFrom4([4]byte{
		byte(addr >> 24),
		byte(addr >> 16),
		byte(addr >> 8),
		byte(addr),
	}), true
}

func parseInetAtonPart(part string) (uint64, bool) {
	if part == "" || strings.ContainsAny(part, "_+-") {
		return 0, false
	}
	if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
		if len(part) <= 2 {
			return 0, false
		}
		v, err := strconv.ParseUint(part[2:], 16, 32)
		return v, err == nil
	}
	if len(part) > 1 && part[0] == '0' {
		v, err := strconv.ParseUint(part[1:], 8, 32)
		return v, err == nil
	}
	v, err := strconv.ParseUint(part, 10, 32)
	return v, err == nil
}

// NewSafeHTTPClient returns an *http.Client that blocks connections to private
// or reserved IP addresses at connect time and validates redirects (capped at 5).
func NewSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("blocked address %q: %w", address, err)
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("blocked address %q: invalid IP: %w", address, err)
			}
			if isBlockedIP(ip) {
				return fmt.Errorf("blocked address %q: private or reserved IP not allowed", address)
			}
			return nil
		},
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialer.DialContext

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			if err := ValidateURL(req.URL.String()); err != nil {
				return fmt.Errorf("blocked redirect target: %w", err)
			}
			return nil
		},
	}
}

func readBodyWithLimit(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds limit of %d bytes", limit)
	}
	return data, nil
}
