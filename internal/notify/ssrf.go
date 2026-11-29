package notify

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// webhookTimeout bounds a single outbound delivery attempt, HTTP or SMTP.
// Mail shares it so a stalled dial or SMTP conversation returns an error
// to DeliverOnce instead of wedging the worker that holds leadership.
const webhookTimeout = 10 * time.Second

// SSRF guard for outbound webhooks (Day 11). Without it a tenant could point
// a webhook at 169.254.169.254 (cloud metadata), the container network, or
// an internal service and turn quikticket into a proxy. Two layers:
//
//   - ValidateWebhookURL at upsert time: rejects junk schemes, userinfo, and
//     literal private hosts so operators get an immediate, actionable error.
//   - ssrfGuardedClient at dial time: resolves the hostname, refuses if *any*
//     resolved address is non-public, and then dials the vetted IP directly
//     (no re-resolution race for a second TOCTOU). DNS names pointing at
//     internal IPs are caught here even though they passed upsert validation.
//
// QUIK_WEBHOOK_ALLOW_PRIVATE=true relaxes both for local development, where
// the sink lives on localhost; production leaves it false (the default).

// isPrivateAddr reports whether an IP is unsuitable as a webhook target:
// loopback, RFC1918, CGNAT, link-local (the metadata IP lives here), ULA, or
// otherwise non-routable.
func isPrivateAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() ||
		ip.Compare(netip.MustParseAddr("100.64.0.0")) >= 0 &&
			ip.Compare(netip.MustParseAddr("100.127.255.255")) <= 0 // CGNAT
}

// ValidateWebhookURL is the upsert-time check (see header comment for what
// the dial-time guard catches on top).
func ValidateWebhookURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("url is not parseable: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url must start with http:// or https://")
	}
	if u.User != nil {
		return fmt.Errorf("url must not embed credentials")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("url must include a host")
	}
	if allowPrivate {
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if isPrivateAddr(ip) {
			return fmt.Errorf("url resolves to a private or reserved address (%s); set QUIK_WEBHOOK_ALLOW_PRIVATE=true in development", ip)
		}
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") || strings.HasSuffix(strings.ToLower(host), ".internal") || strings.HasSuffix(strings.ToLower(host), ".local") {
		return fmt.Errorf("url host %q is reserved for private use", host)
	}
	return nil
}

// GuardedHTTPClient returns an HTTP client whose dial step refuses any target
// resolving to a non-public address. allowPrivate is the dev escape hatch.
func GuardedHTTPClient(allowPrivate bool) *http.Client {
	return ssrfGuardedClient(allowPrivate)
}

// ssrfGuardedClient returns an HTTP client whose dial step refuses any target
// resolving to a non-public address. allowPrivate is the dev escape hatch.
func ssrfGuardedClient(allowPrivate bool) *http.Client {
	if allowPrivate {
		return &http.Client{Timeout: webhookTimeout}
	}
	base := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			// Literal IP: check directly.
			if ip, err := netip.ParseAddr(host); err == nil {
				if isPrivateAddr(ip) {
					return nil, fmt.Errorf("webhook target %s is private or reserved", ip)
				}
				return base.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("webhook host %q: %w", host, err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("webhook host %q resolved to nothing", host)
			}
			for _, ip := range ips {
				if isPrivateAddr(ip) {
					return nil, fmt.Errorf("webhook host %q resolves to private or reserved address %s", host, ip)
				}
			}
			// Dial the vetted IP so re-resolution cannot race us (keep the
			// original Host header for virtual hosting / TLS SNI via URL).
			return base.DialContext(ctx, network, net.JoinHostPort(ips[0].Unmap().String(), port))
		},
	}
	return &http.Client{Timeout: webhookTimeout, Transport: tr}
}
