// Copyright 2025 5V Network LLC
// SPDX-License-Identifier: AGPL-3.0

package dns

import (
	"context"
	"errors"
	"fmt"
	sync "sync"
	"time"

	"github.com/5vnetwork/vx-core/common/net"
	"github.com/5vnetwork/vx-core/i"
	"github.com/miekg/dns"
	"github.com/rs/zerolog/log"
)

const (
	defaultResolverInterval = time.Second * 4
	// perServerTimeout is how long the last started server is given to answer.
	perServerTimeout = time.Second * 4
	// maxCNAMEFollows bounds how many times one lookup re-queries a CNAME target.
	maxCNAMEFollows = 8
)

var (
	errNoRecords     = errors.New("no records found")
	errNilResponse   = errors.New("nil dns response")
	errTooManyCNAMEs = errors.New("too many cname follows")
)

type DnsServerToResolver struct {
	DnsServers []DnsServer
	Interval   time.Duration
}

type DnsServerToResolverOption struct {
	DnsServers []DnsServer
	Interval   time.Duration
}

func NewDnsServerToResolver(opts DnsServerToResolverOption) *DnsServerToResolver {
	if opts.Interval == 0 {
		opts.Interval = defaultResolverInterval
	}
	return &DnsServerToResolver{
		DnsServers: opts.DnsServers,
		Interval:   opts.Interval,
	}
}

// interval returns d.Interval, or the default when the struct was built without one.
func (d *DnsServerToResolver) interval() time.Duration {
	if d.Interval <= 0 {
		return defaultResolverInterval
	}
	return d.Interval
}

// timeout is the overall time a lookup may take: the last server starts after
// interval*(n-1) and then gets perServerTimeout to answer.
func (d *DnsServerToResolver) timeout() time.Duration {
	n := len(d.DnsServers)
	if n == 0 {
		return perServerTimeout
	}
	return d.interval()*time.Duration(n-1) + perServerTimeout
}

func (d *DnsServerToResolver) LookupIP(ctx context.Context, host string) ([]net.IP, error) {
	var ipv6s []net.IP
	var err6 error
	wait := sync.WaitGroup{}

	wait.Go(func() {
		ipv6s, err6 = d.LookupIPv6(ctx, host)
		if err6 != nil {
			log.Ctx(ctx).Error().Err(err6).Msg("LookupIPv6 failed")
			return
		}
	})

	var ipv4s []net.IP
	var err4 error
	ipv4s, err4 = d.LookupIPv4(ctx, host)
	if err4 != nil {
		log.Ctx(ctx).Error().Err(err4).Msg("LookupIPv4 failed")
	}

	wait.Wait()
	log.Ctx(ctx).Debug().Str("host", host).Int("ipv4s", len(ipv4s)).Int("ipv6s", len(ipv6s)).Msg("lookup ip")
	ips := append(ipv4s, ipv6s...)
	if len(ips) == 0 {
		return nil, errors.Join(err4, err6)
	}
	return ips, nil
}

func (d *DnsServerToResolver) LookupIPSpeed(ctx context.Context, host string) ([]net.IP, error) {
	return d.LookupIP(ctx, host)
}

func (d *DnsServerToResolver) LookupIPPrefer4(ctx context.Context, host string) ([]net.IP, error) {
	ips, err4 := d.LookupIPv4(ctx, host)
	if len(ips) > 0 {
		return ips, nil
	}
	// no IPv4 addresses (or the IPv4 lookup failed): fall back to IPv6
	ips, err6 := d.LookupIPv6(ctx, host)
	if len(ips) > 0 {
		return ips, nil
	}
	return nil, errors.Join(err4, err6)
}

func (d *DnsServerToResolver) LookupIPv4(ctx context.Context, host string) ([]net.IP, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(host), dns.TypeA)

	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()

	if len(d.DnsServers) == 1 {
		ips, err := d.lookupIPv4FromServer(ctx, d.DnsServers[0], msg)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, ErrAllServersFailed
		}
		return ips, nil
	}

	resultChan := make(chan resolveIPResult, len(d.DnsServers))
	timer := time.NewTimer(d.interval())
	defer timer.Stop()
	// start times of the second last and the last started server
	var prevStart, lastStart time.Time
	received := 0
	var errs []error
nextServer:
	for i, dnsServer := range d.DnsServers {
		newMsg := msg
		if i != len(d.DnsServers)-1 {
			newMsg = msg.Copy()
		}
		prevStart, lastStart = lastStart, time.Now()
		go d.resolveIP(ctx, newMsg, i, dnsServer, resultChan, true)
		for {
			select {
			// dns server failed
			case <-timer.C:
				timer.Reset(d.interval())
				continue nextServer
			case result := <-resultChan:
				received++
				if len(result.ips) > 0 {
					return result.ips, nil
				}
				errs = append(errs, result.err)
				// this server failed, break the loop to next server
				if result.index == i {
					continue nextServer
				}
				// previous server failed, continue to wait for result of this server
			case <-ctx.Done():
				return nil, errors.Join(append([]error{ctx.Err()}, errs...)...)
			}
		}
	}
	// the last server is done: if the second last server has not had
	// perServerTimeout yet, wait for the rest of it
	if wait := perServerTimeout - time.Since(prevStart); wait > 0 {
		timer.Reset(wait)
	wait:
		for received < len(d.DnsServers) {
			select {
			case result := <-resultChan:
				received++
				if len(result.ips) > 0 {
					return result.ips, nil
				}
				errs = append(errs, result.err)
			case <-timer.C:
				break wait
			case <-ctx.Done():
				return nil, errors.Join(append([]error{ctx.Err()}, errs...)...)
			}
		}
	}
	return nil, fmt.Errorf("%w: %w", ErrAllServersFailed, errors.Join(errs...))
}

type resolveIPResult struct {
	index int
	ips   []net.IP
	err   error
}

func (d *DnsServerToResolver) resolveIP(ctx context.Context, msg *dns.Msg, index int,
	dnsServer DnsServer, resultChan chan resolveIPResult, ipv4 bool) {
	var ips []net.IP
	var err error
	if ipv4 {
		ips, err = d.lookupIPv4FromServer(ctx, dnsServer, msg)
	} else {
		ips, err = d.lookupIPv6FromServer(ctx, dnsServer, msg)
	}
	if err == nil && len(ips) == 0 {
		err = errNoRecords
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Ctx(ctx).Debug().Err(err).Str("dnsServer", dnsServer.Name()).
				Bool("ipv4", ipv4).Msg("one dns server lookup failed")
		}
		err = fmt.Errorf("%s: %w", dnsServer.Name(), err)
	}
	resultChan <- resolveIPResult{index: index, ips: ips, err: err}
}

func findNextCNAMETarget(answers []dns.RR, qName string) (string, bool) {
	for _, rr := range answers {
		cname, ok := rr.(*dns.CNAME)
		if !ok {
			continue
		}
		if !dns.IsFqdn(cname.Hdr.Name) || !dns.IsFqdn(cname.Target) {
			continue
		}
		if cname.Hdr.Name != qName {
			continue
		}
		return cname.Target, true
	}
	return "", false
}

func findCNAMEChainTail(answers []dns.RR, start string, maxHops int) string {
	current := dns.Fqdn(start)
	if current == "." {
		return ""
	}
	for range maxHops {
		next, ok := findNextCNAMETarget(answers, current)
		if !ok {
			return current
		}
		if next == current {
			return current
		}
		current = next
	}
	return current
}

// parseAnswerIPs extracts IPs from DNS answer RRs and CNAME chain tail.
// ipv4=true collects A records; ipv4=false collects AAAA records.
func parseAnswerIPs(answers []dns.RR, ipv4 bool, qName string) ([]net.IP, string) {
	var ips []net.IP
	hasCNAME := false
	for _, rr := range answers {
		switch v := rr.(type) {
		case *dns.A:
			if ipv4 {
				ips = append(ips, net.IP(v.A))
			}
		case *dns.AAAA:
			if !ipv4 {
				ips = append(ips, net.IP(v.AAAA))
			}
		case *dns.CNAME:
			hasCNAME = true
		}
	}
	if len(ips) == 0 && hasCNAME {
		tail := findCNAMEChainTail(answers, qName, 8)
		return nil, tail
	}
	return ips, ""
}

// cnameChainIsFinal reports whether resp already says the CNAME chain has no
// records of the queried type: NXDOMAIN, or an SOA in the authority section
// (NODATA). Querying the chain tail again would then be pointless.
func cnameChainIsFinal(resp *dns.Msg) bool {
	if resp.Rcode == dns.RcodeNameError {
		return true
	}
	for _, rr := range resp.Ns {
		if _, ok := rr.(*dns.SOA); ok {
			return true
		}
	}
	return false
}

type cnameDepthKey struct{}

// followCNAME looks up the IPs of tail, the unresolved end of a CNAME chain
// for qName. It gives up after maxCNAMEFollows nested follows.
func (d *DnsServerToResolver) followCNAME(ctx context.Context, resp *dns.Msg, qName, tail string, ipv4 bool) ([]net.IP, error) {
	if tail == qName || cnameChainIsFinal(resp) {
		return nil, nil
	}
	depth, _ := ctx.Value(cnameDepthKey{}).(int)
	if depth >= maxCNAMEFollows {
		return nil, errTooManyCNAMEs
	}
	ctx = context.WithValue(ctx, cnameDepthKey{}, depth+1)
	log.Ctx(ctx).Debug().Str("qname", qName).Str("cname_tail", tail).Msg("no ips found but cname present")
	if ipv4 {
		return d.LookupIPv4(ctx, tail)
	}
	return d.LookupIPv6(ctx, tail)
}

// fetchResponse queries dnsServer over UDP, falling back to TCP when the response
// is truncated and no usable records were found in the partial UDP reply.
func (d *DnsServerToResolver) fetchResponse(ctx context.Context, dnsServer DnsServer, msg *dns.Msg, ipv4 bool) ([]net.IP, error) {
	resp, err := dnsServer.HandleQuery(ctx, msg, false)
	if err != nil || resp == nil {
		return nil, err
	}
	ips, cname := parseAnswerIPs(resp.Answer, ipv4, msg.Question[0].Name)
	if len(ips) > 0 {
		return ips, nil
	}
	// A truncated reply without IPs is incomplete (a CNAME-only reply most likely
	// lost its A/AAAA records), so get the full answer over TCP before following
	// any CNAME.
	if resp.Truncated {
		log.Ctx(ctx).Debug().Any("resp", resp).Msg("ip resolver truncated response")
		resp, err = dnsServer.HandleQuery(ctx, msg, true)
		if err != nil || resp == nil {
			return nil, err
		}
		ips, cname = parseAnswerIPs(resp.Answer, ipv4, msg.Question[0].Name)
		if len(ips) > 0 {
			return ips, nil
		}
	}
	if cname != "" {
		return d.followCNAME(ctx, resp, msg.Question[0].Name, cname, ipv4)
	}
	return nil, nil
}

func (d *DnsServerToResolver) lookupIPv4FromServer(ctx context.Context, dnsServer DnsServer, msg *dns.Msg) ([]net.IP, error) {
	if ipResolver, ok := dnsServer.(i.IPResolver); ok {
		return ipResolver.LookupIPv4(ctx, UnFqdn(msg.Question[0].Name))
	}
	return d.fetchResponse(ctx, dnsServer, msg, true)
}

func (d *DnsServerToResolver) LookupIPv6(ctx context.Context, host string) ([]net.IP, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(host), dns.TypeAAAA)

	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()

	if len(d.DnsServers) == 1 {
		ips, err := d.lookupIPv6FromServer(ctx, d.DnsServers[0], msg)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, ErrAllServersFailed
		}
		return ips, nil
	}

	resultChan := make(chan resolveIPResult, len(d.DnsServers))
	timer := time.NewTimer(d.interval())
	defer timer.Stop()
	// start times of the second last and the last started server
	var prevStart, lastStart time.Time
	received := 0
	var errs []error
nextServer:
	for i, dnsServer := range d.DnsServers {
		newMsg := msg
		if i != len(d.DnsServers)-1 {
			newMsg = msg.Copy()
		}
		prevStart, lastStart = lastStart, time.Now()
		go d.resolveIP(ctx, newMsg, i, dnsServer, resultChan, false)
		for {
			select {
			case <-timer.C:
				timer.Reset(d.interval())
				continue nextServer
			case result := <-resultChan:
				received++
				if len(result.ips) > 0 {
					return result.ips, nil
				}
				errs = append(errs, result.err)
				// this server failed, break the loop to next server
				if result.index == i {
					continue nextServer
				}
				// previous server failed, continue to wait for result of this server
			case <-ctx.Done():
				return nil, errors.Join(append([]error{ctx.Err()}, errs...)...)
			}
		}
	}
	// the last server is done: if the second last server has not had
	// perServerTimeout yet, wait for the rest of it
	if wait := perServerTimeout - time.Since(prevStart); wait > 0 {
		timer.Reset(wait)
	wait:
		for received < len(d.DnsServers) {
			select {
			case result := <-resultChan:
				received++
				if len(result.ips) > 0 {
					return result.ips, nil
				}
				errs = append(errs, result.err)
			case <-timer.C:
				break wait
			case <-ctx.Done():
				return nil, errors.Join(append([]error{ctx.Err()}, errs...)...)
			}
		}
	}
	return nil, fmt.Errorf("%w: %w", ErrAllServersFailed, errors.Join(errs...))
}

func (d *DnsServerToResolver) lookupIPv6FromServer(ctx context.Context, dnsServer DnsServer, msg *dns.Msg) ([]net.IP, error) {
	if ipResolver, ok := dnsServer.(i.IPResolver); ok {
		return ipResolver.LookupIPv6(ctx, UnFqdn(msg.Question[0].Name))
	}
	return d.fetchResponse(ctx, dnsServer, msg, false)
}

func (d *DnsServerToResolver) LookupECH(ctx context.Context, domain string) ([]byte, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(domain), dns.TypeHTTPS)

	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()

	if len(d.DnsServers) == 1 {
		ech, err := d.lookupECHFromServer(ctx, d.DnsServers[0], msg, domain)
		if err != nil {
			return nil, err
		}
		if len(ech) == 0 {
			return nil, ErrAllServersFailed
		}
		return ech, nil
	}

	resultChan := make(chan resolveECHResult, len(d.DnsServers))
	timer := time.NewTimer(d.interval())
	defer timer.Stop()
	// start times of the second last and the last started server
	var prevStart, lastStart time.Time
	received := 0
	var errs []error
nextServer:
	for i, dnsServer := range d.DnsServers {
		// each server gets its own message: servers may modify it (e.g. its Id)
		newMsg := msg
		if i != len(d.DnsServers)-1 {
			newMsg = msg.Copy()
		}
		prevStart, lastStart = lastStart, time.Now()
		go d.resolveECH(ctx, newMsg, domain, i, dnsServer, resultChan)
		for {
			select {
			case <-timer.C:
				timer.Reset(d.interval())
				continue nextServer
			case result := <-resultChan:
				received++
				if len(result.ech) > 0 {
					return result.ech, nil
				}
				errs = append(errs, result.err)
				// this server failed, break the loop to next server
				if result.index == i {
					continue nextServer
				}
				// previous server failed, continue to wait for result of this server
			case <-ctx.Done():
				return nil, errors.Join(append([]error{ctx.Err()}, errs...)...)
			}
		}
	}
	// the last server is done: if the second last server has not had
	// perServerTimeout yet, wait for the rest of it
	if wait := perServerTimeout - time.Since(prevStart); wait > 0 {
		timer.Reset(wait)
	wait:
		for received < len(d.DnsServers) {
			select {
			case result := <-resultChan:
				received++
				if len(result.ech) > 0 {
					return result.ech, nil
				}
				errs = append(errs, result.err)
			case <-timer.C:
				break wait
			case <-ctx.Done():
				return nil, errors.Join(append([]error{ctx.Err()}, errs...)...)
			}
		}
	}
	return nil, fmt.Errorf("%w: %w", ErrAllServersFailed, errors.Join(errs...))
}

type resolveECHResult struct {
	index int
	ech   []byte
	err   error
}

func (d *DnsServerToResolver) resolveECH(ctx context.Context, msg *dns.Msg, domain string, index int,
	dnsServer DnsServer, resultChan chan resolveECHResult) {
	ech, err := d.lookupECHFromServer(ctx, dnsServer, msg, domain)
	if err == nil && len(ech) == 0 {
		err = errNoRecords
	}
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Ctx(ctx).Debug().Err(err).Str("dnsServer", dnsServer.Name()).Msg("one dns server lookup ech failed")
		}
		err = fmt.Errorf("%s: %w", dnsServer.Name(), err)
	}
	resultChan <- resolveECHResult{index: index, ech: ech, err: err}
}

func findECH(resp *dns.Msg, fqdn string) []byte {
	for _, answer := range resp.Answer {
		https, ok := answer.(*dns.HTTPS)
		if !ok || https.Hdr.Name != fqdn {
			continue
		}
		for _, v := range https.Value {
			if echConfig, ok := v.(*dns.SVCBECHConfig); ok {
				return echConfig.ECH
			}
		}
	}
	return nil
}

func (d *DnsServerToResolver) lookupECHFromServer(ctx context.Context, dnsServer DnsServer, msg *dns.Msg, domain string) ([]byte, error) {
	resp, err := dnsServer.HandleQuery(ctx, msg, false)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errNilResponse
	}
	fqdn := dns.Fqdn(domain)
	if ech := findECH(resp, fqdn); len(ech) > 0 {
		return ech, nil
	}
	if resp.Truncated {
		resp, err = dnsServer.HandleQuery(ctx, msg, true)
		if err != nil {
			return nil, err
		}
		if resp == nil {
			return nil, errNilResponse
		}
		if ech := findECH(resp, fqdn); len(ech) > 0 {
			return ech, nil
		}
	}
	return nil, errors.New("no ech found in response")
}
