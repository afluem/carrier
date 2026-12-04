package carrier

import (
	"errors"
	"net/netip"
)

// ErrDestination: the address of a mail host is one Engine.Destination
// refuses, such as a private or loopback address.
var ErrDestination = errors.New("carrier: the mail host's address is not an allowed destination")

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// PublicOnly reports whether addr is a public unicast address, the
// default of Engine.Destination. It refuses loopback, private (RFC 1918,
// fc00::/7), link-local (cloud metadata included), multicast,
// unspecified, shared (100.64.0.0/10), documentation, benchmarking and
// reserved ranges, IPv6 transition prefixes that tunnel to IPv4 (6to4,
// Teredo), and a NAT64 address whose IPv4 address it would refuse.
// An IPv4-mapped IPv6 address is judged as its IPv4 address.
func PublicOnly(addr netip.Addr) bool {
	addr = addr.Unmap()
	if nat64.Contains(addr) {
		b := addr.As16()
		return PublicOnly(netip.AddrFrom4([4]byte(b[12:])))
	}
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}
