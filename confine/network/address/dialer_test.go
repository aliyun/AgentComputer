package address

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

type resolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (f resolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

type stringAddr string

func (a stringAddr) Network() string { return "ip" }
func (a stringAddr) String() string  { return string(a) }

func parsed(t *testing.T, data string) *policy.Policy {
	t.Helper()
	p, err := policy.Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func answers(values ...string) []net.IPAddr {
	out := make([]net.IPAddr, len(values))
	for i, value := range values {
		out[i] = net.IPAddr{IP: net.ParseIP(value)}
	}
	return out
}

func successfulConn() net.Conn {
	client, server := net.Pipe()
	server.Close()
	return client
}

type recordingConn struct {
	net.Conn
	closed bool
}

func (c *recordingConn) Close() error {
	c.closed = true
	return c.Conn.Close()
}

func mockDialer(t *testing.T, ips []net.IPAddr) *Dialer {
	t.Helper()
	d := NewDialer([]*policy.Policy{parsed(t, `{"version":1,"defaultAction":"allow"}`)})
	d.Resolver = resolverFunc(func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host != "example.com" {
			t.Errorf("unexpected resolver target %q", host)
		}
		return ips, nil
	})
	d.InterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	d.DialContextFunc = func(ctx context.Context, network, authority string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(authority)
		ip, parseErr := netip.ParseAddr(host)
		if err != nil || parseErr != nil || ip.Is4In6() || ip.Zone() != "" || port != "443" {
			t.Errorf("dial target is not canonical numeric ip: %q", authority)
		}
		return successfulConn(), nil
	}
	return d
}

func expectCode(t *testing.T, d *Dialer, ctx context.Context, network, authority, code string) {
	t.Helper()
	conn, err := d.DialContext(ctx, network, authority)
	if conn != nil {
		conn.Close()
		t.Error("unexpected connection")
	}
	if ErrorCode(err) != code || err == nil || err.Error() != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func TestDomainCheckBeforeDNS(t *testing.T) {
	d := mockDialer(t, answers("8.8.8.8"))
	d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		t.Fatal("domain rejection reached DNS")
		return nil, nil
	})
	for _, target := range []string{"127.1:443", "0x7f000001:443", "2130706433:443", "[::ffff:8.8.8.8]:443", "example.com:0443", "example.com", "user@example.com:443"} {
		expectCode(t, d, context.Background(), "tcp", target, "domain_denied")
	}
	d.Layers = []*policy.Policy{parsed(t, `{"version":1}`)}
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "domain_denied")
	d.Layers = nil
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "domain_denied")
	d.Layers = []*policy.Policy{nil}
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "domain_denied")
	expectCode(t, nil, context.Background(), "tcp", "example.com:443", "domain_denied")
	expectCode(t, d, nil, "tcp", "example.com:443", "domain_denied")
	for _, network := range []string{"udp", "unix", "tcp42", ""} {
		expectCode(t, d, context.Background(), network, "example.com:443", "upstream_failed")
	}
}

func TestDNSFailures(t *testing.T) {
	tooMany := make([]net.IPAddr, 65)
	for i := range tooMany {
		tooMany[i] = net.IPAddr{IP: net.ParseIP("8.8.8.8")}
	}
	for _, c := range []struct {
		name string
		ips  []net.IPAddr
		err  error
	}{
		{"empty", nil, nil}, {"empty slice", []net.IPAddr{}, nil},
		{"excess", tooMany, nil}, {"resolver error", answers("8.8.8.8"), errors.New("private dns detail")},
		{"timeout", nil, context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := mockDialer(t, c.ips)
			d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) { return c.ips, c.err })
			d.InterfaceAddrs = func() ([]net.Addr, error) { t.Fatal("failed DNS reached interfaces"); return nil, nil }
			d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) { t.Fatal("failed DNS dialed"); return nil, nil }
			expectCode(t, d, context.Background(), "tcp", "example.com:443", "dns_failed")
		})
	}
	d := mockDialer(t, answers("8.8.8.8"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		t.Fatal("canceled context resolved")
		return nil, nil
	})
	expectCode(t, d, ctx, "tcp", "example.com:443", "dns_failed")
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) { cancel(); return answers("8.8.8.8"), nil })
	expectCode(t, d, ctx, "tcp", "example.com:443", "dns_failed")
}

func TestWholeAnswerGroup(t *testing.T) {
	for _, unsafe := range []string{
		"0.0.0.0", "10.1.2.3", "100.100.100.200", "127.0.0.1", "169.254.169.254", "172.16.0.1",
		"192.0.0.9", "192.168.0.1", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "255.255.255.255",
		"168.63.129.16", "::", "::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "::8.8.8.8",
		"64:ff9b::808:808", "64:ff9b:1::1", "2001::1", "2001:db8::1", "2002:808:808::1", "3ffe::1", "3fff::1", "fc00::1", "fe80::1", "ff02::1", "4000::1",
	} {
		for _, ips := range [][]net.IPAddr{answers(unsafe), answers("8.8.8.8", unsafe), answers(unsafe, "8.8.8.8")} {
			t.Run(fmt.Sprint(ips), func(t *testing.T) {
				d := mockDialer(t, ips)
				d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) {
					t.Fatal("unsafe group dialed")
					return nil, nil
				}
				expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
			})
		}
	}
	for _, ips := range [][]net.IPAddr{
		{{IP: nil}}, {{IP: net.IP{1, 2, 3}}}, {{IP: net.ParseIP("8.8.8.8"), Zone: "eth0"}},
		{{IP: net.ParseIP("2001:4860::1"), Zone: "eth0"}},
	} {
		d := mockDialer(t, ips)
		expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
	}
	// Family filtering cannot hide a forbidden AAAA behind a safe A.
	d := mockDialer(t, answers("8.8.8.8", "fc00::1"))
	expectCode(t, d, context.Background(), "tcp4", "example.com:443", "address_denied")
}

func TestCheckedNumericDialAndRetry(t *testing.T) {
	d := mockDialer(t, answers("::ffff:8.8.8.8", "8.8.8.8", "1.1.1.1", "2001:4860:4860::8888"))
	resolves, snapshots := 0, 0
	d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		resolves++
		return answers("::ffff:8.8.8.8", "8.8.8.8", "1.1.1.1", "2001:4860:4860::8888"), nil
	})
	d.InterfaceAddrs = func() ([]net.Addr, error) { snapshots++; return nil, nil }
	var targets []string
	d.DialContextFunc = func(ctx context.Context, network, authority string) (net.Conn, error) {
		targets = append(targets, authority)
		if len(targets) < 3 {
			return nil, errors.New("refused")
		}
		return successfulConn(), nil
	}
	conn, err := d.DialContext(context.Background(), "tcp", "EXAMPLE.com.:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if fmt.Sprint(targets) != "[8.8.8.8:443 1.1.1.1:443 [2001:4860:4860::8888]:443]" || resolves != 1 || snapshots != 1 {
		t.Fatalf("unvalidated retry/re-resolution: %v dns=%d snapshots=%d", targets, resolves, snapshots)
	}
	for _, c := range []struct{ network, ip, want string }{
		{"tcp4", "2001:4860::1", ""}, {"tcp6", "8.8.8.8", ""},
		{"tcp4", "::ffff:8.8.8.8", "8.8.8.8:443"}, {"tcp6", "2001:4860::1", "[2001:4860::1]:443"},
	} {
		d := mockDialer(t, answers(c.ip))
		got := ""
		d.DialContextFunc = func(_ context.Context, network, target string) (net.Conn, error) {
			got = target
			return successfulConn(), nil
		}
		conn, err := d.DialContext(context.Background(), c.network, "example.com:443")
		if conn != nil {
			conn.Close()
		}
		if got != c.want || c.want == "" && ErrorCode(err) != "upstream_failed" || c.want != "" && err != nil {
			t.Fatalf("family %s: got %q %v", c.network, got, err)
		}
	}
}

func TestDenyPrefixesCannotBeWeakened(t *testing.T) {
	allow := parsed(t, `{"version":1,"defaultAction":"allow"}`)
	deny := parsed(t, `{"version":1,"defaultAction":"allow","denyCidrs":["8.8.8.0/24","2001:4860::/32"]}`)
	for _, layers := range [][]*policy.Policy{{allow, deny}, {deny, allow}} {
		for _, ip := range []string{"8.8.8.8", "::ffff:8.8.8.8", "2001:4860::1", "127.0.0.1"} {
			d := mockDialer(t, answers(ip))
			d.Layers = layers
			expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
		}
	}
}

func TestInterfaceSnapshot(t *testing.T) {
	var nilIPNet *net.IPNet
	var nilIPAddr *net.IPAddr
	for _, c := range []struct {
		name  string
		addrs []net.Addr
		err   error
	}{
		{"enumeration failure", nil, errors.New("interface detail")},
		{"ipv4 host", []net.Addr{&net.IPNet{IP: net.ParseIP("8.8.8.8"), Mask: net.CIDRMask(24, 32)}}, nil},
		{"mapped host", []net.Addr{&net.IPAddr{IP: net.ParseIP("::ffff:8.8.8.8")}}, nil},
		{"custom host", []net.Addr{stringAddr("8.8.8.8/24")}, nil},
		{"nil addr", []net.Addr{nil}, nil}, {"typed nil net", []net.Addr{nilIPNet}, nil}, {"typed nil ip", []net.Addr{nilIPAddr}, nil},
		{"bad addr", []net.Addr{stringAddr("unrecognized")}, nil}, {"bad bytes", []net.Addr{&net.IPAddr{IP: net.IP{1}}}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := mockDialer(t, answers("1.1.1.1", "8.8.8.8"))
			d.InterfaceAddrs = func() ([]net.Addr, error) { return c.addrs, c.err }
			d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("host snapshot failure dialed")
				return nil, nil
			}
			expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
		})
	}
	d := mockDialer(t, answers("2001:4860::1"))
	d.InterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("2001:4860::1"), Mask: net.CIDRMask(64, 128)}}, nil
	}
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
	// Only the actual interface IP is denied, not every IP in its subnet.
	d = mockDialer(t, answers("8.8.8.8"))
	d.InterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("8.8.8.9"), Mask: net.CIDRMask(24, 32)}, stringAddr("fe80::1%eth0")}, nil
	}
	conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestFreshDNSAndHostSnapshot(t *testing.T) {
	d := mockDialer(t, nil)
	resolves, snapshots, calls := 0, 0, 0
	d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		resolves++
		if resolves == 2 {
			return answers("10.0.0.1"), nil
		}
		return answers("8.8.8.8"), nil
	})
	d.InterfaceAddrs = func() ([]net.Addr, error) {
		snapshots++
		if snapshots == 2 {
			return []net.Addr{stringAddr("8.8.8.8")}, nil
		}
		return nil, nil
	}
	d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) { calls++; return successfulConn(), nil }
	conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "address_denied")
	if resolves != 3 || snapshots != 2 || calls != 1 {
		t.Fatalf("stale DNS or interface cache: %d %d %d", resolves, snapshots, calls)
	}
}

func TestSharedDeadline(t *testing.T) {
	for _, parentBudget := range []time.Duration{time.Hour, time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), parentBudget)
		parentDeadline, _ := ctx.Deadline()
		start := time.Now()
		d := mockDialer(t, answers("8.8.8.8", "1.1.1.1"))
		var dnsDeadline time.Time
		d.Resolver = resolverFunc(func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			var ok bool
			dnsDeadline, ok = ctx.Deadline()
			if !ok || dnsDeadline.After(parentDeadline) || dnsDeadline.After(start.Add(ConnectTimeout+100*time.Millisecond)) {
				t.Fatal("DNS budget is unbounded")
			}
			return answers("8.8.8.8", "1.1.1.1"), nil
		})
		attempts := 0
		d.DialContextFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
			deadline, ok := ctx.Deadline()
			if !ok || !deadline.Equal(dnsDeadline) {
				t.Fatal("dial reset shared deadline")
			}
			attempts++
			return nil, errors.New("refused")
		}
		expectCode(t, d, ctx, "tcp", "example.com:443", "upstream_failed")
		cancel()
		if attempts != 2 {
			t.Fatal("retry candidates missing")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := mockDialer(t, answers("8.8.8.8", "1.1.1.1"))
	calls := 0
	var closedConn *recordingConn
	d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) {
		calls++
		cancel()
		closedConn = &recordingConn{Conn: successfulConn()}
		return closedConn, nil
	}
	expectCode(t, d, ctx, "tcp", "example.com:443", "upstream_failed")
	if calls != 1 {
		t.Fatal("canceled dial retried")
	}
	if !closedConn.closed {
		t.Fatal("late connection not closed")
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	d = mockDialer(t, answers("8.8.8.8"))
	d.InterfaceAddrs = func() ([]net.Addr, error) { cancel(); return nil, nil }
	d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("expired snapshot dialed")
		return nil, nil
	}
	expectCode(t, d, ctx, "tcp", "example.com:443", "upstream_failed")
}

func TestFailedDialClosesConnection(t *testing.T) {
	d := mockDialer(t, answers("8.8.8.8"))
	client, server := net.Pipe()
	defer server.Close()
	d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) { return client, errors.New("refused") }
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "upstream_failed")
	if _, err := server.Read(make([]byte, 1)); err == nil {
		t.Fatal("error connection not closed")
	}
	d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) { return nil, nil }
	expectCode(t, d, context.Background(), "tcp", "example.com:443", "upstream_failed")
}

func TestNewDialerAndErrors(t *testing.T) {
	p := parsed(t, `{"version":1}`)
	layers := []*policy.Policy{p}
	d := NewDialer(layers)
	layers[0] = nil
	if d.Layers[0] != p || d.Resolver == nil || d.DialContextFunc == nil || d.InterfaceAddrs == nil {
		t.Fatal("constructor failed snapshot/default dependencies")
	}
	expectCode(t, new(Dialer), context.Background(), "tcp", "example.com:443", "domain_denied")
	if ErrorCode(nil) != "" || ErrorCode(errors.New("x")) != "" || ErrorCode(fmt.Errorf("wrapped: %w", &Error{Code: "dns_failed"})) != "dns_failed" {
		t.Fatal("error code extraction broken")
	}
}

func TestConcurrentConnections(t *testing.T) {
	ips := make([]net.IPAddr, MaxDNSAddresses)
	for i := range ips {
		ips[i] = net.IPAddr{IP: net.ParseIP("8.8.8.8")}
	}
	d := mockDialer(t, ips)
	var resolves, snapshots, calls int32
	d.Resolver = resolverFunc(func(context.Context, string) ([]net.IPAddr, error) { atomic.AddInt32(&resolves, 1); return ips, nil })
	d.InterfaceAddrs = func() ([]net.Addr, error) { atomic.AddInt32(&snapshots, 1); return nil, nil }
	d.DialContextFunc = func(context.Context, string, string) (net.Conn, error) {
		atomic.AddInt32(&calls, 1)
		return successfulConn(), nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		}()
	}
	wg.Wait()
	if resolves != 32 || snapshots != 32 || calls != 32 {
		t.Fatal("connections share DNS/host state")
	}
}

func FuzzCheckedDial(f *testing.F) {
	for _, data := range [][]byte{{8, 8, 8, 8}, {127, 0, 0, 1}, {1, 2, 3}, net.ParseIP("::ffff:8.8.8.8"), net.ParseIP("64:ff9b::808:808"), net.ParseIP("2001:4860::1")} {
		f.Add([]byte(data), false, "tcp")
	}
	f.Fuzz(func(t *testing.T, data []byte, mixed bool, network string) {
		ips := []net.IPAddr{{IP: net.IP(data)}}
		if mixed {
			ips = append(ips, net.IPAddr{IP: net.ParseIP("127.0.0.1")})
		}
		d := mockDialer(t, ips)
		called := false
		d.DialContextFunc = func(_ context.Context, _, target string) (net.Conn, error) {
			called = true
			host, _, err := net.SplitHostPort(target)
			ip, parseErr := netip.ParseAddr(host)
			if err != nil || parseErr != nil || !safeAddress(ip, nil) || ip.Is4In6() || mixed {
				t.Fatal("unchecked dial target")
			}
			return successfulConn(), nil
		}
		conn, err := d.DialContext(context.Background(), network, "example.com:443")
		if conn != nil {
			conn.Close()
		}
		if called != (err == nil) {
			t.Fatal("inconsistent dial result")
		}
	})
}
