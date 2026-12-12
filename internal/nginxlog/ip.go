package nginxlog

import "net/netip"

// IsPublic reports whether addr is a routable public (global unicast) address.
// Used to pick the real visitor IP out of an X-Forwarded-For chain behind a CDN.
// TEST-NET-2/3 and 2001:db8::/32 are deliberately treated as public (CDN and
// lab setups use them).
func IsPublic(addr netip.Addr) bool {
	addr = addr.Unmap()
	// excludes invalid, unspecified, loopback, multicast, link-local,
	// RFC1918 and ULA (fc00::/7)
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	if addr.Is4() {
		return !isReservedV4(addr.As4())
	}
	return true
}

func isReservedV4(b [4]byte) bool {
	switch {
	case b[0] == 0: // 0.0.0.0/8 "this network"
		return true
	case b[0] >= 240: // 240.0.0.0/4 reserved + broadcast
		return true
	case b[0] == 100 && b[1] >= 64 && b[1] <= 127: // 100.64.0.0/10 CGNAT
		return true
	case b[0] == 192 && b[1] == 0 && b[2] == 2: // 192.0.2.0/24 documentation
		return true
	case b[0] == 198 && (b[1] == 18 || b[1] == 19): // 198.18.0.0/15 benchmarking
		return true
	}
	return false
}
