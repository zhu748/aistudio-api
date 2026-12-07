package config

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

var keepaliveAlwaysDisallowedPrefixes = func() []netip.Prefix {
	cidrs := []string{
		"0.0.0.0/8",      // "this network" / unspecified
		"169.254.0.0/16", // link-local / cloud metadata
		"224.0.0.0/4",    // multicast
		"240.0.0.0/4",    // reserved / broadcast 255.255.255.255
		"::/128",         // unspecified
		"100::/64",       // discard-only
		"fe80::/10",      // link-local
		"fec0::/10",      // deprecated site-local
		"ff00::/8",       // multicast
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}()

var keepaliveDisallowedPrefixes = func() []netip.Prefix {
	cidrs := []string{
		"0.0.0.0/8",       // "this network"
		"10.0.0.0/8",      // RFC1918
		"100.64.0.0/10",   // CGNAT
		"127.0.0.0/8",     // loopback
		"169.254.0.0/16",  // link-local / cloud metadata
		"172.16.0.0/12",   // RFC1918
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1
		"192.168.0.0/16",  // RFC1918
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"224.0.0.0/4",     // multicast
		"240.0.0.0/4",     // reserved / broadcast 255.255.255.255
		"::/128",          // unspecified
		"::1/128",         // loopback
		"64:ff9b::/96",    // NAT64 well-known
		"64:ff9b:1::/48",  // NAT64 local-use
		"100::/64",        // discard-only
		"2001::/32",       // Teredo
		"2001:db8::/32",   // documentation
		"2002::/16",       // 6to4
		"fc00::/7",        // ULA
		"fe80::/10",       // link-local
		"fec0::/10",       // deprecated site-local
		"ff00::/8",        // multicast
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}()

// IsKeepaliveMetadataHost reports whether host names a known cloud metadata endpoint.
func IsKeepaliveMetadataHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	return h == "metadata.google.internal" || h == "metadata.goog"
}

// IsAlwaysDisallowedKeepaliveAddr blocks link-local, cloud metadata, multicast,
// unspecified, and reserved addresses regardless of keepalive_allow_private.
func IsAlwaysDisallowedKeepaliveAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range keepaliveAlwaysDisallowedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// IsDisallowedKeepaliveAddr reports whether addr is rejected under the strict
// public-only keepalive policy.
func IsDisallowedKeepaliveAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if IsAlwaysDisallowedKeepaliveAddr(addr) {
		return true
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() {
		return true
	}
	for _, p := range keepaliveDisallowedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// IsDisallowedKeepaliveAddrWithPolicy applies keepalive SSRF address rules.
func IsDisallowedKeepaliveAddrWithPolicy(addr netip.Addr, allowPrivate bool) bool {
	if allowPrivate {
		return IsAlwaysDisallowedKeepaliveAddr(addr)
	}
	return IsDisallowedKeepaliveAddr(addr)
}

// IsDisallowedKeepaliveHost checks whether host is a disallowed literal IP,
// loopback/local name, or cloud metadata hostname under public-only policy.
func IsDisallowedKeepaliveHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || IsKeepaliveMetadataHost(h) || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return IsDisallowedKeepaliveAddr(addr)
	}
	return false
}

// IsDisallowedKeepaliveHostWithPolicy enforces metadata blocking even when allowPrivate is true.
func IsDisallowedKeepaliveHostWithPolicy(host string, allowPrivate bool) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || IsKeepaliveMetadataHost(h) {
		return true
	}
	if allowPrivate {
		if addr, err := netip.ParseAddr(h); err == nil {
			return IsAlwaysDisallowedKeepaliveAddr(addr)
		}
		return false
	}
	return IsDisallowedKeepaliveHost(h)
}

// ValidateKeepaliveURL validates syntax, scheme, absence of credentials/control
// chars, valid port range, and static host/IP SSRF policy.
func ValidateKeepaliveURL(rawURL string, allowPrivate bool) (*url.URL, bool) {
	if rawURL == "" {
		return nil, false
	}
	for _, r := range rawURL {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return nil, false
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, false
	}
	afterScheme := strings.SplitN(rawURL, "://", 2)
	if len(afterScheme) == 2 {
		authority := strings.SplitN(afterScheme[1], "/", 2)[0]
		if strings.Contains(authority, "@") {
			return nil, false
		}
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, false
		}
	}
	if IsDisallowedKeepaliveHostWithPolicy(u.Hostname(), allowPrivate) {
		return nil, false
	}
	return u, true
}
