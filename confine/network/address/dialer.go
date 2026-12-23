// Package address establishes policy-checked TCP connections to numeric IPs.
// Resolver/dial/interface dependencies belong to the trusted owner; they must
// never be populated from workload configuration. Built-in checks are mandatory.
package address

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

const (
	MaxDNSAddresses = 64
	ConnectTimeout  = 10 * time.Second
)

// Error intentionally exposes no resolver answers, internal paths or target.
type Error struct {
	Code  string
	cause error
}

func (e *Error) Error() string { return e.Code }
func (e *Error) Unwrap() error { return e.cause }

// ErrorCode handles wrapped checked-dial errors and returns empty for others.
func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) && e != nil {
		return e.Code
	}
	return ""
}

type Resolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

// Dialer is configured by the trusted owner before use, then may be shared by
// concurrent connections. Each connection takes its own DNS/interface snapshot.
// A zero Dialer fails closed because it has no policy layers.
type Dialer struct {
	Layers          []*policy.Policy
	Resolver        Resolver
	DialContextFunc func(context.Context, string, string) (net.Conn, error)
	InterfaceAddrs  func() ([]net.Addr, error)
}

func NewDialer(layers []*policy.Policy) *Dialer {
	return &Dialer{
		Layers:          append([]*policy.Policy(nil), layers...),
		Resolver:        newDNSResolver(),
		DialContextFunc: (&net.Dialer{}).DialContext,
		InterfaceAddrs:  net.InterfaceAddrs,
	}
}

func (d *Dialer) DialContext(ctx context.Context, network, authority string) (net.Conn, error) {
	if d == nil || ctx == nil {
		return nil, &Error{Code: "domain_denied"}
	}
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, &Error{Code: "upstream_failed"}
	}
	host, port, err := policy.ParseAuthority(authority, 0, true)
	if err != nil || !policy.Evaluate(d.Layers, host, port) {
		return nil, &Error{Code: "domain_denied"}
	}
	ctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	defer cancel()
	resolver := d.Resolver
	if resolver == nil {
		return nil, &Error{Code: "dns_failed"}
	}
	if ctx.Err() != nil {
		return nil, &Error{Code: "dns_failed", cause: ctx.Err()}
	}
	answers, err := resolver.LookupIPAddr(ctx, host)
	if ctx.Err() != nil {
		return nil, &Error{Code: "dns_failed", cause: ctx.Err()}
	}
	if ErrorCode(err) == "connection_limit" {
		return nil, err
	}
	if err != nil || len(answers) == 0 || len(answers) > MaxDNSAddresses {
		return nil, &Error{Code: "dns_failed", cause: err}
	}
	var additional []netip.Prefix
	for _, layer := range d.Layers {
		additional = append(additional, layer.DenyPrefixes()...)
	}
	ips := make([]netip.Addr, 0, len(answers))
	seen := make(map[netip.Addr]bool, len(answers))
	for _, answer := range answers {
		ip, ok := netip.AddrFromSlice(answer.IP)
		if !ok || answer.Zone != "" || !safeAddress(ip, additional) {
			return nil, &Error{Code: "address_denied"}
		}
		ip = ip.Unmap()
		if !seen[ip] {
			seen[ip] = true
			ips = append(ips, ip)
		}
	}
	interfaces := d.InterfaceAddrs
	if interfaces == nil {
		interfaces = net.InterfaceAddrs
	}
	addrs, err := interfaces()
	if err != nil {
		return nil, &Error{Code: "address_denied"}
	}
	local := make(map[netip.Addr]bool, len(addrs))
	for _, addr := range addrs {
		ip, ok := interfaceIP(addr)
		if !ok {
			return nil, &Error{Code: "address_denied"}
		}
		local[ip] = true
	}
	for _, ip := range ips {
		if local[ip] {
			return nil, &Error{Code: "address_denied"}
		}
	}
	dial := d.DialContextFunc
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	for _, ip := range ips {
		// Check the entire answer group before applying a transport-family filter.
		if network == "tcp4" && !ip.Is4() || network == "tcp6" && !ip.Is6() {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), strconv.Itoa(port)))
		if ctx.Err() != nil {
			if conn != nil {
				conn.Close()
			}
			break
		}
		if err == nil && conn != nil {
			return conn, nil
		}
		if conn != nil {
			conn.Close()
		}
	}
	return nil, &Error{Code: "upstream_failed", cause: ctx.Err()}
}

func interfaceIP(addr net.Addr) (netip.Addr, bool) {
	if addr == nil {
		return netip.Addr{}, false
	}
	var ip netip.Addr
	var ok bool
	switch a := addr.(type) {
	case *net.IPNet:
		if a == nil {
			return netip.Addr{}, false
		}
		ip, ok = netip.AddrFromSlice(a.IP)
	case *net.IPAddr:
		if a == nil {
			return netip.Addr{}, false
		}
		ip, ok = netip.AddrFromSlice(a.IP)
	default:
		if prefix, err := netip.ParsePrefix(addr.String()); err == nil {
			ip, ok = prefix.Addr(), true
		} else if parsed, err := netip.ParseAddr(addr.String()); err == nil {
			ip, ok = parsed.WithZone(""), true
		}
	}
	return ip.Unmap(), ok
}
