package security

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const defaultDNSValidationTimeout = 2 * time.Second

// ErrBlockedDestination indicates that a webhook URL or resolved peer IP
// targets a restricted network range or internal hostname.
var ErrBlockedDestination = errors.New("destination address is blocked by SSRF policy")

// Resolver resolves hostnames into IP addresses. *net.Resolver implements this
// interface.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// DestinationOptions configures SSRF validation and transport behavior.
type DestinationOptions struct {
	// AllowPrivate permits private, loopback, link-local, and internal hosts.
	AllowPrivate bool

	// Resolver overrides DNS lookups during validation and dialing.
	// Defaults to net.DefaultResolver when nil.
	Resolver Resolver
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),          // RFC 1122 "this network"
	netip.MustParsePrefix("10.0.0.0/8"),         // RFC 1918 private
	netip.MustParsePrefix("100.64.0.0/10"),      // RFC 6598 shared / CGNAT
	netip.MustParsePrefix("127.0.0.0/8"),        // Loopback
	netip.MustParsePrefix("169.254.0.0/16"),     // Link-local / cloud metadata IMDS
	netip.MustParsePrefix("172.16.0.0/12"),      // RFC 1918 private
	netip.MustParsePrefix("192.0.0.0/24"),       // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),       // TEST-NET-1
	netip.MustParsePrefix("192.168.0.0/16"),     // RFC 1918 private
	netip.MustParsePrefix("198.18.0.0/15"),      // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"),    // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),     // TEST-NET-3
	netip.MustParsePrefix("224.0.0.0/4"),        // Multicast
	netip.MustParsePrefix("240.0.0.0/4"),        // Reserved / broadcast
	netip.MustParsePrefix("255.255.255.255/32"), // Limited broadcast
	netip.MustParsePrefix("::/128"),             // Unspecified
	netip.MustParsePrefix("::1/128"),            // IPv6 loopback
	netip.MustParsePrefix("64:ff9b::/96"),       // NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),     // NAT64 local-use
	netip.MustParsePrefix("100::/64"),           // Discard-only
	netip.MustParsePrefix("2001:2::/48"),        // Benchmarking
	netip.MustParsePrefix("2001:db8::/32"),      // Documentation
	netip.MustParsePrefix("fc00::/7"),           // Unique local IPv6
	netip.MustParsePrefix("fe80::/10"),          // Link-local IPv6
	netip.MustParsePrefix("fec0::/10"),          // Deprecated site-local IPv6
	netip.MustParsePrefix("ff00::/8"),           // Multicast IPv6
}

// ValidateAddr returns an ErrBlockedDestination-wrapped error if addr is
// non-public, scoped, unspecified, loopback, link-local, private, or reserved.
func ValidateAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid IP address", ErrBlockedDestination)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned IP addresses are not permitted", ErrBlockedDestination)
	}

	unmapped := addr.Unmap()
	if !unmapped.IsGlobalUnicast() ||
		unmapped.IsPrivate() ||
		unmapped.IsLoopback() ||
		unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() ||
		unmapped.IsInterfaceLocalMulticast() ||
		unmapped.IsMulticast() ||
		unmapped.IsUnspecified() {
		return fmt.Errorf("%w: non-public IP address", ErrBlockedDestination)
	}

	for _, prefix := range blockedPrefixes {
		if prefix.Contains(unmapped) {
			return fmt.Errorf("%w: restricted IP address range", ErrBlockedDestination)
		}
	}

	return nil
}

// ValidateIPString parses a literal IP string (optionally zoned) and validates
// that it is globally routable.
func ValidateIPString(raw string) error {
	addr, err := netip.ParseAddr(normalizeHost(raw))
	if err != nil {
		return fmt.Errorf("%w: invalid IP address %q", ErrBlockedDestination, raw)
	}
	return ValidateAddr(addr)
}

// IsBlockedHostname reports whether host names a well-known local, mDNS, or
// internal cloud metadata hostname.
func IsBlockedHostname(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return true
	}
	return h == "localhost" ||
		strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" ||
		h == "metadata.goog" ||
		strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".local")
}

// ValidateDestinationURL checks a parsed HTTP(S) destination URL for SSRF
// policy compliance at registration, startup, or claim time.
//
// Literal non-public IPs and blocked internal hostnames are always rejected.
// When DNS resolution succeeds, every returned IP must pass ValidateAddr.
// If DNS resolution fails temporarily (e.g. offline test environments or
// unpropagated hosts), registration is not aborted here; dial-time enforcement
// in NewTransport fails closed if DNS remains unresolvable or resolves to any
// blocked address.
func ValidateDestinationURL(ctx context.Context, u *url.URL, opts DestinationOptions) error {
	if u == nil {
		return errors.New("destination URL is required")
	}
	if opts.AllowPrivate {
		return nil
	}

	host := normalizeHost(u.Hostname())
	if host == "" {
		return errors.New("destination URL host is required")
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if err := ValidateAddr(addr); err != nil {
			return fmt.Errorf(
				"%w: destination URL must not target a private, loopback, or link-local address",
				ErrBlockedDestination,
			)
		}
		return nil
	}

	if IsBlockedHostname(host) {
		return fmt.Errorf(
			"%w: destination URL host must not target a local or internal domain",
			ErrBlockedDestination,
		)
	}

	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	lookupCtx, cancel := withDefaultTimeout(ctx, defaultDNSValidationTimeout)
	defer cancel()

	addrs, err := resolver.LookupNetIP(lookupCtx, "ip", host)
	if err != nil {
		// Defer transient/offline DNS errors to dial time where dialing must
		// resolve a concrete IP and Control rejects any non-public target.
		return nil
	}

	for _, addr := range addrs {
		if err := ValidateAddr(addr); err != nil {
			return fmt.Errorf(
				"%w: destination URL resolves to a private, loopback, or link-local address",
				ErrBlockedDestination,
			)
		}
	}

	return nil
}

// NewTransport constructs an *http.Transport hardened against SSRF and DNS
// rebinding unless opts.AllowPrivate is true.
func NewTransport(opts DestinationOptions) *http.Transport {
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	transport := &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if opts.AllowPrivate {
		transport.Proxy = http.ProxyFromEnvironment
		transport.DialContext = dialer.DialContext
		return transport
	}

	// Enforce SSRF protection at TCP connect time via Control and eliminate
	// HTTP_PROXY / HTTPS_PROXY env bypasses.
	dialer.Control = func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("%w: invalid peer address %q", ErrBlockedDestination, address)
		}
		return ValidateIPString(host)
	}

	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialSSRFGuarded(ctx, dialer, resolver, network, addr)
	}

	return transport
}

func dialSSRFGuarded(
	ctx context.Context,
	dialer *net.Dialer,
	resolver Resolver,
	network, addr string,
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid address %q", ErrBlockedDestination, addr)
	}

	normalized := normalizeHost(host)
	if ipAddr, parseErr := netip.ParseAddr(normalized); parseErr == nil {
		if err := ValidateAddr(ipAddr); err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.Unmap().String(), port))
	}

	if IsBlockedHostname(normalized) {
		return nil, fmt.Errorf("%w: blocked internal hostname %q", ErrBlockedDestination, normalized)
	}

	addrs, err := resolver.LookupNetIP(ctx, ipNetworkForDial(network), normalized)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: normalized, IsNotFound: true}
	}

	// Reject the entire request if any DNS record points to a non-public IP.
	for _, a := range addrs {
		if err := ValidateAddr(a); err != nil {
			return nil, err
		}
	}

	return dialValidatedAddrs(ctx, dialer, network, port, addrs)
}

func dialValidatedAddrs(
	ctx context.Context,
	dialer *net.Dialer,
	network, port string,
	addrs []netip.Addr,
) (net.Conn, error) {
	var lastErr error
	for i, a := range addrs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		attemptCtx := ctx
		var cancel context.CancelFunc
		if len(addrs) > 1 {
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					return nil, context.DeadlineExceeded
				}
				perAddr := remaining / time.Duration(len(addrs)-i)
				if perAddr > 0 {
					attemptCtx, cancel = context.WithTimeout(ctx, perAddr)
				}
			}
		}

		target := net.JoinHostPort(a.Unmap().String(), port)
		conn, err := dialer.DialContext(attemptCtx, network, target)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(strings.ToLower(host))
	return strings.TrimSuffix(h, ".")
}

func ipNetworkForDial(network string) string {
	switch network {
	case "tcp4", "udp4", "ip4":
		return "ip4"
	case "tcp6", "udp6", "ip6":
		return "ip6"
	default:
		return "ip"
	}
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}
