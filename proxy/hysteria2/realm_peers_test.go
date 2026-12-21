package hysteria2

import (
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newPeerTrackingRuntime() *realmServerRuntime {
	return &realmServerRuntime{
		punchedPeers:   make(map[netip.AddrPort]*realmPunchAttempt),
		connectedPeers: make(map[netip.AddrPort]int),
	}
}

func udpAddr(t *testing.T, s string) *net.UDPAddr {
	t.Helper()
	return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(s))
}

// agePunch makes the punch attempt recorded for addr older than the TTL.
func agePunch(r *realmServerRuntime, addr netip.AddrPort) {
	r.peerMu.Lock()
	defer r.peerMu.Unlock()
	r.punchedPeers[peerAddrMapKey(addr)].at = time.Now().Add(-realmPunchedPeerTTL - time.Second)
}

func pendingPunches(r *realmServerRuntime) int {
	r.peerMu.Lock()
	defer r.peerMu.Unlock()
	return len(r.punchedPeers)
}

func assertPeers(t *testing.T, r *realmServerRuntime, want int) {
	t.Helper()
	if got := r.connectedPeerCount(); got != want {
		t.Fatalf("connectedPeerCount() = %d, want %d", got, want)
	}
}

func TestRealmPeers_PunchThenConnect(t *testing.T) {
	r := newPeerTrackingRuntime()
	addr := udpAddr(t, "203.0.113.5:40000")

	r.notePunchedPeer(addr.AddrPort())
	assertPeers(t, r, 0) // punched but not yet connected

	r.notePeerConnected(addr)
	assertPeers(t, r, 1)

	r.notePeerDisconnected(addr)
	assertPeers(t, r, 0)
}

func TestRealmPeers_StatusPollBetweenPunchAndConnect(t *testing.T) {
	r := newPeerTrackingRuntime()
	addr := udpAddr(t, "203.0.113.5:40000")

	r.notePunchedPeer(addr.AddrPort())
	// Several status polls before the QUIC handshake completes must not
	// forget the punched peer.
	for range 3 {
		assertPeers(t, r, 0)
	}
	r.notePeerConnected(addr)
	assertPeers(t, r, 1)
}

func TestRealmPeers_ConnectWithoutPunchNotCounted(t *testing.T) {
	r := newPeerTrackingRuntime()
	addr := udpAddr(t, "198.51.100.7:1234")

	r.notePeerConnected(addr)
	assertPeers(t, r, 0)
	r.notePeerDisconnected(addr) // must not panic or go negative
	assertPeers(t, r, 0)
}

func TestRealmPeers_DisconnectUnknownIsNoop(t *testing.T) {
	r := newPeerTrackingRuntime()
	r.notePeerDisconnected(udpAddr(t, "198.51.100.7:1234"))
	assertPeers(t, r, 0)
}

func TestRealmPeers_IPv4MappedIPv6MatchesIPv4(t *testing.T) {
	r := newPeerTrackingRuntime()

	// Punch reported over a dual-stack socket, QUIC connect seen as plain IPv4.
	r.notePunchedPeer(netip.MustParseAddrPort("[::ffff:203.0.113.5]:40000"))
	r.notePeerConnected(udpAddr(t, "203.0.113.5:40000"))
	assertPeers(t, r, 1)

	// And the reverse direction on disconnect.
	r.notePeerDisconnected(udpAddr(t, "[::ffff:203.0.113.5]:40000"))
	assertPeers(t, r, 0)
}

func TestRealmPeers_MultipleConnectionsSameAddr(t *testing.T) {
	r := newPeerTrackingRuntime()
	addr := udpAddr(t, "203.0.113.5:40000")

	r.notePunchedPeer(addr.AddrPort())
	r.notePeerConnected(addr)
	// A reconnect from the same address before the old connection's
	// Disconnect fires is still the same peer.
	r.notePeerConnected(addr)
	assertPeers(t, r, 1)

	r.notePeerDisconnected(addr)
	assertPeers(t, r, 1)
	r.notePeerDisconnected(addr)
	assertPeers(t, r, 0)
}

func TestRealmPeers_MultiplePeers(t *testing.T) {
	r := newPeerTrackingRuntime()
	a := udpAddr(t, "203.0.113.5:40000")
	b := udpAddr(t, "203.0.113.6:40001")
	c := udpAddr(t, "[2001:db8::1]:40002")

	for _, addr := range []*net.UDPAddr{a, b, c} {
		r.notePunchedPeer(addr.AddrPort())
		r.notePeerConnected(addr)
	}
	assertPeers(t, r, 3)

	r.notePeerDisconnected(b)
	assertPeers(t, r, 2)
}

func TestRealmPeers_ReconnectAfterDisconnectNeedsNewPunch(t *testing.T) {
	r := newPeerTrackingRuntime()
	addr := udpAddr(t, "203.0.113.5:40000")

	r.notePunchedPeer(addr.AddrPort())
	r.notePeerConnected(addr)
	r.notePeerDisconnected(addr)

	r.notePeerConnected(addr)
	assertPeers(t, r, 0)
}

func TestRealmPeers_StalePunchExpires(t *testing.T) {
	r := newPeerTrackingRuntime()
	addr := udpAddr(t, "203.0.113.5:40000")

	r.notePunchedPeer(addr.AddrPort())
	agePunch(r, addr.AddrPort())

	assertPeers(t, r, 0) // prunes the stale punch
	if pending := pendingPunches(r); pending != 0 {
		t.Fatalf("stale punched peer not pruned: %d pending", pending)
	}

	r.notePeerConnected(addr)
	assertPeers(t, r, 0)
}

func TestRealmPeers_FreshPunchSurvivesPrune(t *testing.T) {
	r := newPeerTrackingRuntime()
	stale := udpAddr(t, "203.0.113.5:40000")
	fresh := udpAddr(t, "203.0.113.6:40001")

	r.notePunchedPeer(stale.AddrPort())
	agePunch(r, stale.AddrPort())

	// Recording a new punch prunes the stale one but keeps itself.
	r.notePunchedPeer(fresh.AddrPort())
	r.notePeerConnected(stale)
	r.notePeerConnected(fresh)
	assertPeers(t, r, 1)
}

func TestRealmPeers_Concurrent(t *testing.T) {
	r := newPeerTrackingRuntime()
	const n = 50
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			addr := &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(i)), Port: 40000 + i}
			r.notePunchedPeer(addr.AddrPort())
			r.notePeerConnected(addr)
			_ = r.connectedPeerCount()
			if i%2 == 0 {
				r.notePeerDisconnected(addr)
			}
		}(i)
	}
	wg.Wait()
	assertPeers(t, r, n/2)
}

// --- Inbound wiring ---

type fakeUser struct {
	uid, secret string
	counter     atomic.Uint64
}

func (u *fakeUser) Uid() string              { return u.uid }
func (u *fakeUser) Secret() string           { return u.secret }
func (u *fakeUser) Counter() *atomic.Uint64 { return &u.counter }

func newRealmTestInbound(t *testing.T, statsUser bool) *Inbound {
	t.Helper()
	in, err := NewInbound(&InboundConfig{StatsUser: statsUser})
	if err != nil {
		t.Fatal(err)
	}
	in.AddUser(&fakeUser{uid: "u1", secret: "s1"})
	in.realmRuntime = newPeerTrackingRuntime()
	return in
}

func TestInbound_RealmPeersIndependentOfStatsUser(t *testing.T) {
	for _, statsUser := range []bool{false, true} {
		in := newRealmTestInbound(t, statsUser)
		addr := udpAddr(t, "203.0.113.5:40000")

		in.realmRuntime.notePunchedPeer(addr.AddrPort())
		in.Connect(addr, "s1", 0)
		if _, _, _, peers := in.RealmStatus(); peers != 1 {
			t.Fatalf("statsUser=%v: peers after connect = %d, want 1", statsUser, peers)
		}

		in.Disconnect(addr, "u1", nil)
		if _, _, _, peers := in.RealmStatus(); peers != 0 {
			t.Fatalf("statsUser=%v: peers after disconnect = %d, want 0", statsUser, peers)
		}

		in.cLock.RLock()
		tracked := len(in.srcAddrMap)
		in.cLock.RUnlock()
		if !statsUser && tracked != 0 {
			t.Fatalf("srcAddrMap should stay unused without StatsUser, has %d entries", tracked)
		}
	}
}

func TestInbound_UnauthenticatedConnectNotCounted(t *testing.T) {
	in := newRealmTestInbound(t, false)
	addr := udpAddr(t, "203.0.113.5:40000")

	in.realmRuntime.notePunchedPeer(addr.AddrPort())
	in.Connect(addr, "wrong-secret", 0)
	if _, _, _, peers := in.RealmStatus(); peers != 0 {
		t.Fatalf("peers = %d, want 0 for unknown secret", peers)
	}
}

func TestInbound_NoRealmRuntime(t *testing.T) {
	in, err := NewInbound(&InboundConfig{})
	if err != nil {
		t.Fatal(err)
	}
	in.AddUser(&fakeUser{uid: "u1", secret: "s1"})
	addr := udpAddr(t, "203.0.113.5:40000")

	// Must not panic without a realm runtime.
	in.Connect(addr, "s1", 0)
	in.Disconnect(addr, "u1", nil)
	if active, _, _, peers := in.RealmStatus(); active || peers != 0 {
		t.Fatalf("RealmStatus() = active %v peers %d, want inactive and 0", active, peers)
	}
}

// The punch completes on IPv4 but the client's QUIC arrives from its IPv6
// candidate (seen on a dual-stack [::] socket): still one peer.
func TestRealmPeers_DualStackConnectFromOtherCandidate(t *testing.T) {
	r := newPeerTrackingRuntime()
	v4 := netip.MustParseAddrPort("106.119.27.188:31569")
	v6 := netip.MustParseAddrPort("[240e:440:14:363e:8510:cbd0:5808:cb6a]:50567")

	r.notePunchedPeer(v4, v6, v4) // candidates + result.PeerAddr
	r.notePeerConnected(net.UDPAddrFromAddrPort(v6))
	assertPeers(t, r, 1)

	// The attempt is consumed: its IPv4 candidate is no longer pending, so a
	// later connection from it is not double counted.
	if n := pendingPunches(r); n != 0 {
		t.Fatalf("attempt not consumed: %d pending", n)
	}
	r.notePeerConnected(net.UDPAddrFromAddrPort(v4))
	assertPeers(t, r, 1)

	r.notePeerDisconnected(net.UDPAddrFromAddrPort(v6))
	assertPeers(t, r, 0)
}

// A newer attempt that reuses an address keeps it when an older attempt
// sharing that address is consumed.
func TestRealmPeers_OverlappingAttempts(t *testing.T) {
	r := newPeerTrackingRuntime()
	a := netip.MustParseAddrPort("203.0.113.5:40000")
	shared := netip.MustParseAddrPort("[2001:db8::1]:40000")
	b := netip.MustParseAddrPort("203.0.113.6:40001")

	r.notePunchedPeer(a, shared)
	r.notePunchedPeer(b, shared) // takes over "shared"
	r.notePeerConnected(net.UDPAddrFromAddrPort(a))
	assertPeers(t, r, 1)
	r.notePeerConnected(net.UDPAddrFromAddrPort(shared))
	assertPeers(t, r, 2)
	if n := pendingPunches(r); n != 0 {
		t.Fatalf("attempts not consumed: %d pending", n)
	}
}

func TestRealmPeers_EmptyPunchIgnored(t *testing.T) {
	r := newPeerTrackingRuntime()
	r.notePunchedPeer()
	r.notePunchedPeer(netip.AddrPort{})
	if n := pendingPunches(r); n != 0 {
		t.Fatalf("empty punch recorded: %d pending", n)
	}
}
