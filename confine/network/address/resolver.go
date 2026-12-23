package address

import (
	"context"
	"net"
	"net/netip"
	"sync"
)

const maxDNSLookups = 64

type dnsResolver struct {
	resolver *net.Resolver
	slots    chan struct{}
}

func newDNSResolver() *dnsResolver {
	return &dnsResolver{
		resolver: &net.Resolver{PreferGo: true, StrictErrors: true, Dial: dialDNS},
		slots:    make(chan struct{}, maxDNSLookups),
	}
}

func (r *dnsResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		return nil, &Error{Code: "connection_limit"}
	}
	// LookupHost joins A/AAAA work; LookupIPAddr may return with detached DNS work.
	values, err := r.resolver.LookupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(values) > MaxDNSAddresses {
		return nil, &Error{Code: "dns_failed"}
	}
	answers := make([]net.IPAddr, 0, len(values))
	for _, value := range values {
		ip, err := netip.ParseAddr(value)
		if err != nil {
			return nil, err
		}
		answers = append(answers, net.IPAddr{IP: net.IP(ip.AsSlice()), Zone: ip.Zone()})
	}
	return answers, nil
}

type dnsConn struct {
	net.Conn
	ctx  context.Context
	done chan struct{}
	once sync.Once
}

func dialDNS(ctx context.Context, network, authority string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, authority)
	if err != nil {
		return nil, err
	}
	wrapped := &dnsConn{Conn: conn, ctx: ctx, done: make(chan struct{})}
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-wrapped.done:
		}
	}()
	if packet, ok := conn.(net.PacketConn); ok {
		return &dnsPacketConn{dnsConn: wrapped, packet: packet}, nil
	}
	return wrapped, nil
}

func (c *dnsConn) Read(data []byte) (int, error) {
	n, err := c.Conn.Read(data)
	if err != nil && c.ctx.Err() != nil {
		err = c.ctx.Err()
	}
	return n, err
}

func (c *dnsConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	if err != nil && c.ctx.Err() != nil {
		err = c.ctx.Err()
	}
	return n, err
}

func (c *dnsConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

type dnsPacketConn struct {
	*dnsConn
	packet net.PacketConn
}

func (c *dnsPacketConn) ReadFrom(data []byte) (int, net.Addr, error) {
	n, addr, err := c.packet.ReadFrom(data)
	if err != nil && c.ctx.Err() != nil {
		err = c.ctx.Err()
	}
	return n, addr, err
}

func (c *dnsPacketConn) WriteTo(data []byte, addr net.Addr) (int, error) {
	n, err := c.packet.WriteTo(data, addr)
	if err != nil && c.ctx.Err() != nil {
		err = c.ctx.Err()
	}
	return n, err
}
