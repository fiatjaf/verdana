package backend

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"

	"fiatjaf.com/nostr"

	"verdana/backend/wasmhost"
)

// isAllowedRelayURL verifies that a relay/NIP-11 URL uses ws/wss/http/https,
// does not target localhost, and resolves exclusively to non-forbidden IPs
// (blocking loopback, link-local / cloud metadata, multicast, unspecified,
// and NAT64/IPv4-compat embeddings of forbidden IPv4 targets).
func isAllowedRelayURL(ctx context.Context, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("invalid relay url")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "ws", "wss", "http", "https":
	default:
		return errors.New("unsupported relay scheme: " + u.Scheme)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("local relay addresses are not allowed")
	}
	if ip := net.ParseIP(host); ip != nil {
		if wasmhost.IsForbiddenIP(ip) {
			return errors.New("relay resolves to a forbidden local address")
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return err
	}
	if len(ips) == 0 {
		return errors.New("relay host resolved to no addresses")
	}
	for _, ip := range ips {
		if wasmhost.IsForbiddenIP(ip.IP) {
			return errors.New("relay resolves to a forbidden local address")
		}
	}
	return nil
}

// filterAllowedRelayURLs drops relay URLs a napp or a remote event must not
// aim the launcher at (loopback, link-local / cloud metadata, multicast,
// NAT64 embeddings), normalizing the survivors. Anything refused is logged;
// an empty result means "no usable relays", which callers surface as such.
func filterAllowedRelayURLs(ctx context.Context, urls []string) []string {
	out := make([]string, 0, len(urls))
	for _, raw := range urls {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		norm := nostr.NormalizeURL(u)
		if err := isAllowedRelayURL(ctx, norm); err != nil {
			log.Warn().Err(err).Str("relay", norm).Msg("refused forbidden relay address")
			continue
		}
		out = append(out, norm)
	}
	return out
}
