package address

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countedDNSConn struct {
	net.Conn
	active *atomic.Int64
	once   sync.Once
}

func (c *countedDNSConn) Close() error {
	defer c.once.Do(func() { c.active.Add(-1) })
	return c.Conn.Close()
}

type countedDNSPacketConn struct {
	*countedDNSConn
	packet net.PacketConn
}

func (c *countedDNSPacketConn) ReadFrom(data []byte) (int, net.Addr, error) {
	return c.packet.ReadFrom(data)
}

func (c *countedDNSPacketConn) WriteTo(data []byte, addr net.Addr) (int, error) {
	return c.packet.WriteTo(data, addr)
}

func localDNSResolver(t *testing.T, reply, failAAAA bool) (*dnsResolver, *atomic.Int64, <-chan []byte) {
	t.Helper()
	listener, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	queries := make(chan []byte, 4*maxDNSLookups)
	done := make(chan struct{})
	go func() {
		defer close(done)
		buffer := make([]byte, 4096)
		for {
			n, peer, err := listener.ReadFrom(buffer)
			if err != nil {
				return
			}
			packet := append([]byte(nil), buffer[:n]...)
			queries <- packet
			if reply {
				end := 12
				for end < len(packet) && packet[end] != 0 {
					end += int(packet[end]) + 1
				}
				if end+5 > len(packet) {
					continue
				}
				end++
				qtype := binary.BigEndian.Uint16(packet[end : end+2])
				payload := net.ParseIP("8.8.8.8").To4()
				if qtype == 28 {
					payload = net.ParseIP("2001:4860::8888").To16()
				}
				response := append([]byte(nil), packet[:end+4]...)
				binary.BigEndian.PutUint16(response[2:4], 0x8180)
				binary.BigEndian.PutUint16(response[6:8], 1)
				binary.BigEndian.PutUint16(response[8:10], 0)
				binary.BigEndian.PutUint16(response[10:12], 0)
				if failAAAA && qtype == 28 {
					binary.BigEndian.PutUint16(response[2:4], 0x8182)
					binary.BigEndian.PutUint16(response[6:8], 0)
				} else {
					response = append(response, 0xc0, 0x0c, byte(qtype>>8), byte(qtype), 0, 1, 0, 0, 0, 0, 0, byte(len(payload)))
					response = append(response, payload...)
				}
				_, _ = listener.WriteTo(response, peer)
			}
		}
	}()
	t.Cleanup(func() { listener.Close(); <-done })
	active := &atomic.Int64{}
	resolver := newDNSResolver()
	resolver.resolver.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		conn, err := dialDNS(ctx, network, listener.LocalAddr().String())
		if err != nil {
			return nil, err
		}
		active.Add(1)
		counted := &countedDNSConn{Conn: conn, active: active}
		if packet, ok := conn.(net.PacketConn); ok {
			return &countedDNSPacketConn{countedDNSConn: counted, packet: packet}, nil
		}
		return counted, nil
	}
	return resolver, active, queries
}

func TestDNSResolverReturnsBothFamiliesOverRealUDP(t *testing.T) {
	resolver, active, queries := localDNSResolver(t, true, false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	values, err := resolver.LookupIPAddr(ctx, "both.confine.test.")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, value := range values {
		found[value.IP.String()] = true
	}
	if len(values) != 2 || !found["8.8.8.8"] || !found["2001:4860::8888"] || len(queries) != 2 {
		t.Fatalf("incomplete DNS group: %v, queries=%d", values, len(queries))
	}
	if active.Load() != 0 || len(resolver.slots) != 0 {
		t.Fatal("completed lookup retained a transport or slot")
	}
}

func TestDNSResolverRejectsPartialFamilyFailure(t *testing.T) {
	resolver, active, queries := localDNSResolver(t, true, true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	values, err := resolver.LookupIPAddr(ctx, "partial.confine.test.")
	if err == nil || len(values) != 0 {
		t.Fatalf("AAAA failure admitted a partial safe A answer: %v, %v", values, err)
	}
	if len(queries) < 2 || active.Load() != 0 || len(resolver.slots) != 0 {
		t.Fatalf("partial DNS lookup not completed: queries=%d, transports=%d", len(queries), active.Load())
	}
}

func TestDNSResolverChildTimeoutPreservesCause(t *testing.T) {
	resolver, active, queries := localDNSResolver(t, false, false)
	dial := resolver.resolver.Dial
	resolver.resolver.Dial = func(ctx context.Context, network, authority string) (net.Conn, error) {
		child, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		t.Cleanup(cancel)
		return dial(child, network, authority)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	values, err := resolver.LookupIPAddr(ctx, "child-timeout.confine.test.")
	var timeout net.Error
	if len(values) != 0 || !errors.As(err, &timeout) || !timeout.Timeout() || ctx.Err() != nil {
		t.Fatalf("DNS child deadline lost: values=%v error=%v outer=%v", values, err, ctx.Err())
	}
	if len(queries) < 2 || active.Load() != 0 || len(resolver.slots) != 0 {
		t.Fatalf("DNS child timeout retained work: queries=%d transports=%d slots=%d", len(queries), active.Load(), len(resolver.slots))
	}
}

func TestDNSResolverCancellationJoinsTransportsAndPreservesBound(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprint("shared=", shared), func(t *testing.T) {
			resolver, active, queries := localDNSResolver(t, false, false)
			for cycle := 0; cycle < 3; cycle++ {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				results := make(chan error, maxDNSLookups)
				for i := 0; i < maxDNSLookups; i++ {
					host := fmt.Sprintf("silent-%d-%d.confine.test.", cycle, i)
					if shared {
						host = "shared.confine.test."
					}
					go func() { _, err := resolver.LookupIPAddr(ctx, host); results <- err }()
				}
				for i := 0; i < 2*maxDNSLookups; i++ {
					select {
					case <-queries:
					case <-ctx.Done():
						cancel()
						t.Fatal("did not exercise every live A/AAAA DNS transport")
					}
				}
				_, err := resolver.LookupIPAddr(ctx, "excess.confine.test.")
				if ErrorCode(err) != "connection_limit" || active.Load() != 2*maxDNSLookups {
					cancel()
					t.Fatalf("DNS admission exceeded bound: %v, active=%d", err, active.Load())
				}
				cancel()
				deadline := time.NewTimer(time.Second)
				for i := 0; i < maxDNSLookups; i++ {
					select {
					case err := <-results:
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("unexpected cancellation: %v", err)
						}
					case <-deadline.C:
						t.Fatal("DNS cancellation did not join bounded transport work")
					}
				}
				deadline.Stop()
				if active.Load() != 0 || len(resolver.slots) != 0 {
					t.Fatalf("DNS work retained after completion: transports=%d, slots=%d", active.Load(), len(resolver.slots))
				}
			}
		})
	}
}
