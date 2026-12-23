package address

import (
	"net/netip"
	"testing"
)

func TestDangerousPrefixes(t *testing.T) {
	if DangerousPrefixesVersion != 1 {
		t.Fatal("review the classification matrix when updating the baseline")
	}
	// Independent representatives catch accidental table omissions; testing only
	// entries already present in the production table cannot establish coverage.
	denied := []string{
		"0.0.0.1", "0.255.255.255", "10.255.255.255", "100.64.0.0", "100.127.255.255",
		"100.100.100.200", "127.255.255.255", "169.254.0.0", "169.254.169.254", "169.254.170.2",
		"172.16.0.0", "172.31.255.255", "192.0.0.9", "192.0.0.10", "192.0.0.170", "192.0.0.171",
		"192.0.2.255", "192.31.196.1", "192.52.193.1", "192.88.99.2", "192.168.255.255", "192.175.48.1",
		"198.18.0.0", "198.19.255.255", "198.51.100.1", "203.0.113.255", "224.0.0.0", "239.255.255.255",
		"240.0.0.0", "255.255.255.255", "168.63.129.16", "::", "::1", "::808:808", "::ffff:10.0.0.1",
		"::ffff:0:808:808", "64:ff9b::808:808", "64:ff9b:1::1", "100::1", "100:0:0:1::1",
		"2001::1", "2001:2::1", "2001:3::1", "2001:4:112::1", "2001:10::1", "2001:20::1", "2001:30::1",
		"2001:1ff:ffff:ffff:ffff:ffff:ffff:ffff", "2001:db8::1", "2002:7f00:1::1", "2620:4f:8000::1",
		"3ffe::1", "3fff::1", "3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff", "4000::1", "5f00::1", "8000::1",
		"fc00::1", "fdff:ffff::1", "fe80::1", "febf:ffff::1", "fec0::1", "ff00::1", "ffff::1",
		"2001:4860::1%eth0",
	}
	for _, s := range denied {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatal(err)
		}
		if safeAddress(ip, nil) {
			t.Errorf("dangerous address accepted: %s", s)
		}
	}
	allowed := []string{
		"1.1.1.1", "8.8.8.8", "9.255.255.255", "11.0.0.0", "100.63.255.255", "100.128.0.0",
		"126.255.255.255", "128.0.0.0", "169.253.255.255", "169.255.0.0", "172.15.255.255", "172.32.0.0",
		"192.0.1.0", "192.0.3.0", "192.167.255.255", "192.169.0.0", "198.17.255.255", "198.20.0.0", "223.255.255.255",
		"168.63.129.15", "168.63.129.17", "::ffff:8.8.8.8", "2001:200::1", "2001:4860:4860::8888", "2606:4700:4700::1111",
		"2001:db7:ffff::1", "2001:db9::1", "2003::1", "2620:4f:7fff::1", "2620:4f:8001::1",
	}
	for _, s := range allowed {
		if !safeAddress(netip.MustParseAddr(s), nil) {
			t.Errorf("ordinary public address rejected: %s", s)
		}
	}
	if safeAddress(netip.Addr{}, nil) || safeAddress(netip.MustParseAddr("8.8.8.8"), []netip.Prefix{netip.MustParsePrefix("8.8.8.0/24")}) || safeAddress(netip.MustParseAddr("2001:4860::1"), []netip.Prefix{netip.MustParsePrefix("::/0")}) {
		t.Fatal("invalid address or administrator deny accepted")
	}
}

func TestEveryPrefixBoundary(t *testing.T) {
	seen := make(map[netip.Prefix]bool)
	for _, prefix := range dangerousPrefixes {
		if prefix != prefix.Masked() || seen[prefix] {
			t.Fatalf("noncanonical or duplicate table entry %s", prefix)
		}
		seen[prefix] = true
		first := prefix.Addr()
		last := prefixLast(prefix)
		if safeAddress(first, nil) || safeAddress(last, nil) {
			t.Errorf("prefix endpoints not protected: %s", prefix)
		}
	}
}

func prefixLast(prefix netip.Prefix) netip.Addr {
	if prefix.Addr().Is4() {
		b := prefix.Addr().As4()
		for bit := prefix.Bits(); bit < 32; bit++ {
			b[bit/8] |= 1 << uint(7-bit%8)
		}
		return netip.AddrFrom4(b)
	}
	b := prefix.Addr().As16()
	for bit := prefix.Bits(); bit < 128; bit++ {
		b[bit/8] |= 1 << uint(7-bit%8)
	}
	return netip.AddrFrom16(b)
}

func FuzzAddressClassification(f *testing.F) {
	for _, s := range []string{"8.8.8.8", "::ffff:8.8.8.8", "2001:db8::1", "2001:4860::1", "64:ff9b::808:808", "invalid", "2001:4860::1%eth0"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		ip, err := netip.ParseAddr(input)
		if err != nil {
			return
		}
		got := safeAddress(ip, nil)
		if ip.Zone() != "" && got {
			t.Fatal("scoped address accepted")
		}
		if ip.Zone() == "" && got != safeAddress(ip.Unmap(), nil) {
			t.Fatal("mapped normalization differs")
		}
		if got && (!ip.Unmap().IsGlobalUnicast() || ip.Unmap().IsPrivate() || ip.Unmap().Is6() && !supportedIPv6.Contains(ip.Unmap())) {
			t.Fatal("non-global address accepted")
		}
		if got {
			deny := netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen())
			if safeAddress(ip, []netip.Prefix{deny}) {
				t.Fatal("administrator host deny ignored")
			}
		}
	})
}
