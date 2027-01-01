package httpclient

import "net/netip"

// checkAddress refuses a resolved "ip:port" that is not on the public internet,
// unless the host is trusted and the address is a private or loopback one.
func checkAddress(address string, trusted bool) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return ErrBlockedAddress
	}
	ip := ap.Addr().Unmap()
	switch {
	case in(ip, metadata):
		return ErrBlockedAddress
	case ip.IsLoopback() || ip.IsPrivate() || in(ip, sharedSpace):
		if trusted {
			return nil
		}
	case ip.Is4():
		if ip.IsGlobalUnicast() && !in(ip, specialV4) {
			return nil
		}
	// IPv6 is public only inside 2000::/3. The rest (link-local, multicast,
	// NAT64, IPv4-compatible) is refused without being listed.
	case globalV6.Contains(ip.WithZone("")) && !in(ip, specialV6):
		return nil
	}
	return ErrBlockedAddress
}

func in(ip netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(ip.WithZone("")) {
			return true
		}
	}
	return false
}

//nolint:gochecknoglobals // static address tables
var (
	// Cloud metadata services outside link-local: they hand out credentials.
	metadata = []netip.Prefix{
		netip.MustParsePrefix("fd00:ec2::254/128"),  // AWS over IPv6
		netip.MustParsePrefix("100.100.100.200/32"), // Alibaba
		netip.MustParsePrefix("168.63.129.16/32"),   // Azure, a public address
		netip.MustParsePrefix("192.0.0.192/32"),     // Oracle
	}
	sharedSpace = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")} // CGNAT, used by VPNs
	specialV4   = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
	globalV6  = netip.MustParsePrefix("2000::/3")
	specialV6 = []netip.Prefix{
		netip.MustParsePrefix("2001::/23"), // IETF protocols, Teredo
		netip.MustParsePrefix("2002::/16"), // 6to4 wraps any IPv4 address
	}
)
