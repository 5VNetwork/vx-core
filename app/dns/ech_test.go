package dns

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/5vnetwork/vx-core/common/net"
	mdns "github.com/miekg/dns"
)

func httpsRR(name string, values ...mdns.SVCBKeyValue) *mdns.HTTPS {
	return &mdns.HTTPS{SVCB: mdns.SVCB{
		Hdr: mdns.RR_Header{
			Name:   name,
			Rrtype: mdns.TypeHTTPS,
			Class:  mdns.ClassINET,
			Ttl:    60,
		},
		Priority: 1,
		Target:   ".",
		Value:    values,
	}}
}

func TestFindECH(t *testing.T) {
	const fqdn = "example.com."
	tests := []struct {
		name    string
		answers []mdns.RR
		want    []byte
	}{
		{
			name: "no answers",
		},
		{
			name: "https record with ech",
			answers: []mdns.RR{
				httpsRR(fqdn, &mdns.SVCBAlpn{Alpn: []string{"h2"}}, &mdns.SVCBECHConfig{ECH: []byte{1, 2}}),
			},
			want: []byte{1, 2},
		},
		{
			name: "https record without ech",
			answers: []mdns.RR{
				httpsRR(fqdn, &mdns.SVCBAlpn{Alpn: []string{"h2"}}),
			},
		},
		{
			name: "https record for another name",
			answers: []mdns.RR{
				httpsRR("other.com.", &mdns.SVCBECHConfig{ECH: []byte{1}}),
			},
		},
		{
			name: "skips other records and other names",
			answers: []mdns.RR{
				&mdns.CNAME{
					Hdr:    mdns.RR_Header{Name: fqdn, Rrtype: mdns.TypeCNAME, Class: mdns.ClassINET, Ttl: 60},
					Target: "cdn.example.net.",
				},
				httpsRR("other.com.", &mdns.SVCBECHConfig{ECH: []byte{9}}),
				httpsRR(fqdn),
				httpsRR(fqdn, &mdns.SVCBECHConfig{ECH: []byte{3}}),
			},
			want: []byte{3},
		},
		{
			name: "first ech wins",
			answers: []mdns.RR{
				httpsRR(fqdn, &mdns.SVCBECHConfig{ECH: []byte{4}}),
				httpsRR(fqdn, &mdns.SVCBECHConfig{ECH: []byte{5}}),
			},
			want: []byte{4},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findECH(&mdns.Msg{Answer: tt.answers}, fqdn)
			if !bytes.Equal(got, tt.want) {
				t.Fatalf("findECH = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDnsServerToResolverLookupECHSingleServer(t *testing.T) {
	var gotQuestion mdns.Question
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			gotQuestion = msg.Question[0]
			return httpsReply(msg, []byte{1, 2, 3}), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	// a domain without the trailing dot is made fully qualified
	ech, err := resolver.LookupECH(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupECH returned error: %v", err)
	}
	if !bytes.Equal(ech, []byte{1, 2, 3}) {
		t.Fatalf("ech = %v, want [1 2 3]", ech)
	}
	if gotQuestion.Name != "example.com." || gotQuestion.Qtype != mdns.TypeHTTPS {
		t.Fatalf("unexpected question %v", gotQuestion)
	}
}

func TestDnsServerToResolverLookupECHNoECHInResponse(t *testing.T) {
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			resp := noAnswerReply(msg)
			resp.Answer = []mdns.RR{httpsRR(msg.Question[0].Name, &mdns.SVCBAlpn{Alpn: []string{"h3"}})}
			return resp, nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	ech, err := resolver.LookupECH(context.Background(), "example.com")
	if err == nil {
		t.Fatalf("expected error, got ech %v", ech)
	}
}

func TestDnsServerToResolverLookupECHTruncatedWithoutECHOverTCP(t *testing.T) {
	var tcpQueries atomic.Int32
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			if tcp {
				tcpQueries.Add(1)
				return noAnswerReply(msg), nil
			}
			return truncatedReply(msg), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	if _, err := resolver.LookupECH(context.Background(), "example.com"); err == nil {
		t.Fatal("expected error")
	}
	if n := tcpQueries.Load(); n != 1 {
		t.Fatalf("expected 1 tcp query, got %d", n)
	}
}

func TestDnsServerToResolverLookupECHTruncatedTCPError(t *testing.T) {
	cause := errors.New("tcp refused")
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			if tcp {
				return nil, cause
			}
			return truncatedReply(msg), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	if _, err := resolver.LookupECH(context.Background(), "example.com"); !errors.Is(err, cause) {
		t.Fatalf("expected error wrapping %v, got %v", cause, err)
	}
}

func TestDnsServerToResolverLookupECHDoesNotRetryUntruncatedOverTCP(t *testing.T) {
	var tcpQueries atomic.Int32
	server := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			if tcp {
				tcpQueries.Add(1)
			}
			return noAnswerReply(msg), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{DnsServers: []DnsServer{server}})

	if _, err := resolver.LookupECH(context.Background(), "example.com"); err == nil {
		t.Fatal("expected error")
	}
	if n := tcpQueries.Load(); n != 0 {
		t.Fatalf("expected no tcp query, got %d", n)
	}
}

func TestDnsServerToResolverLookupECHFallsBackToServerWithECH(t *testing.T) {
	noECH := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return noAnswerReply(msg), nil
		},
	}
	withECH := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return httpsReply(msg, []byte{7}), nil
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{
		DnsServers: []DnsServer{noECH, withECH},
		Interval:   time.Second,
	})

	start := time.Now()
	ech, err := resolver.LookupECH(context.Background(), "example.com")
	if err != nil {
		t.Fatalf("LookupECH returned error: %v", err)
	}
	if !bytes.Equal(ech, []byte{7}) {
		t.Fatalf("ech = %v, want [7]", ech)
	}
	// the first server answered without ech: the second starts at once,
	// without waiting for the interval
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("fallback waited for the interval, took %v", elapsed)
	}
}

func TestDnsServerToResolverLookupECHAllServersFail(t *testing.T) {
	cause := errors.New("server down")
	failing := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			return nil, cause
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{
		DnsServers: []DnsServer{failing, failing},
		Interval:   10 * time.Millisecond,
	})

	_, err := resolver.LookupECH(context.Background(), "example.com")
	if !errors.Is(err, ErrAllServersFailed) || !errors.Is(err, cause) {
		t.Fatalf("expected error wrapping %v and %v, got %v", ErrAllServersFailed, cause, err)
	}
}

func TestDnsServerToResolverLookupECHContextCanceled(t *testing.T) {
	hanging := &fakeResolverDnsServer{
		handle: func(ctx context.Context, msg *mdns.Msg, tcp bool) (*mdns.Msg, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	resolver := NewDnsServerToResolver(DnsServerToResolverOption{
		DnsServers: []DnsServer{hanging, hanging},
		Interval:   time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := resolver.LookupECH(ctx, "example.com")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected %v, got %v", context.DeadlineExceeded, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("lookup did not stop with its context, took %v", elapsed)
	}
}

// fakeDnsResolver is an i.DnsResolver that only answers ECH lookups.
type fakeDnsResolver struct {
	ech     []byte
	err     error
	domains []string
}

func (f *fakeDnsResolver) LookupECH(ctx context.Context, domain string) ([]byte, error) {
	f.domains = append(f.domains, domain)
	return f.ech, f.err
}

func (f *fakeDnsResolver) LookupIP(ctx context.Context, domain string) ([]net.IP, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeDnsResolver) LookupIPv4(ctx context.Context, domain string) ([]net.IP, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeDnsResolver) LookupIPv6(ctx context.Context, domain string) ([]net.IP, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeDnsResolver) LookupIPSpeed(ctx context.Context, domain string) ([]net.IP, error) {
	return nil, errors.New("not implemented")
}

func TestInternalDnsLookupECHFromStaticRecord(t *testing.T) {
	resolver := &fakeDnsResolver{ech: []byte{9}}
	d := &InternalDns{
		// AQID is base64 for 01 02 03
		StaticDns: NewStaticDnsServer(nil, "ech.example.com. 3600 IN HTTPS 1 . alpn=h2 ech=AQID"),
		Resolver:  resolver,
	}

	ech, err := d.LookupECH(context.Background(), "ech.example.com")
	if err != nil {
		t.Fatalf("LookupECH returned error: %v", err)
	}
	if !bytes.Equal(ech, []byte{1, 2, 3}) {
		t.Fatalf("ech = %v, want [1 2 3]", ech)
	}
	if len(resolver.domains) != 0 {
		t.Fatalf("resolver should not be queried, got %v", resolver.domains)
	}
}

func TestInternalDnsLookupECHFallsBackToResolver(t *testing.T) {
	tests := []struct {
		name      string
		staticDns *StaticDnsServer
	}{
		{name: "no static dns"},
		{
			name:      "no static record for the domain",
			staticDns: NewStaticDnsServer(nil, "other.example.com. 3600 IN HTTPS 1 . ech=AQID"),
		},
		{
			name:      "static record without ech",
			staticDns: NewStaticDnsServer(nil, "ech.example.com. 3600 IN HTTPS 1 . alpn=h2"),
		},
		{
			name:      "only an A record for the domain",
			staticDns: NewStaticDnsServer(nil, "ech.example.com. 3600 IN A 1.2.3.4"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := &fakeDnsResolver{ech: []byte{9}}
			d := &InternalDns{StaticDns: tt.staticDns, Resolver: resolver}

			ech, err := d.LookupECH(context.Background(), "ech.example.com")
			if err != nil {
				t.Fatalf("LookupECH returned error: %v", err)
			}
			if !bytes.Equal(ech, []byte{9}) {
				t.Fatalf("ech = %v, want [9] from the resolver", ech)
			}
			if len(resolver.domains) != 1 || resolver.domains[0] != "ech.example.com" {
				t.Fatalf("resolver queried for %v, want [ech.example.com]", resolver.domains)
			}
		})
	}
}

func TestInternalDnsLookupECHResolverError(t *testing.T) {
	cause := errors.New("lookup failed")
	d := &InternalDns{Resolver: &fakeDnsResolver{err: cause}}

	if _, err := d.LookupECH(context.Background(), "ech.example.com"); !errors.Is(err, cause) {
		t.Fatalf("expected %v, got %v", cause, err)
	}
}

func TestECHResolverWrapper(t *testing.T) {
	var w ECHResolverWrapper

	if w.GetECHResolver() != nil {
		t.Fatal("expected no resolver before update")
	}
	if _, err := w.LookupECH(context.Background(), "example.com"); err == nil {
		t.Fatal("expected error without a resolver")
	}

	first := &fakeDnsResolver{ech: []byte{1}}
	w.UpdateECHResolver(first)
	if w.GetECHResolver() != first {
		t.Fatal("GetECHResolver did not return the stored resolver")
	}
	ech, err := w.LookupECH(context.Background(), "example.com")
	if err != nil || !bytes.Equal(ech, []byte{1}) {
		t.Fatalf("LookupECH = %v, %v, want [1]", ech, err)
	}
	if len(first.domains) != 1 || first.domains[0] != "example.com" {
		t.Fatalf("resolver queried for %v", first.domains)
	}

	// a later update replaces the resolver
	second := &fakeDnsResolver{ech: []byte{2}}
	w.UpdateECHResolver(second)
	ech, err = w.LookupECH(context.Background(), "example.com")
	if err != nil || !bytes.Equal(ech, []byte{2}) {
		t.Fatalf("LookupECH = %v, %v, want [2] after update", ech, err)
	}
	if len(first.domains) != 1 {
		t.Fatal("the replaced resolver was queried again")
	}
}
