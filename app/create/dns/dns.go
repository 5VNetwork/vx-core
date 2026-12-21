package dns

import (
	"context"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/5vnetwork/vx-core/app/client"
	"github.com/5vnetwork/vx-core/app/dispatcher"
	"github.com/5vnetwork/vx-core/app/dns"
	idns "github.com/5vnetwork/vx-core/app/dns"
	"github.com/5vnetwork/vx-core/app/geo"
	"github.com/5vnetwork/vx-core/app/inbound"
	"github.com/5vnetwork/vx-core/common"
	pd "github.com/5vnetwork/vx-core/common/dispatcher"
	mynet "github.com/5vnetwork/vx-core/common/net"
	"github.com/rs/zerolog/log"

	mdns "github.com/miekg/dns"

	"github.com/5vnetwork/vx-core/app/configs"
	"github.com/5vnetwork/vx-core/i"
)

func GetDnsServers(dnsConfig *configs.DnsConfig, internalDns *idns.InternalDns,
	gh i.GeoHelper, dii i.DefaultInterfaceInfo, dailer i.Dialer,
	ipToDomain *idns.IPToDomain, h *dispatcher.Dispatcher) ([]idns.DnsServer, map[string]idns.DnsServer, error) {
	var dnsServers []idns.DnsServer
	dnsServerMap := make(map[string]idns.DnsServer)
	for _, dsConfig := range dnsConfig.DnsServers {
		ds, err := NewDnsServer(dsConfig, h, ipToDomain, dii, dailer,
			internalDns, gh)
		if err != nil {
			return nil, nil, err
		}
		log.Info().Str("name", dsConfig.Name).Msg("new dns server")
		dnsServers = append(dnsServers, ds)
		dnsServerMap[dsConfig.Name] = ds
	}
	createdConcurrent := make(map[string]bool, len(dnsConfig.ConcurrentDnsServers))
	createdSerial := make(map[string]bool, len(dnsConfig.SerialDnsServers))
	remaining := len(dnsConfig.ConcurrentDnsServers) + len(dnsConfig.SerialDnsServers)
	for remaining > 0 {
		progressed := false

		for _, concurrentDnsServer := range dnsConfig.ConcurrentDnsServers {
			if createdConcurrent[concurrentDnsServer.Name] {
				continue
			}
			servers := make([]idns.DnsServer, 0, len(concurrentDnsServer.DnsServers))
			ready := true
			for _, name := range concurrentDnsServer.DnsServers {
				ds, ok := dnsServerMap[name]
				if !ok {
					ready = false
					break
				}
				servers = append(servers, ds)
			}
			if !ready {
				continue
			}
			concurrentDns := idns.NewConcurrentDnsServers(concurrentDnsServer.Name, servers...)
			dnsServers = append(dnsServers, concurrentDns)
			dnsServerMap[concurrentDnsServer.Name] = concurrentDns
			createdConcurrent[concurrentDnsServer.Name] = true
			remaining--
			progressed = true
		}

		for _, serialDnsServer := range dnsConfig.SerialDnsServers {
			if createdSerial[serialDnsServer.Name] {
				continue
			}
			servers := make([]idns.DnsServer, 0, len(serialDnsServer.DnsServers))
			ready := true
			for _, name := range serialDnsServer.DnsServers {
				ds, ok := dnsServerMap[name]
				if !ok {
					ready = false
					break
				}
				servers = append(servers, ds)
			}
			if !ready {
				continue
			}
			serialDns := idns.NewSerialDnsServers(
				serialDnsServer.Name,
				time.Duration(serialDnsServer.Interval)*time.Second, servers...)
			dnsServers = append(dnsServers, serialDns)
			dnsServerMap[serialDnsServer.Name] = serialDns
			createdSerial[serialDnsServer.Name] = true
			remaining--
			progressed = true
		}

		if !progressed {
			return nil, nil, fmt.Errorf("unable to resolve dns server dependencies for concurrent/serial dns servers")
		}
	}
	return dnsServers, dnsServerMap, nil
}

func InternalDns(internalDns *idns.InternalDns, config *configs.ResolverConfig,
	dnsServerMap map[string]idns.DnsServer) error {
	var servers []idns.DnsServer
	for _, name := range config.DnsServers {
		if ds, ok := dnsServerMap[name]; ok {
			servers = append(servers, ds)
		} else {
			return fmt.Errorf("dns server %s not found", name)
		}
	}
	if len(servers) == 0 {
		resolver := idns.DefaultCfResolver()
		internalDns.Resolver = resolver
	} else {
		resolver := idns.NewDnsServerToResolver(
			idns.DnsServerToResolverOption{DnsServers: servers,
				Interval: time.Duration(config.Interval) * time.Second})
		internalDns.Resolver = resolver
	}
	return nil
}

func PopulateResolverForRequestAddress(client *client.Client, config *configs.ResolverConfig,
	dnsServerMap map[string]idns.DnsServer) error {
	var servers []idns.DnsServer
	for _, name := range config.DnsServers {
		if ds, ok := dnsServerMap[name]; ok {
			servers = append(servers, ds)
		} else {
			return fmt.Errorf("dns server %s not found", name)
		}
	}
	if len(servers) == 0 {
		resolver := idns.DefaultCfResolver()
		client.IPResolverForRequestAddress.UpdateIPResolver(resolver)
	} else {
		resolver := idns.NewDnsServerToResolver(
			idns.DnsServerToResolverOption{DnsServers: servers,
				Interval: time.Duration(config.Interval) * time.Second})
		client.IPResolverForRequestAddress.UpdateIPResolver(resolver)
	}
	return nil
}

func NewDnsServer(config *configs.DnsServerConfig, handler i.Handler,
	ipToDomain *idns.IPToDomain, defaultNicInfo i.DefaultInterfaceInfo,
	dailer i.Dialer, ipResolver i.IPResolver,
	gh i.GeoHelper) (idns.DnsServer, error) {
	duration := config.CacheDuration
	rrCache := idns.NewRrCache(idns.RrCacheSetting{Duration: duration})

	var dnsRewriter idns.MsgRewriter
	if len(config.IpTags) > 0 {
		ipSet, err := geo.NewIPSet(config.IpTags, gh)
		if err != nil {
			return nil, err
		}
		dnsRewriter = idns.NewMsgRewriter(idns.MsgRewriterOption{IPSet: ipSet})
	}

	switch c := config.Type.(type) {
	case *configs.DnsServerConfig_EmptyDnsServer:
		return dns.NewEmptyDnsResolver(config.Name), nil
	case *configs.DnsServerConfig_GoDnsServer:
		return dns.NewGoIpResolver(dns.GoDnsResolverOption{
			Cache:      rrCache,
			IpToDomain: ipToDomain,
			Rewriter:   dnsRewriter,
			Name:       config.Name,
		}), nil
	case *configs.DnsServerConfig_DohDnsServer:
		return idns.NewDoHNameServer(idns.DoHNameServerOption{
			Handler:    handler,
			Name:       config.Name,
			Url:        c.DohDnsServer.Url,
			IpToDomain: ipToDomain,
			RrCache:    rrCache,
			ClientIP:   net.ParseIP(config.ClientIp),
			Rewriter:   dnsRewriter,
		})
	case *configs.DnsServerConfig_FakeDnsServer:
		pools, err := idns.NewPools(c.FakeDnsServer.GetPoolConfigs())
		if err != nil {
			return nil, fmt.Errorf("failed to create fake dns pool: %w", err)
		}
		fakeDns := dns.NewFakeDns(pools)
		return fakeDns, nil
	case *configs.DnsServerConfig_PlainDnsServer:
		var addressPorts []mynet.AddressPort
		for _, addr := range c.PlainDnsServer.Addresses {
			address, port, _ := net.SplitHostPort(addr)
			addressPorts = append(addressPorts, mynet.AddressPort{
				Address: mynet.ParseAddress(address),
				Port:    common.Must2(mynet.PortFromString(port)).(mynet.Port),
			})
		}
		ctx := inbound.ContextWithInboundTag(log.With().Str("tag", config.Name).Logger().WithContext(
			context.Background()), config.Name)
		dis := pd.NewPacketDispatcher0(ctx,
			handler)

		ns := idns.NewDnsServerConcurrent(idns.DnsServerConcurrentOption{
			Name:            config.Name,
			Handler:         handler,
			IPToDomain:      ipToDomain,
			NameserverAddrs: addressPorts,
			ClientIp:        net.ParseIP(config.ClientIp),
			Dispatcher:      dis,
			RrCache:         rrCache,
			Rewriter:        dnsRewriter,
		})
		if c.PlainDnsServer.UseDefaultDns {
			setDefaultNICNameservers(ns, defaultNicInfo, addressPorts, dailer)
		}
		return ns, nil
	case *configs.DnsServerConfig_TlsDnsServer:
		var addressPorts []mynet.AddressPort
		for _, addr := range c.TlsDnsServer.Addresses {
			address, port, _ := net.SplitHostPort(addr)
			addressPorts = append(addressPorts, mynet.AddressPort{
				Address: mynet.ParseAddress(address),
				Port:    common.Must2(mynet.PortFromString(port)).(mynet.Port),
			})
		}
		ctx := inbound.ContextWithInboundTag(
			log.With().Str("tag", config.Name).Logger().WithContext(
				context.Background()), config.Name)
		dis := pd.NewPacketDispatcher(ctx,
			handler,
			// pd.WithRequestTimeout(time.Second*4),
			pd.WithResponseTimeout(time.Second*4),
			pd.WithLinkLifetime(time.Minute*5),
		)
		return idns.NewDnsServerConcurrent(idns.DnsServerConcurrentOption{
			Name:            config.Name,
			Handler:         handler,
			Dispatcher:      dis,
			IPToDomain:      ipToDomain,
			Tls:             true,
			NameserverAddrs: addressPorts,
			RrCache:         rrCache,
			ClientIp:        net.ParseIP(config.ClientIp),
			Rewriter:        dnsRewriter,
		}), nil
	case *configs.DnsServerConfig_QuicDnsServer:
		dst, _ := mynet.ParseDestination(c.QuicDnsServer.Address)
		dst.Network = mynet.Network_UDP
		return idns.NewQUICNameServer(idns.QuicNameServerOption{
			Name:        config.Name,
			Destination: dst,
			Handler:     handler,
			IpToDomain:  ipToDomain,
			IPResolver:  ipResolver,
			ClientIp:    net.ParseIP(config.ClientIp),
			RrCache:     rrCache,
			Rewriter:    dnsRewriter,
		})
	default:
		return nil, fmt.Errorf("unsupported DNS server type: %s", config.Type)
	}
}

type setDests interface {
	SetDests(dests []mynet.AddressPort)
	RemoveDest(remove mynet.AddressPort, fallback []mynet.AddressPort)
}

func setDefaultNICNameservers(ns setDests, info i.DefaultInterfaceInfo,
	fallbackNameservers []mynet.AddressPort, dailer i.Dialer) {
	var onInterfaceChange i.OnDefaultInterfaceChanged = func() {
		var newDests []mynet.AddressPort
		for _, dns := range info.DefaultDns4() {
			newDests = append(newDests, mynet.AddressPort{
				Address: mynet.AddressFromNetIpAddr(dns),
				Port:    mynet.Port(53),
			})
		}
		if info.DefaultInterfaceName6() != info.DefaultInterfaceName4() {
			for _, dns := range info.DefaultDns6() {
				newDests = append(newDests, mynet.AddressPort{
					Address: mynet.AddressFromNetIpAddr(dns),
					Port:    mynet.Port(53),
				})
			}
		}
		servers := make([]string, 0, len(newDests))
		for _, d := range newDests {
			servers = append(servers, d.String())
		}
		log.Info().Strs("servers", servers).Msg("default dns servers")
		if len(newDests) > 0 {
			// make ipv4 dests first
			// since some nic might contain ipv6 dns server but acutally does not support ipv6
			sort.Slice(newDests, func(i, j int) bool {
				return newDests[i].Address.Family() == mynet.AddressFamilyIPv4 && newDests[j].Address.Family() != mynet.AddressFamilyIPv4
			})
			ns.SetDests(newDests)

			// this is to remove unusable dns servers to reduce error logs. (Some
			// default dns servers might be unusable)
			if dailer != nil {
				msg := &mdns.Msg{}
				msg.SetQuestion("www.baidu.com.", mdns.TypeA)
				for _, dnsServer := range newDests {
					go func(ap mynet.AddressPort) {
						conn, err := dailer.Dial(context.Background(), mynet.UDPDestination(ap.Address, ap.Port))
						if err != nil {
							log.Debug().Err(err).Str("server", ap.String()).Msg("test dns server of default nic failed to dial")
							ns.RemoveDest(ap, fallbackNameservers)
							log.Info().Str("server", ap.String()).Msg("dns server removed")
							return
						}
						defer conn.Close()
						client := &mdns.Client{
							Net: "udp",
						}
						dnsConn := &mdns.Conn{
							Conn:    conn,
							UDPSize: client.UDPSize,
						}
						_, _, err = client.ExchangeWithConn(msg, dnsConn)
						if err != nil {
							log.Error().Err(err).Str("server", ap.String()).Msg("test dns server failed to exchange dns")
							ns.RemoveDest(ap, fallbackNameservers)
							log.Info().Str("server", ap.String()).Msg("dns server removed")
						}
					}(dnsServer)
				}
			}

		} else {
			ns.SetDests(fallbackNameservers)
			log.Info().Interface("nameservers", fallbackNameservers).Msg("use config nameservers for direct")
		}
	}
	onInterfaceChange()
	info.Register(onInterfaceChange)
}

func NewDnsRule(config *configs.DnsRuleConfig, dnsServer idns.DnsServer, gh i.GeoHelper,
) (*dns.DnsRule, error) {
	var conditions []dns.Condition
	if len(config.DomainTags) > 0 || len(config.Domains) > 0 {
		domainSet, err := geo.NewDomainSet(config.DomainTags, gh, config.Domains...)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, &idns.PreferDomainCondition{
			DomainSet: domainSet,
		})
	}
	if _, ok := dnsServer.(*dns.FakeDns); ok {
		conditions = append(conditions, &idns.HasSrcCondition{})
	}
	if len(config.IncludedTypes) > 0 {
		c := &idns.IncludedTypesCondition{}
		for _, t := range config.IncludedTypes {
			c.Types = append(c.Types, typeToNumber(t))
		}
		conditions = append(conditions, c)
	}

	return idns.NewDnsRule(dnsServer, conditions...), nil
}

func typeToNumber(t configs.DnsType) uint16 {
	switch t {
	case configs.DnsType_DnsType_A:
		return mdns.TypeA
	case configs.DnsType_DnsType_AAAA:
		return mdns.TypeAAAA
	default:
		panic("not supported dns type")
	}
}
