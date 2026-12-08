package auth

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// TrustedProxies matches remote proxy IP addresses against an explicit allowlist of CIDRs.
type TrustedProxies struct {
	prefixes []netip.Prefix
}

// ParseTrustedProxies validates and compiles a list of CIDR strings (e.g. "127.0.0.1/32",
// "::1/128", "172.16.0.0/12"). Returns an error if any entry is empty or not a valid CIDR.
func ParseTrustedProxies(cidrs []string) (*TrustedProxies, error) {
	if len(cidrs) == 0 {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("invalid trusted proxy CIDR: empty entry")
		}
		prefix, err := netip.ParsePrefix(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy CIDR %q (use CIDR notation like \"127.0.0.1/32\"): %w", trimmed, err)
		}
		addr := prefix.Addr()
		if addr.Is4In6() {
			unmapped := addr.Unmap()
			bits := prefix.Bits() - 96
			if bits < 0 {
				bits = 0
			}
			prefix = netip.PrefixFrom(unmapped, bits)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return &TrustedProxies{prefixes: prefixes}, nil
}

// Empty reports whether no trusted proxy CIDRs are configured.
func (tp *TrustedProxies) Empty() bool {
	return tp == nil || len(tp.prefixes) == 0
}

// ContainsAddr reports whether addr belongs to any configured trusted proxy CIDR.
func (tp *TrustedProxies) ContainsAddr(addr netip.Addr) bool {
	if tp == nil || len(tp.prefixes) == 0 || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	for _, p := range tp.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// ContainsRemoteAddr reports whether an HTTP Request.RemoteAddr (host:port or bare IP)
// belongs to a configured trusted proxy CIDR.
func (tp *TrustedProxies) ContainsRemoteAddr(remoteAddr string) bool {
	addr, ok := parseRemoteIP(remoteAddr)
	if !ok {
		return false
	}
	return tp.ContainsAddr(addr)
}

// ClientIP returns the canonical client IP for rate limiting. It ignores X-Forwarded-For
// unless Request.RemoteAddr is in TrustedProxies, in which case it walks X-Forwarded-For
// right-to-left and returns the first hop not inside TrustedProxies.
func (tp *TrustedProxies) ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	remoteAddr, ok := parseRemoteIP(r.RemoteAddr)
	if !ok {
		return strings.TrimSpace(r.RemoteAddr)
	}
	if tp != nil && tp.ContainsAddr(remoteAddr) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				hop, hopOK := parseRemoteIP(parts[i])
				if !hopOK {
					break
				}
				if !tp.ContainsAddr(hop) {
					return hop.String()
				}
			}
		}
	}
	return remoteAddr.String()
}

// IsForwardedHTTPS reports whether X-Forwarded-Proto indicates HTTPS from a trusted proxy.
func (tp *TrustedProxies) IsForwardedHTTPS(r *http.Request) bool {
	if r == nil || tp == nil || !tp.ContainsRemoteAddr(r.RemoteAddr) {
		return false
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = proto[:idx]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func parseRemoteIP(raw string) (netip.Addr, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, false
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
