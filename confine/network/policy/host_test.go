package policy

import (
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	long := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	valid := map[string]string{
		"Example.COM.": "example.com", "localhost": "localhost", "a-b.example": "a-b.example",
		"123.example": "123.example", "a1": "a1", "com": "com", "0xg.example": "0xg.example",
		"XN--BCHER-KVA.de": "xn--bcher-kva.de", "xn--fiqs8s": "xn--fiqs8s", "xn--caf-dma.fr": "xn--caf-dma.fr",
		long: long, long + ".": long,
	}
	for input, want := range valid {
		got, err := NormalizeHost(input)
		if err != nil || got != want {
			t.Errorf("%q: got %q %v want %q", input, got, err, want)
		}
	}
	invalid := []string{
		"", ".", "..", "example.com..", ".example.com", "a..b", "-a.com", "a-.com",
		"a_b.com", "*.example.com", "a.*.com", "example.com:80", "http://example.com", "user@example.com",
		"example.com/", "example.com?x", "example.com#x", " example.com", "example.com ", "example.com\n",
		"example.com\x00", "example.com\t", "example.com\\x", "bücher.de", "例子.中国", "example。com", "\xff.com",
		"127.0.0.1", "8.8.8.8.", "127.1", "127.0.1", "1.2", "123", "2130706433", "4294967296",
		"0177.0.0.1", "010.010.010.010", "0001", "0x7f000001", "0X7F000001", "0x7f.0.0.1", "0x7f.0x0.0x0.0x1",
		"999.999.999.999", "example.123", "example.0x123", "[::1]", "::1", "::ffff:127.0.0.1", "::ffff:8.8.8.8", "fe80::1%eth0",
		"xn--a.com", "xn--", "xn--abc-.com", "xn--0.com", "xn--zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		strings.Repeat("a", 64) + ".com", long + "d", long + "d.",
	}
	for _, input := range invalid {
		if got, err := NormalizeHost(input); err == nil || got != "" {
			t.Errorf("accepted %q as %q", input, got)
		}
	}
}

func TestParseAuthority(t *testing.T) {
	cases := []struct {
		input   string
		def     int
		require bool
		host    string
		port    int
	}{
		{"EXAMPLE.com.:443", 80, true, "example.com", 443},
		{"example.com", 80, false, "example.com", 80},
		{"example.com:1", 0, true, "example.com", 1},
		{"example.com:65535", 0, true, "example.com", 65535},
		{"xn--bcher-kva.de:443", 0, true, "xn--bcher-kva.de", 443},
	}
	for _, c := range cases {
		host, port, err := ParseAuthority(c.input, c.def, c.require)
		if err != nil || host != c.host || port != c.port {
			t.Errorf("%q: %q %d %v", c.input, host, port, err)
		}
	}
	for _, input := range []string{
		"", "example.com", "example.com:", "example.com:0", "example.com:01", "example.com:080",
		"example.com:+80", "example.com:-80", "example.com:65536", "example.com:99999999999999999",
		"example.com:1.0", "example.com:1e0", "example.com: 80", "example.com:80 ", "example.com:80\n",
		"example.com:80:443", "example.com::443", "example.com:80/", "user@example.com:443",
		"http://example.com:80", "[example.com]:443", "[2001:4860::1]:443", "127.1:443", ":443",
	} {
		host, port, err := ParseAuthority(input, 80, true)
		if err == nil || host != "" || port != 0 {
			t.Errorf("accepted authority %q", input)
		}
	}
	for _, def := range []int{-1, 0, 65536} {
		if _, _, err := ParseAuthority("example.com", def, false); err == nil {
			t.Errorf("accepted default port %d", def)
		}
	}
}

func FuzzNormalizeHost(f *testing.F) {
	for _, s := range []string{"EXAMPLE.com.", "127.1", "0x7f000001", "xn--bcher-kva.de", "xn--a", "::ffff:127.0.0.1", "example.com..", "\xff"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		host, err := NormalizeHost(input)
		if err != nil {
			return
		}
		if len(host) == 0 || len(host) > 253 || host != strings.ToLower(host) || strings.HasSuffix(host, ".") {
			t.Fatalf("invalid normalized host %q", host)
		}
		if _, err := netip.ParseAddr(host); err == nil {
			t.Fatal("accepted literal")
		}
		again, err := NormalizeHost(host)
		if err != nil || again != host {
			t.Fatal("normalization is not idempotent")
		}
		parsed, port, err := ParseAuthority(net.JoinHostPort(host, "443"), 0, true)
		if err != nil || parsed != host || port != 443 {
			t.Fatal("normalized host cannot form authority")
		}
	})
}

func FuzzParseAuthority(f *testing.F) {
	for _, s := range []string{"Example.com.:443", "example.com", "example.com:080", "[::1]:80", "user@example.com:80", "a.com:65535"} {
		f.Add(s, 80, false)
	}
	f.Fuzz(func(t *testing.T, input string, def int, required bool) {
		host, port, err := ParseAuthority(input, def, required)
		if err != nil {
			return
		}
		if port < 1 || port > 65535 {
			t.Fatal("invalid port")
		}
		h, p, err := ParseAuthority(net.JoinHostPort(host, strconv.Itoa(port)), 0, true)
		if err != nil || h != host || p != port {
			t.Fatal("authority round-trip failed")
		}
	})
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{`{"version":1}`, `{"version":1,"defaultAction":"allow"}`, `{"version":1,"allow":[{"host":"*.example.com","ports":[443]}]}`, `{"version":1,"version":1}`, `{"version":1e0}`, `{"version":1,"denyCidrs":["::/0"]}`, `{"version":1,"allow":null}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := Parse(data)
		if err != nil {
			if p != nil {
				t.Fatal("partial policy returned")
			}
			return
		}
		if p == nil || len(p.allow)+len(p.deny) > MaxRules || len(p.denyPrefixes) > MaxDenyPrefixes {
			t.Fatal("invalid policy limits")
		}
		for _, host := range []string{"127.1", "2130706433", "0x7f000001", "::1", "[::ffff:8.8.8.8]", "example.com.."} {
			if Evaluate([]*Policy{p}, host, 443) {
				t.Fatal("invalid target allowed")
			}
		}
		for _, prefix := range p.DenyPrefixes() {
			if prefix != prefix.Masked() || prefix.Addr().Is4In6() {
				t.Fatal("invalid prefix")
			}
		}
	})
}

func FuzzStrictObject(f *testing.F) {
	for _, s := range []string{`{}`, `{"a":1}`, `{"a":{"x":1,"x":2}}`, `{"a":"\ud800"}`, `{"a":"\ud83d\ude00"}`, `{"a":null} {}`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		obj, err := StrictObject(data, []string{"a"})
		if err == nil {
			for key := range obj {
				if key != "a" {
					t.Fatal("unknown key accepted")
				}
			}
		}
	})
}
