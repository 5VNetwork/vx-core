package dispatcher_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/5vnetwork/vx-core/common/buf"
	. "github.com/5vnetwork/vx-core/common/dispatcher"
	"github.com/5vnetwork/vx-core/common/net"
	"github.com/5vnetwork/vx-core/common/net/udp"
	"github.com/5vnetwork/vx-core/common/session"
)

// silentAfterFirstHandler: the first flow answers its first packet and then
// silently drops everything; later flows echo every packet.
type silentAfterFirstHandler struct {
	flows atomic.Int32
}

func (h *silentAfterFirstHandler) HandleFlow(ctx context.Context, dst net.Destination, rw buf.ReaderWriter) error {
	n := h.flows.Add(1)
	answered := false
	for {
		mb, err := rw.ReadMultiBuffer()
		if err != nil {
			buf.ReleaseMulti(mb)
			return nil
		}
		if n == 1 && answered {
			buf.ReleaseMulti(mb)
			continue
		}
		answered = true
		if err := rw.WriteMultiBuffer(mb); err != nil {
			return nil
		}
	}
}

func TestPacketDispatcher0ReplacesLinkWithUnansweredPacket(t *testing.T) {
	dest := net.Destination{
		Address: net.ParseAddress("1.1.1.1"),
		Port:    53,
		Network: net.Network_UDP,
	}
	ctx := session.ContextWithInfo(context.Background(), &session.Info{})
	h := &silentAfterFirstHandler{}
	pd := NewPacketDispatcher0(ctx, h)
	defer pd.Close()

	var mu sync.Mutex
	var got []string
	pd.SetResponseCallback(func(p *udp.Packet) {
		mu.Lock()
		got = append(got, p.Payload.String())
		mu.Unlock()
		p.Payload.Release()
	})
	received := func(s string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, g := range got {
			if g == s {
				return true
			}
		}
		return false
	}
	send := func(s string) {
		b := buf.New()
		b.WriteString(s)
		if err := pd.DispatchPacket(dest, b); err != nil {
			t.Fatal(err)
		}
	}

	send("q1")
	time.Sleep(200 * time.Millisecond)
	if !received("q1") {
		t.Fatal("q1 not answered")
	}

	// link answered recently, so it is reused; the handler drops q2
	send("q2")
	time.Sleep(200 * time.Millisecond)
	if n := h.flows.Load(); n != 1 {
		t.Fatalf("expected the answering link to be reused, flows=%d", n)
	}
	if received("q2") {
		t.Fatal("q2 should have been dropped")
	}

	// q2 has been unanswered for more than 2s: the link must not be reused
	// even though its last response is within the 4s active window
	time.Sleep(2 * time.Second)
	send("q3")
	time.Sleep(200 * time.Millisecond)
	if n := h.flows.Load(); n != 2 {
		t.Fatalf("expected a new link to be created, flows=%d", n)
	}
	if !received("q3") {
		t.Fatal("q3 not answered by the new link")
	}
}
