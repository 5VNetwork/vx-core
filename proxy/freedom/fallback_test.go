package freedom

import (
	"context"
	"errors"
	gonet "net"
	"sync"
	"testing"
	"time"

	"github.com/5vnetwork/vx-core/common/net"
	"github.com/5vnetwork/vx-core/common/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDialer struct {
	mu     sync.Mutex
	delays map[string]time.Duration
	errs   map[string]error
	dialed []string
	conns  map[string]*trackedConn
}

type trackedConn struct {
	gonet.Conn
	closed chan struct{}
	once   sync.Once
}

func (t *trackedConn) Close() error {
	t.once.Do(func() { close(t.closed) })
	return t.Conn.Close()
}

func (f *fakeDialer) Dial(ctx context.Context, dst net.Destination) (net.Conn, error) {
	key := dst.Address.String()
	f.mu.Lock()
	f.dialed = append(f.dialed, key)
	d, e := f.delays[key], f.errs[key]
	f.mu.Unlock()
	time.Sleep(d)
	if e != nil {
		return nil, e
	}
	a, _ := gonet.Pipe()
	c := &trackedConn{Conn: a, closed: make(chan struct{})}
	f.mu.Lock()
	f.conns[key] = c
	f.mu.Unlock()
	return c, nil
}

func newFake() *fakeDialer {
	return &fakeDialer{delays: map[string]time.Duration{}, errs: map[string]error{}, conns: map[string]*trackedConn{}}
}

func sessCtx(domain string) context.Context {
	return session.ContextWithInfo(context.Background(), &session.Info{SniffedDomain: domain})
}

var ipDst = net.TCPDestination(net.IPAddress([]byte{1, 2, 3, 4}), 443)

func TestFallback_PrimaryFastNoFallback(t *testing.T) {
	f := newFake()
	h := &FreedomHandler{Dialer: f, FallbackInterval: 50 * time.Millisecond}
	conn, err := h.dial(sessCtx("example.com"), ipDst)
	require.NoError(t, err)
	defer conn.Close()
	time.Sleep(80 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, []string{"1.2.3.4"}, f.dialed)
}

func TestFallback_FallbackWinsAndLoserClosed(t *testing.T) {
	f := newFake()
	f.delays["1.2.3.4"] = 200 * time.Millisecond
	h := &FreedomHandler{Dialer: f, FallbackInterval: 20 * time.Millisecond}
	conn, err := h.dial(sessCtx("example.com"), ipDst)
	require.NoError(t, err)
	defer conn.Close()
	f.mu.Lock()
	assert.Same(t, f.conns["example.com"], conn)
	f.mu.Unlock()
	// the slow original dial is not cancelled; its conn gets closed when it arrives
	time.Sleep(250 * time.Millisecond)
	f.mu.Lock()
	loser := f.conns["1.2.3.4"]
	f.mu.Unlock()
	require.NotNil(t, loser)
	select {
	case <-loser.closed:
	case <-time.After(time.Second):
		t.Fatal("losing conn not closed")
	}
}

func TestFallback_PrimaryWinsAfterFallbackStarted(t *testing.T) {
	f := newFake()
	f.delays["1.2.3.4"] = 40 * time.Millisecond
	f.delays["example.com"] = 200 * time.Millisecond
	h := &FreedomHandler{Dialer: f, FallbackInterval: 10 * time.Millisecond}
	conn, err := h.dial(sessCtx("example.com"), ipDst)
	require.NoError(t, err)
	defer conn.Close()
	f.mu.Lock()
	assert.Same(t, f.conns["1.2.3.4"], conn)
	f.mu.Unlock()
}

func TestFallback_PrimaryFailsEarlyNoFallback(t *testing.T) {
	f := newFake()
	f.errs["1.2.3.4"] = errors.New("refused")
	h := &FreedomHandler{Dialer: f, FallbackInterval: 30 * time.Millisecond}
	_, err := h.dial(sessCtx("example.com"), ipDst)
	require.Error(t, err)
	time.Sleep(60 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, []string{"1.2.3.4"}, f.dialed)
}

func TestFallback_PrimaryFailsAfterFallbackStarted(t *testing.T) {
	f := newFake()
	f.delays["1.2.3.4"] = 40 * time.Millisecond
	f.errs["1.2.3.4"] = errors.New("refused")
	f.delays["example.com"] = 80 * time.Millisecond
	h := &FreedomHandler{Dialer: f, FallbackInterval: 10 * time.Millisecond}
	conn, err := h.dial(sessCtx("example.com"), ipDst)
	require.NoError(t, err)
	conn.Close()
}

func TestFallback_DisabledOrNoDomain(t *testing.T) {
	f := newFake()
	f.errs["1.2.3.4"] = errors.New("refused")
	h := &FreedomHandler{Dialer: f}
	_, err := h.dial(sessCtx("example.com"), ipDst)
	require.Error(t, err)

	h.FallbackInterval = time.Millisecond
	_, err = h.dial(context.Background(), ipDst)
	require.Error(t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, []string{"1.2.3.4", "1.2.3.4"}, f.dialed)
}
