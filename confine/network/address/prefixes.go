package address

import "net/netip"

// DangerousPrefixesVersion identifies the production address review baseline.
// Changes require classification tests and a routing-environment review. This
// table is intentionally conservative, including special-use public exceptions.
const DangerousPrefixesVersion = 1

// IANA IPv4/IPv6 special-purpose registries, multicast/reserved ranges and
// infrastructure endpoints. No caller-supplied policy can subtract from this
// table. Only native IPv6 global-unicast space 2000::/3 is supported below;
// NAT64, transition/tunnel and future allocations must not silently become safe.
var dangerousPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"), // AS112
	netip.MustParsePrefix("192.52.193.0/24"), // AMT
	netip.MustParsePrefix("192.88.99.0/24"),  // deprecated 6to4 relay
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("192.175.48.0/24"), // AS112
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),      // includes limited broadcast
	netip.MustParsePrefix("168.63.129.16/32"), // Azure host infrastructure virtual IP
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0/96"),   // checked as IPv4 after unmapping
	netip.MustParsePrefix("::ffff:0:0:0/96"), // translated, not mapped
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("100:0:0:1::/64"),
	netip.MustParsePrefix("2001::/23"), // protocol assignments: Teredo, benchmark, ORCHID, etc.
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),         // 6to4
	netip.MustParsePrefix("2620:4f:8000::/48"), // AS112
	netip.MustParsePrefix("3ffe::/16"),         // retired 6bone allocation
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"), // SRv6 SIDs
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

var supportedIPv6 = netip.MustParsePrefix("2000::/3")

func safeAddress(ip netip.Addr, additional []netip.Prefix) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if ip.Is6() && !supportedIPv6.Contains(ip) {
		return false
	}
	for _, prefix := range dangerousPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	for _, prefix := range additional {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
