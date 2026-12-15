package dns

import (
	"context"
	"errors"
	"fmt"
	"log"
	stdnet "net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
)

type fakeResolverDnsServer struct {
	handle func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error)
}

func (f *fakeResolverDnsServer) Name() string { return "fake" }

func (f *fakeResolverDnsServer) Start() error { return nil }

func (f *fakeResolverDnsServer) Close() error { return nil }

func (f *fakeResolverDnsServer) HandleQuery(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
	return f.handle(ctx, msg, tcp)
}

func aReply(msg *mdns.Msg, ip string) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(msg)
	resp.Answer = []mdns.RR{
		&mdns.A{
			Hdr: mdns.RR_Header{
				Name:   msg.Question[0].Name,
				Rrtype: mdns.TypeA,
				Class:  mdns.ClassINET,
				Ttl:    60,
			},
			A: stdnet.ParseIP(ip).To4(),
		},
	}
	return resp
}

func truncatedReply(msg *mdns.Msg) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(msg)
	resp.Truncated = true
	return resp
}

func cnameReply(msg *mdns.Msg, target string) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(msg)
	resp.Answer = []mdns.RR{
		&mdns.CNAME{
			Hdr: mdns.RR_Header{
				Name:   msg.Question[0].Name,
				Rrtype: mdns.TypeCNAME,
				Class:  mdns.ClassINET,
				Ttl:    60,
			},
			Target: mdns.Fqdn(target),
		},
	}
	return resp
}

func TestDnsServerToResolverLookupIPv4ReturnsLateEarlierResultAndCancelsLaterRequests(t *testing.T) {
	secondStarted := make(chan struct{})
	secondCanceled := make(chan struct{})

	first := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			timer := time.NewTimer(4200 * time.Millisecond)
			defer timer.Stop()

			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-timer.C:
				return aReply(msg, "1.1.1.1"), nil
			}
		},
	}
	second := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			close(secondStarted)
			<-ctx.Done()
			close(secondCanceled)
			return nil, ctx.Err()
		},
	}

	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{first, second}})

	start := time.Now()
	ips, err := resolver.LookupIPv4(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "1.1.1.1" {
		t.Fatalf("expected [1.1.1.1], got %v", ips)
	}

	elapsed := time.Since(start)
	if elapsed < 4*time.Second {
		t.Fatalf("expected late response after second server launch, got %v", elapsed)
	}

	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second server was not started")
	}

	select {
	case <-secondCanceled:
	case <-time.After(time.Second):
		t.Fatal("second server was not canceled after first result won")
	}
}

func TestDnsServerToResolverLookupIPv4FallsBackToNextServer(t *testing.T) {
	first := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, errors.New("first failed")
		},
	}
	second := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return aReply(msg, "8.8.8.8"), nil
		},
	}

	resolver := NewDnsServerToResolver(
		DnsServerToResolverOption{DnsServers: []DnsServer{first, second}})

	ips, err := resolver.LookupIPv4(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "8.8.8.8" {
		t.Fatalf("expected [8.8.8.8], got %v", ips)
	}
}

func TestDnsServerToResolverLookupIPv4ReturnsErrAllServersFailed(t *testing.T) {
	first := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, errors.New("first failed")
		},
	}
	second := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, nil
		},
	}

	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{first, second}})

	_, err := resolver.LookupIPv4(context.Background(), "example.com")
	if !errors.Is(err, ErrAllServersFailed) {
		t.Fatalf("expected %v, got %v", ErrAllServersFailed, err)
	}
}

func TestDnsServerToResolverLookupIPv4RetriesTruncatedResponseWithTCP(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []bool
	)

	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			mu.Lock()
			calls = append(calls, tcp)
			mu.Unlock()

			if !tcp {
				return truncatedReply(msg), nil
			}
			return aReply(msg, "9.9.9.9"), nil
		},
	}

	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ips, err := resolver.LookupIPv4(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "9.9.9.9" {
		t.Fatalf("expected [9.9.9.9], got %v", ips)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 || calls[0] || !calls[1] {
		t.Fatalf("expected UDP then TCP calls, got %v", calls)
	}
}

func TestDnsServerToResolverLookupIPv4ReturnsTruncatedUDPAnswerWithoutTCPRetry(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []bool
	)

	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			mu.Lock()
			calls = append(calls, tcp)
			mu.Unlock()

			resp := aReply(msg, "3.3.3.3")
			resp.Truncated = true
			return resp, nil
		},
	}

	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ips, err := resolver.LookupIPv4(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "3.3.3.3" {
		t.Fatalf("expected [3.3.3.3], got %v", ips)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0] {
		t.Fatalf("expected only one UDP call, got %v", calls)
	}
}

func TestFindCNAMEChainTail(t *testing.T) {
	t.Run("follows chain to tail", func(t *testing.T) {
		answers := []mdns.RR{
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "a.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "b.example.com.",
			},
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "b.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "c.example.com.",
			},
		}

		tail := findCNAMEChainTail(answers, "a.example.com.", 8)
		if tail != "c.example.com." {
			t.Fatalf("expected tail c.example.com., got %q", tail)
		}
	})

	t.Run("returns start when no cname match", func(t *testing.T) {
		answers := []mdns.RR{
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "x.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "y.example.com.",
			},
		}

		tail := findCNAMEChainTail(answers, "a.example.com.", 8)
		if tail != "a.example.com." {
			t.Fatalf("expected unchanged qname, got %q", tail)
		}
	})

	t.Run("stops on self loop", func(t *testing.T) {
		answers := []mdns.RR{
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "loop.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "loop.example.com.",
			},
		}

		tail := findCNAMEChainTail(answers, "loop.example.com.", 8)
		if tail != "loop.example.com." {
			t.Fatalf("expected self-loop name, got %q", tail)
		}
	})

	t.Run("returns last hop when max hops reached", func(t *testing.T) {
		answers := []mdns.RR{
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "a.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "b.example.com.",
			},
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "b.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "c.example.com.",
			},
			&mdns.CNAME{
				Hdr:    mdns.RR_Header{Name: "c.example.com.", Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
				Target: "d.example.com.",
			},
		}

		tail := findCNAMEChainTail(answers, "a.example.com.", 2)
		if tail != "c.example.com." {
			t.Fatalf("expected hop-limited tail c.example.com., got %q", tail)
		}
	})
}

func aaaaReply(msg *mdns.Msg, ip string) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(msg)
	resp.Answer = []mdns.RR{
		&mdns.AAAA{
			Hdr: mdns.RR_Header{
				Name:   msg.Question[0].Name,
				Rrtype: mdns.TypeAAAA,
				Class:  mdns.ClassINET,
				Ttl:    60,
			},
			AAAA: stdnet.ParseIP(ip),
		},
	}
	return resp
}

func noAnswerReply(msg *mdns.Msg) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(msg)
	return resp
}

func httpsReply(msg *mdns.Msg, ech []byte) *mdns.Msg {
	resp := new(mdns.Msg)
	resp.SetReply(msg)
	resp.Answer = []mdns.RR{
		&mdns.HTTPS{SVCB: mdns.SVCB{
			Hdr: mdns.RR_Header{
				Name:   msg.Question[0].Name,
				Rrtype: mdns.TypeHTTPS,
				Class:  mdns.ClassINET,
				Ttl:    60,
			},
			Priority: 1,
			Target:   ".",
			Value:    []mdns.SVCBKeyValue{&mdns.SVCBECHConfig{ECH: ech}},
		}},
	}
	return resp
}

func TestDnsServerToResolverLookupIPPrefer4FallsBackToIPv6(t *testing.T) {
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			if msg.Question[0].Qtype == mdns.TypeAAAA {
				return aaaaReply(msg, "2001:db8::1"), nil
			}
			return noAnswerReply(msg), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ips, err := resolver.LookupIPPrefer4(context.Background(), "v6only.example.com")
	if err != nil {
		t.Fatalf("LookupIPPrefer4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "2001:db8::1" {
		t.Fatalf("expected [2001:db8::1], got %v", ips)
	}
}

func TestDnsServerToResolverLookupIPReturnsErrorWhenNoIPs(t *testing.T) {
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return noAnswerReply(msg), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ips, err := resolver.LookupIP(context.Background(), "example.com")
	if err == nil {
		t.Fatalf("expected error, got ips %v", ips)
	}
	if !errors.Is(err, ErrAllServersFailed) {
		t.Fatalf("expected %v, got %v", ErrAllServersFailed, err)
	}
}

func TestDnsServerToResolverLookupIPv4WaitsForEarlierServerAfterLastFails(t *testing.T) {
	first := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
				return aReply(msg, "1.1.1.1"), nil
			}
		},
	}
	second := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, errors.New("network unreachable")
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{
		DnsServers: []DnsServer{first, second},
		Interval:   100 * time.Millisecond,
	})

	ips, err := resolver.LookupIPv4(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "1.1.1.1" {
		t.Fatalf("expected [1.1.1.1], got %v", ips)
	}
}

func TestDnsServerToResolverLookupIPv4GivesPendingServerOnlyItsOwnTimeout(t *testing.T) {
	failing := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, errors.New("failed")
		},
	}
	hanging := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	// t=0: first fails, second starts and hangs; t=2s: third starts and fails.
	// Second then gets 2s more (4s since its start), well before the 8s overall timeout.
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{
		DnsServers: []DnsServer{failing, hanging, failing},
		Interval:   2 * time.Second,
	})

	start := time.Now()
	_, err := resolver.LookupIPv4(context.Background(), "example.com")
	elapsed := time.Since(start)
	if !errors.Is(err, ErrAllServersFailed) {
		t.Fatalf("expected %v, got %v", ErrAllServersFailed, err)
	}
	if elapsed < perServerTimeout-100*time.Millisecond || elapsed > perServerTimeout+time.Second {
		t.Fatalf("expected to give up after about %v, took %v", perServerTimeout, elapsed)
	}
}

func TestDnsServerToResolverErrorIncludesServerErrors(t *testing.T) {
	cause := errors.New("connection refused")
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, cause
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server, server}})

	_, err := resolver.LookupIPv4(context.Background(), "example.com")
	if !errors.Is(err, ErrAllServersFailed) || !errors.Is(err, cause) {
		t.Fatalf("expected error wrapping %v and %v, got %v", ErrAllServersFailed, cause, err)
	}
}

func TestDnsServerToResolverZeroIntervalStruct(t *testing.T) {
	// with a zero Interval every server would start at once; the default must apply
	first := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			time.Sleep(50 * time.Millisecond)
			return aReply(msg, "1.1.1.1"), nil
		},
	}
	second := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			t.Error("second server should not be queried")
			return nil, errors.New("unexpected")
		},
	}
	resolver := &DnsServerToResolver{DnsServers: []DnsServer{first, second}}

	ips, err := resolver.LookupIPv4(context.Background(), "example.com")
	if err != nil || len(ips) != 1 {
		t.Fatalf("expected one ip, got %v, %v", ips, err)
	}
}

func TestDnsServerToResolverFollowsUnresolvedCNAME(t *testing.T) {
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			if msg.Question[0].Name == "a.example.com." {
				return cnameReply(msg, "b.example.com."), nil
			}
			return aReply(msg, "5.5.5.5"), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ips, err := resolver.LookupIPv4(context.Background(), "a.example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "5.5.5.5" {
		t.Fatalf("expected [5.5.5.5], got %v", ips)
	}
}

func TestDnsServerToResolverTruncatedCNAMEOnlyRetriesWithTCP(t *testing.T) {
	var (
		mu      sync.Mutex
		queries []string
	)
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			mu.Lock()
			queries = append(queries, fmt.Sprintf("%s/%v", msg.Question[0].Name, tcp))
			mu.Unlock()
			if !tcp {
				resp := cnameReply(msg, "b.example.com.")
				resp.Truncated = true
				return resp, nil
			}
			resp := aReply(msg, "6.6.6.6")
			resp.Answer = append(cnameReply(msg, "b.example.com.").Answer, resp.Answer...)
			resp.Answer[1].Header().Name = "b.example.com."
			return resp, nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ips, err := resolver.LookupIPv4(context.Background(), "a.example.com")
	if err != nil {
		t.Fatalf("LookupIPv4 returned error: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "6.6.6.6" {
		t.Fatalf("expected [6.6.6.6], got %v", ips)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"a.example.com./false", "a.example.com./true"}
	if fmt.Sprint(queries) != fmt.Sprint(want) {
		t.Fatalf("expected queries %v, got %v", want, queries)
	}
}

func TestDnsServerToResolverDoesNotFollowNODATACNAME(t *testing.T) {
	var queries atomic.Int32
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			queries.Add(1)
			resp := cnameReply(msg, "b.example.com.")
			resp.Ns = []mdns.RR{&mdns.SOA{
				Hdr: mdns.RR_Header{Name: "example.com.", Rrtype: mdns.TypeSOA, Class: mdns.ClassINET, Ttl: 60},
				Ns:  "ns.example.com.", Mbox: "admin.example.com.",
			}}
			return resp, nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	if _, err := resolver.LookupIPv6(context.Background(), "a.example.com"); err == nil {
		t.Fatal("expected error")
	}
	if n := queries.Load(); n != 1 {
		t.Fatalf("expected 1 query, got %d", n)
	}
}

func TestDnsServerToResolverCNAMELoopIsBounded(t *testing.T) {
	var queries atomic.Int32
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			queries.Add(1)
			if msg.Question[0].Name == "a.example.com." {
				return cnameReply(msg, "b.example.com."), nil
			}
			return cnameReply(msg, "a.example.com."), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	start := time.Now()
	if _, err := resolver.LookupIPv4(context.Background(), "a.example.com"); err == nil {
		t.Fatal("expected error")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("cname loop was not cut short, took %v", time.Since(start))
	}
	if n := queries.Load(); n > maxCNAMEFollows+1 {
		t.Fatalf("expected at most %d queries, got %d", maxCNAMEFollows+1, n)
	}
}

func TestDnsServerToResolverLookupECHUsesSeparateMessages(t *testing.T) {
	var (
		mu   sync.Mutex
		msgs = map[*mdns.Msg]bool{}
	)
	failing := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			mu.Lock()
			msgs[msg] = true
			mu.Unlock()
			msg.Id = mdns.Id() // like DnsServerConcurrent does
			return nil, errors.New("failed")
		},
	}
	ok := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			mu.Lock()
			msgs[msg] = true
			mu.Unlock()
			msg.Id = mdns.Id()
			return httpsReply(msg, []byte{1, 2, 3}), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{
		DnsServers: []DnsServer{failing, failing, ok},
		Interval:   10 * time.Millisecond,
	})

	ech, err := resolver.LookupECH(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupECH returned error: %v", err)
	}
	if string(ech) != string([]byte{1, 2, 3}) {
		t.Fatalf("unexpected ech %v", ech)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) != 3 {
		t.Fatalf("expected 3 distinct messages, got %d", len(msgs))
	}
}

func TestDnsServerToResolverLookupECHNilResponse(t *testing.T) {
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	if _, err := resolver.LookupECH(context.Background(), "example.com"); err == nil {
		t.Fatal("expected error")
	}
}

func TestDnsServerToResolverLookupECHRetriesTruncatedWithTCP(t *testing.T) {
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			if !tcp {
				return truncatedReply(msg), nil
			}
			return httpsReply(msg, []byte{4, 5}), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ech, err := resolver.LookupECH(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupECH returned error: %v", err)
	}
	if len(ech) != 2 {
		t.Fatalf("unexpected ech %v", ech)
	}
}

func TestDnsServerToResolverLookupEch(t *testing.T) {
	t.Skip()
	resolver := DefaultCfResolver()
	ech, err := resolver.LookupECH(context.Background(), "")
	if err != nil {
		t.Fatalf("LookupECH returned error: %v", err)
	}
	if len(ech) == 0 {
		t.Fatal("expected ech, got empty")
	}
	log.Println(ech)
}
