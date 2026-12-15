package tls_test

import (
	"bytes"
	"context"
	gotls "crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/5vnetwork/vx-core/app/util"
	"github.com/5vnetwork/vx-core/common/protocol/tls/cert"
	"golang.org/x/crypto/cryptobyte"

	. "github.com/5vnetwork/vx-core/transport/security/tls"
)

// keySetBytes encodes one key set the way util.ExecuteECH does:
// uint16 len | private key | uint16 len | ECHConfig.
func keySetBytes(priv, config []byte) []byte {
	var b cryptobyte.Builder
	b.AddUint16LengthPrefixed(func(c *cryptobyte.Builder) { c.AddBytes(priv) })
	b.AddUint16LengthPrefixed(func(c *cryptobyte.Builder) { c.AddBytes(config) })
	return b.BytesOrPanic()
}

func TestConvertToGoECHKeysEmpty(t *testing.T) {
	keys, err := ConvertToGoECHKeys(nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("expected no keys, got %d", len(keys))
	}
}

func TestConvertToGoECHKeysSingle(t *testing.T) {
	keys, err := ConvertToGoECHKeys(keySetBytes([]byte{1, 2, 3}, []byte{4, 5}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys))
	}
	if !bytes.Equal(keys[0].PrivateKey, []byte{1, 2, 3}) {
		t.Errorf("private key = %v", keys[0].PrivateKey)
	}
	if !bytes.Equal(keys[0].Config, []byte{4, 5}) {
		t.Errorf("config = %v", keys[0].Config)
	}
}

func TestConvertToGoECHKeysMultiple(t *testing.T) {
	data := append(keySetBytes([]byte{1}, []byte{2, 2}), keySetBytes([]byte{3, 3, 3}, nil)...)
	data = append(data, keySetBytes(nil, []byte{4})...)

	keys, err := ConvertToGoECHKeys(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []gotls.EncryptedClientHelloKey{
		{PrivateKey: []byte{1}, Config: []byte{2, 2}},
		{PrivateKey: []byte{3, 3, 3}, Config: []byte{}},
		{PrivateKey: []byte{}, Config: []byte{4}},
	}
	if len(keys) != len(want) {
		t.Fatalf("expected %d keys, got %d", len(want), len(keys))
	}
	for i := range want {
		if !bytes.Equal(keys[i].PrivateKey, want[i].PrivateKey) || !bytes.Equal(keys[i].Config, want[i].Config) {
			t.Errorf("key %d = %+v, want %+v", i, keys[i], want[i])
		}
	}
}

func TestConvertToGoECHKeysFromExecuteECH(t *testing.T) {
	_, keySet, err := util.ExecuteECH("public.example.com")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := ConvertToGoECHKeys(keySet)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("expected 1 key, got %d", len(keys))
	}
	if len(keys[0].PrivateKey) != 32 {
		t.Errorf("private key length = %d, want 32", len(keys[0].PrivateKey))
	}
	if len(keys[0].Config) == 0 {
		t.Error("empty config")
	}
}

func TestConvertToGoECHKeysInvalid(t *testing.T) {
	valid := keySetBytes([]byte{1, 2, 3, 4}, []byte{5, 6, 7})
	// every proper prefix of a key set is malformed
	for n := 1; n < len(valid); n++ {
		keys, err := ConvertToGoECHKeys(valid[:n])
		if !errors.Is(err, ErrInvalidLen) {
			t.Errorf("prefix of length %d: expected ErrInvalidLen, got keys %v, err %v", n, keys, err)
		}
	}

	t.Run("trailing byte after a valid key set", func(t *testing.T) {
		keys, err := ConvertToGoECHKeys(append(append([]byte{}, valid...), 0))
		if !errors.Is(err, ErrInvalidLen) {
			t.Fatalf("expected ErrInvalidLen, got %v", err)
		}
		// the key sets before the malformed one are still returned
		if len(keys) != 1 {
			t.Fatalf("expected the 1 valid key set before the error, got %d", len(keys))
		}
	})

	t.Run("key length past the end", func(t *testing.T) {
		if _, err := ConvertToGoECHKeys([]byte{0xff, 0xff, 1, 2}); !errors.Is(err, ErrInvalidLen) {
			t.Fatalf("expected ErrInvalidLen, got %v", err)
		}
	})

	t.Run("config length past the end", func(t *testing.T) {
		if _, err := ConvertToGoECHKeys([]byte{0, 1, 9, 0xff, 0xff, 1}); !errors.Is(err, ErrInvalidLen) {
			t.Fatalf("expected ErrInvalidLen, got %v", err)
		}
	})
}

type fakeECHResolver struct {
	ech     []byte
	err     error
	calls   atomic.Int32
	lastDom atomic.Value
}

func (f *fakeECHResolver) LookupECH(ctx context.Context, domain string) ([]byte, error) {
	f.calls.Add(1)
	f.lastDom.Store(domain)
	return f.ech, f.err
}

func newEngine(t *testing.T, config *TlsConfig, resolver *fakeECHResolver) *Engine {
	t.Helper()
	engineConfig := EngineConfig{Config: config}
	// avoid a typed nil in the interface
	if resolver != nil {
		engineConfig.DnsServer = resolver
	}
	engine, err := NewEngine(engineConfig)
	if err != nil {
		t.Fatalf("NewEngine returned error: %v", err)
	}
	return engine
}

func TestApplyECHStaticConfigTakesPrecedence(t *testing.T) {
	resolver := &fakeECHResolver{ech: []byte{9, 9}}
	engine := newEngine(t, &TlsConfig{EchConfig: []byte{1, 2, 3}, EnableEch: true}, resolver)

	config := &gotls.Config{ServerName: "example.com"}
	engine.ApplyECH(config)

	if !bytes.Equal(config.EncryptedClientHelloConfigList, []byte{1, 2, 3}) {
		t.Fatalf("ech config list = %v, want [1 2 3]", config.EncryptedClientHelloConfigList)
	}
	if n := resolver.calls.Load(); n != 0 {
		t.Fatalf("resolver should not be queried when a static config is set, got %d calls", n)
	}
}

func TestApplyECHLooksUpServerName(t *testing.T) {
	resolver := &fakeECHResolver{ech: []byte{7, 8}}
	engine := newEngine(t, &TlsConfig{EnableEch: true}, resolver)

	config := &gotls.Config{ServerName: "ech.example.com"}
	engine.ApplyECH(config)

	if !bytes.Equal(config.EncryptedClientHelloConfigList, []byte{7, 8}) {
		t.Fatalf("ech config list = %v, want [7 8]", config.EncryptedClientHelloConfigList)
	}
	if got, _ := resolver.lastDom.Load().(string); got != "ech.example.com" {
		t.Fatalf("resolver queried for %q, want ech.example.com", got)
	}
}

func TestApplyECHLeavesConfigUnsetWhen(t *testing.T) {
	tests := []struct {
		name       string
		config     *TlsConfig
		resolver   *fakeECHResolver
		serverName string
		wantCalls  int32
	}{
		{
			name:       "ech disabled",
			config:     &TlsConfig{},
			resolver:   &fakeECHResolver{ech: []byte{1}},
			serverName: "example.com",
		},
		{
			name:       "no resolver",
			config:     &TlsConfig{EnableEch: true},
			serverName: "example.com",
		},
		{
			name:     "no server name",
			config:   &TlsConfig{EnableEch: true},
			resolver: &fakeECHResolver{ech: []byte{1}},
		},
		{
			name:       "lookup fails",
			config:     &TlsConfig{EnableEch: true},
			resolver:   &fakeECHResolver{err: errors.New("no https record")},
			serverName: "example.com",
			wantCalls:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := newEngine(t, tt.config, tt.resolver)
			config := &gotls.Config{ServerName: tt.serverName}
			engine.ApplyECH(config)
			if config.EncryptedClientHelloConfigList != nil {
				t.Fatalf("expected no ech config list, got %v", config.EncryptedClientHelloConfigList)
			}
			if tt.resolver != nil && tt.resolver.calls.Load() != tt.wantCalls {
				t.Fatalf("expected %d resolver calls, got %d", tt.wantCalls, tt.resolver.calls.Load())
			}
		})
	}
}

func TestEngineGetTLSConfigAppliesECH(t *testing.T) {
	resolver := &fakeECHResolver{ech: []byte{5, 6}}
	engine := newEngine(t, &TlsConfig{EnableEch: true, ServerName: "ech.example.com"}, resolver)

	config := engine.GetTLSConfig()
	if !bytes.Equal(config.EncryptedClientHelloConfigList, []byte{5, 6}) {
		t.Fatalf("ech config list = %v, want [5 6]", config.EncryptedClientHelloConfigList)
	}
}

func TestGetTLSConfigInvalidECHKey(t *testing.T) {
	if _, err := GetTLSConfig(&TlsConfig{EchKey: []byte{0, 5, 1}}); err == nil {
		t.Fatal("expected error for a malformed ech key")
	}
}

// handshake runs a TLS handshake over a loopback connection and returns the
// connection states seen by the client and the server.
func handshake(t *testing.T, clientConfig, serverConfig *gotls.Config) (gotls.ConnectionState, gotls.ConnectionState, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	deadline := time.Now().Add(10 * time.Second)

	type result struct {
		state gotls.ConnectionState
		err   error
	}
	serverDone := make(chan result, 1)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			serverDone <- result{err: err}
			return
		}
		defer raw.Close()
		raw.SetDeadline(deadline)
		conn := gotls.Server(raw, serverConfig)
		err = conn.Handshake()
		serverDone <- result{conn.ConnectionState(), err}
	}()

	clientRaw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer clientRaw.Close()
	clientRaw.SetDeadline(deadline)
	clientConn := gotls.Client(clientRaw, clientConfig)
	clientErr := clientConn.Handshake()
	clientRaw.Close()
	server := <-serverDone
	return clientConn.ConnectionState(), server.state, errors.Join(clientErr, server.err)
}

// echServerConfig returns a server config holding keySet, and a pool that
// trusts the server's certificate.
func echServerConfig(t *testing.T, keySet []byte) (*gotls.Config, *x509.CertPool) {
	t.Helper()
	generated := cert.MustGenerate(nil,
		cert.CommonName("secret.example.com"),
		cert.DNSNames("secret.example.com", "public.example.com"))
	config, err := GetTLSConfig(&TlsConfig{
		Certificates: []*Certificate{ParseCertificate(generated)},
		EchKey:       keySet,
	})
	if err != nil {
		t.Fatalf("GetTLSConfig returned error: %v", err)
	}
	certPEM, _ := generated.ToPEM()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to add server certificate to pool")
	}
	return config, pool
}

func TestECHHandshakeAccepted(t *testing.T) {
	configList, keySet, err := util.ExecuteECH("public.example.com")
	if err != nil {
		t.Fatal(err)
	}
	serverConfig, _ := echServerConfig(t, keySet)
	if len(serverConfig.EncryptedClientHelloKeys) != 1 {
		t.Fatalf("expected 1 server ech key, got %d", len(serverConfig.EncryptedClientHelloKeys))
	}

	engine := newEngine(t, &TlsConfig{
		ServerName:    "secret.example.com",
		AllowInsecure: true,
		EchConfig:     configList,
	}, nil)
	clientConfig := engine.GetTLSConfig()

	clientState, serverState, err := handshake(t, clientConfig, serverConfig)
	if err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	if !clientState.ECHAccepted {
		t.Error("client: ech not accepted")
	}
	if !serverState.ECHAccepted {
		t.Error("server: ech not accepted")
	}
	// the server sees the inner, encrypted server name
	if serverState.ServerName != "secret.example.com" {
		t.Errorf("server saw server name %q, want secret.example.com", serverState.ServerName)
	}
}

func TestECHHandshakeRejectedWithOtherKey(t *testing.T) {
	configList, _, err := util.ExecuteECH("public.example.com")
	if err != nil {
		t.Fatal(err)
	}
	// the server holds a different key than the one the client encrypts to
	_, otherKeySet, err := util.ExecuteECH("public.example.com")
	if err != nil {
		t.Fatal(err)
	}
	serverConfig, roots := echServerConfig(t, otherKeySet)

	clientConfig := newEngine(t, &TlsConfig{
		ServerName:    "secret.example.com",
		AllowInsecure: true,
		EchConfig:     configList,
	}, nil).GetTLSConfig()
	// on rejection the client always verifies the outer handshake's certificate
	// for the public name, whatever InsecureSkipVerify says
	clientConfig.RootCAs = roots

	clientState, _, err := handshake(t, clientConfig, serverConfig)
	if err == nil {
		t.Fatal("expected the handshake to fail when the server cannot decrypt the ech")
	}
	if clientState.ECHAccepted {
		t.Fatal("ech must not be accepted")
	}
	var rejection *gotls.ECHRejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("expected an ECHRejectionError, got %v", err)
	}
}
