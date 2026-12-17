package freedom

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/5vnetwork/vx-core/common/buf"
	"github.com/5vnetwork/vx-core/common/errors"
	"github.com/5vnetwork/vx-core/common/net"
	"github.com/5vnetwork/vx-core/common/net/udp"
	"github.com/5vnetwork/vx-core/common/session"
	"github.com/5vnetwork/vx-core/i"
	"github.com/5vnetwork/vx-core/proxy/helper"

	"github.com/rs/zerolog/log"
)

type FreedomHandler struct {
	tag            string
	Dialer         i.Dialer
	PacketListener i.PacketListener
	Dns            i.IPResolver
	// FallbackInterval, if > 0, enables fallback dialing: when dialing an ip
	// destination has not succeeded after this interval, a second dial to the
	// session's sniffed domain is started in parallel. The first connection
	// established is used; the other one is closed once it completes.
	FallbackInterval time.Duration
}

func New(dialer i.Dialer, pl i.PacketListener, tag string, dns i.IPResolver) *FreedomHandler {
	c := &FreedomHandler{
		Dialer:         dialer,
		PacketListener: pl,
		tag:            tag,
		Dns:            dns,
	}
	return c
}

func (c *FreedomHandler) Tag() string {
	return c.tag
}

func (c *FreedomHandler) SupportsICMP() bool {
	return true
}

func (c *FreedomHandler) OpenICMP(ctx context.Context, dst net.Destination) (net.PacketConn, error) {
	if !dst.IsValid() || dst.Address == nil {
		return nil, errors.New("freedom: invalid icmp destination")
	}
	var network, address string
	if dst.Address.Family().IsIPv4() {
		network = "ip4:icmp"
		address = "0.0.0.0"
	} else if dst.Address.Family().IsIPv6() {
		network = "ip6:ipv6-icmp"
		address = "::"
	} else {
		return nil, errors.New("freedom: icmp requires ip destination")
	}
	pc, err := c.PacketListener.ListenPacket(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("freedom listen icmp: %w", err)
	}
	return pc, nil
}

func (c *FreedomHandler) HandleFlow(ctx context.Context, dst net.Destination, rw buf.ReaderWriter) error {
	target := dst
	if !target.IsValid() {
		return errors.New("freedom.Client does not know the request destination")
	}

	conn, err := c.dial(ctx, target)
	if err != nil {
		return fmt.Errorf("failed to open connection to %s, %w", target.String(), err)
	}
	defer conn.Close()

	log.Ctx(ctx).Debug().Any("local addr", conn.LocalAddr()).Msg("freedom.Client: dial ok")

	writer := buf.NewWriter(conn)
	reader := buf.NewReader(conn)
	return helper.Relay(ctx, rw, rw, reader, writer)
}

// dial dials dst. If fallback is enabled, dst is an ip and the session has a
// sniffed domain, a dial to the sniffed domain is started once FallbackInterval
// elapses without the original dial completing. The first connection
// established is returned; the other dial is not cancelled and its conn is
// closed if it succeeds later.
func (c *FreedomHandler) dial(ctx context.Context, dst net.Destination) (net.Conn, error) {
	if c.FallbackInterval <= 0 || !dst.Address.Family().IsIP() ||
		dst.Network != net.Network_TCP {
		return c.Dialer.Dial(ctx, dst)
	}
	info := session.InfoFromContext(ctx)
	if info == nil || info.SniffedDomain == "" {
		return c.Dialer.Dial(ctx, dst)
	}

	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, 2)
	var won atomic.Bool
	dial := func(d net.Destination, fallback bool) {
		conn, err := c.Dialer.Dial(ctx, d)
		if err == nil && !won.CompareAndSwap(false, true) {
			conn.Close() // the other dial already won
			return
		}
		if fallback && err == nil {
			log.Ctx(ctx).Debug().Str("domain", info.SniffedDomain).Msg("dial fallback succ")
		}
		results <- result{conn, err}
	}
	go dial(dst, false)

	timer := time.NewTimer(c.FallbackInterval)
	defer timer.Stop()
	select {
	case r := <-results:
		return r.conn, r.err
	case <-timer.C:
		log.Ctx(ctx).Debug().Str("domain", info.SniffedDomain).Msg("dial original ip fallback")
	}

	go dial(net.Destination{
		Address: net.DomainAddress(info.SniffedDomain),
		Port:    dst.Port,
		Network: dst.Network,
	}, true)
	r := <-results
	if r.err == nil {
		return r.conn, nil
	}
	r2 := <-results
	if r2.err == nil {
		return r2.conn, nil
	}
	return nil, errors.Join(r.err, r2.err)
}

func (c *FreedomHandler) HandlePacketConn(ctx context.Context, dst net.Destination, rw udp.PacketReaderWriter) error {
	pc, err := c.PacketListener.ListenPacket(ctx, dst.ToUdpNetwork(), "")
	if err != nil {
		return fmt.Errorf("failed to dial packet conn: %w", err)
	}
	defer pc.Close()
	log.Ctx(ctx).Debug().Any("local addr", pc.LocalAddr()).Msg("freedom listen pc succ")

	return helper.RelayUDPPacketConn(ctx, rw,
		&domainToIpPacketConn{
			UdpConn: &udp.PacketRW{
				PacketReader: &udp.ReaderFromerToPacketReader{
					ReadFromer: pc,
				},
				PacketWriter: &udp.WriteToerToPacketWriter{
					WriteToer: pc,
				},
			},
			domainToIp: make(map[net.Address]net.Address),
			ipToDomain: make(map[net.Address]net.Address),
			dns:        c.Dns,
			ctx:        ctx,
		})
}

// It changes all packets' target address to ip address
type domainToIpPacketConn struct {
	udp.UdpConn
	domainToIp map[net.Address]net.Address
	mapLocks   sync.RWMutex
	ipToDomain map[net.Address]net.Address
	dns        i.IPResolver
	ctx        context.Context
}

func (d *domainToIpPacketConn) WritePacket(p *udp.Packet) error {
	if p.Target.Address.Family().IsDomain() {
		ipAddress, ok := d.domainToIp[p.Target.Address]
		if ok {
			p.Target.Address = ipAddress
		} else {
			ips, err := d.dns.LookupIPv4(d.ctx, p.Target.Address.Domain())
			if err != nil {
				return fmt.Errorf("failed to resolve domain %s, %w", p.Target.Address.Domain(), err)
			}
			if len(ips) == 0 {
				ips, err = d.dns.LookupIPv6(d.ctx, p.Target.Address.Domain())
				if err != nil {
					return fmt.Errorf("failed to resolve domain %s, %w", p.Target.Address.Domain(), err)
				}
				if len(ips) == 0 {
					return errors.New("no ip found for domain %s", p.Target.Address.Domain())
				}
			}
			ip := net.IPAddress(ips[0])
			domain := p.Target.Address
			d.domainToIp[domain] = ip
			d.mapLocks.Lock()
			d.ipToDomain[ip] = domain
			d.mapLocks.Unlock()
			p.Target.Address = ip
		}
	}
	return d.UdpConn.WritePacket(p)
}

func (d *domainToIpPacketConn) ReadPacket() (*udp.Packet, error) {
	p, err := d.UdpConn.ReadPacket()
	if err != nil {
		return nil, err
	}

	// d.mapLocks.RLock()
	// domain, found := d.ipToDomain[p.Source.Address]
	// if found {
	// 	p.Source.Address = domain
	// }
	// d.mapLocks.RUnlock()

	return p, err
}
