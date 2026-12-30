package remote

import (
	"context"
	"errors"
	"image"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/CIPFZ/go-agent-platform/internal/protocol"
)

func (e *env) watch(t *testing.T, name string) *viewer {
	t.Helper()
	v := newViewer(t)
	res, err := e.m.Open(context.Background(), OpenRequest{SDP: v.offer, Holder: name, ClientID: name, View: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != ModeView {
		t.Fatalf("mode = %q", res.Mode)
	}
	v.answer(res.SDP)
	<-v.open
	return v
}

// who waits for a message about control in which controller has it.
func (v *viewer) who(controller string) map[string]any {
	v.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if m := v.message("who"); m["controller"] == controller {
			return m
		}
	}
	v.t.Fatalf("never told that %q has control", controller)
	return nil
}

func TestManyWatchAndOneOperates(t *testing.T) {
	e := newEnv(t, 0)
	alice, bob := e.watch(t, "alice"), e.watch(t, "bob")

	// Both see the one stream; the second begins with a keyframe.
	for _, v := range []*viewer{alice, bob} {
		first := <-v.packets
		if !beginsKeyframe(first.Payload) {
			t.Fatalf("the picture begins with %x", first.Payload)
		}
		for want := first.SequenceNumber + 1; want < first.SequenceNumber+10; want++ {
			if p := <-v.packets; p.SequenceNumber != want {
				t.Fatalf("packet %d after %d", p.SequenceNumber, want-1)
			}
		}
	}
	<-e.runs
	select {
	case <-e.runs:
		t.Error("the desktop is captured once per viewer")
	default:
	}

	// Watching neither takes the desktop nor lets anyone operate it.
	if err := e.m.InUse(); err != nil {
		t.Fatalf("InUse while people watch = %v", err)
	}
	alice.send(alice.input, `{"t":"kd","c":"KeyA"}`)
	alice.send(alice.input, `{"t":"md","b":0,"x":1,"y":1}`)
	time.Sleep(300 * time.Millisecond) // the channels are not ordered among each other

	alice.send(alice.control, `{"t":"take"}`)
	if m := alice.who("alice"); m["you"] != true || len(m["viewers"].([]any)) != 2 {
		t.Fatalf("alice is told %v", m)
	}
	if m := bob.who("alice"); m["you"] != false {
		t.Fatalf("bob is told %v", m)
	}
	var perr *protocol.Error
	if err := e.m.InUse(); !errors.As(err, &perr) || perr.Details["holder"] != "alice" {
		t.Fatalf("InUse = %v", err)
	}
	alice.send(alice.input, `{"t":"kd","c":"ShiftLeft"}`)
	waitFor(t, "alice's key", func() bool { return contains(e.in.calls(), "key shift true") })
	if contains(e.in.calls(), "key a true") || contains(e.in.calls(), "button left true") {
		t.Fatalf("a viewer operated the desktop: %v", e.in.calls())
	}

	// Asking politely is refused; insisting is not, and releases what the
	// other one held.
	bob.send(bob.control, `{"t":"take"}`)
	if m := bob.message("refused"); m["holder"] != "alice" {
		t.Fatalf("refused = %v", m)
	}
	bob.send(bob.control, `{"t":"take","force":true}`)
	if m := bob.who("bob"); m["you"] != true {
		t.Fatalf("bob is told %v", m)
	}
	waitFor(t, "release of alice's key", func() bool { return contains(e.in.calls(), "key shift true", "key shift false") })
	n := len(e.in.calls())
	alice.send(alice.input, `{"t":"kd","c":"KeyB"}`)
	bob.send(bob.input, `{"t":"kd","c":"KeyC"}`)
	waitFor(t, "bob's key", func() bool { return contains(e.in.calls()[n:], "key c true") })
	if contains(e.in.calls(), "key b true") {
		t.Fatal("alice still operates the desktop")
	}
	// Another page cannot open with control now, but it can watch.
	if _, err := e.m.Open(context.Background(), OpenRequest{SDP: newViewer(t).offer, Holder: "carol"}); !errors.As(err, &perr) || perr.Details["holder"] != "bob" {
		t.Fatalf("open for control = %v", err)
	}

	// Handing control back leaves both watching.
	bob.send(bob.control, `{"t":"yield"}`)
	alice.who("")
	waitFor(t, "release of bob's key", func() bool { return contains(e.in.calls(), "key c true", "key c false") })
	if err := e.m.InUse(); err != nil || len(e.m.Sessions()) != 2 {
		t.Fatalf("after the yield InUse = %v, %d sessions", err, len(e.m.Sessions()))
	}

	// Someone who leaves with control gives it up.
	alice.send(alice.control, `{"t":"take"}`)
	bob.who("alice")
	alice.send(alice.control, `{"t":"release"}`)
	bob.who("")
	if s := e.m.Sessions(); len(s) != 1 || s[0].Holder != "bob" || s[0].Mode != ModeView {
		t.Fatalf("sessions = %+v", s)
	}
	for len(bob.packets) > 0 {
		<-bob.packets
	}
	<-bob.packets // and the picture goes on
}

func TestReconnectingPageKeepsControl(t *testing.T) {
	e := newEnv(t, 0)
	alice := e.watch(t, "alice")
	bob := e.watch(t, "bob")
	alice.send(alice.control, `{"t":"take"}`)
	bob.who("alice")
	<-e.runs

	// The page comes back asking only to watch, as it always does.
	v := newViewer(t)
	res, err := e.m.Open(context.Background(), OpenRequest{SDP: v.offer, Holder: "alice", ClientID: "alice", View: true})
	if err != nil || res.Mode != ModeControl {
		t.Fatalf("reconnect = %+v, %v", res, err)
	}
	v.answer(res.SDP)
	<-v.packets
	if err := e.m.InUse(); err == nil || len(e.m.Sessions()) != 2 {
		t.Fatal("control was lost")
	}
	select {
	case p := <-e.runs:
		t.Errorf("the pipeline restarted with %+v although nothing changed", p)
	default:
	}

	// Another frame rate restarts it, for whoever has control only.
	v = newViewer(t)
	if _, err = e.m.Open(context.Background(), OpenRequest{SDP: newViewer(t).offer, Holder: "bob", ClientID: "bob", View: true, FPS: 15}); err != nil {
		t.Fatal(err)
	}
	if res, err = e.m.Open(context.Background(), OpenRequest{SDP: v.offer, Holder: "alice", ClientID: "alice", View: true, FPS: 60}); err != nil {
		t.Fatal(err)
	}
	v.answer(res.SDP)
	<-v.packets
	select {
	case p := <-e.runs:
		if p.FPS != 60 {
			t.Errorf("restarted with %d frames", p.FPS)
		}
	case <-time.After(10 * time.Second):
		t.Error("the new frame rate is not used")
	}
}

func TestViewersAreLimited(t *testing.T) {
	e := newEnv(t, 0)
	for range maxViewers {
		bareSession(e.m, "someone")
	}
	_, err := e.m.Open(context.Background(), OpenRequest{SDP: newViewer(t).offer, Holder: "one more", View: true})
	var perr *protocol.Error
	if !errors.As(err, &perr) || perr.Code != protocol.CodeConflict || perr.Details["reason"] == protocol.ReasonRemoteInUse {
		t.Fatalf("open = %v", err)
	}
}

func video(ts uint32, key, last bool) *rtp.Packet {
	p := &rtp.Packet{Header: rtp.Header{Version: 2, Timestamp: ts, SSRC: 9, Marker: last}, Payload: []byte{0x41, 1}}
	if key {
		p.Payload = spsPayload
	}
	return p
}

// TestSlowViewerDoesNotHoldUpOthers has one viewer whose connection takes
// nothing.
func TestSlowViewerDoesNotHoldUpOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := New(Options{Input: nil, Source: fakeSource{runs: make(chan Params, 1)}})
		st := newStream(m, Params{FPS: 30, BitrateKbps: 4000}, protocol.Rect{}, 1)
		defer st.cancel()
		track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "test")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		viewer := func() *session {
			return &session{m: m, st: st, ctx: ctx, track: track, queue: make(chan outgoing, queuePackets), fps: 30, kbps: 4000}
		}
		fast, slow := viewer(), viewer()
		go fast.sender()
		st.viewers = []*session{fast, slow}
		m.controller.Store(fast)
		seq, ts := uint16(0), uint32(0)
		emit := func(key, last bool) {
			p := video(ts, key, last)
			p.SequenceNumber = seq
			seq++
			if last {
				ts += 3000
			}
			st.emit(p)
		}
		emit(true, true)
		start := time.Now()
		for range 2 * queuePackets {
			emit(false, true)
		}
		synctest.Wait()
		if d := time.Since(start); d != 0 || fast.frames.Load() != 2*queuePackets+1 {
			t.Fatalf("the fast viewer got %d frames after %v", fast.frames.Load(), d)
		}
		if slow.live.Load() || len(slow.queue) != queuePackets {
			t.Fatalf("the slow viewer is live %v with %d packets waiting", slow.live.Load(), len(slow.queue))
		}

		// Once it has caught up it asks for a keyframe and goes on with it,
		// without a gap in its numbers.
		var got []*rtp.Packet
		for len(slow.queue) > 0 {
			got = append(got, (<-slow.queue).pkt)
		}
		go slow.sender()
		time.Sleep(2 * time.Second)
		select {
		case <-st.keyframe:
		default:
			t.Fatal("no keyframe was asked for")
		}
		emit(false, true)
		synctest.Wait()
		if n := slow.frames.Load(); n != 0 {
			t.Errorf("%d frames that cannot be decoded were sent", n)
		}
		emit(true, true)
		synctest.Wait()
		if !slow.live.Load() || slow.frames.Load() != 1 || slow.videoSeq != got[len(got)-1].SequenceNumber+2 {
			t.Errorf("live %v, %d frames, next number %d after %d", slow.live.Load(), slow.frames.Load(), slow.videoSeq, got[len(got)-1].SequenceNumber)
		}

		// The one who sets the pace may hold the others up only so long.
		stuck := viewer()
		st.viewers = []*session{stuck, fast}
		m.controller.Store(stuck)
		start = time.Now()
		emit(true, true)
		if d := time.Since(start); d != stallOthers {
			t.Errorf("held up for %v", d)
		}
		if stuck.live.Load() {
			t.Error("a stuck viewer still gets everything")
		}
		start = time.Now()
		for range 10 {
			emit(false, true)
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("held up again, for %v", d)
		}

		// With nobody in control, half of the viewers have to have a frame
		// before the next. When everyone is as slow, as on one shared link,
		// nobody misses frames.
		m.controller.Store(nil)
		one, two := viewer(), viewer()
		drain := func(v *session, every time.Duration) {
			for {
				select {
				case <-ctx.Done():
					return
				case o := <-v.queue:
					v.write(o)
					if o.pkt != nil {
						time.Sleep(every)
					}
				}
			}
		}
		go drain(one, 100*time.Millisecond)
		go drain(two, 110*time.Millisecond)
		st.viewers = []*session{one, two}
		start = time.Now()
		emit(true, true)
		for range 200 {
			emit(false, true)
		}
		if d := time.Since(start); d < 19*time.Second || d > 21*time.Second {
			t.Errorf("200 frames took %v, not as long as the fastest needs", d)
		}
		if !one.live.Load() || !two.live.Load() {
			t.Error("a viewer nearly as fast as the other missed frames")
		}
		cancel()
		time.Sleep(time.Second)
	})
}

func TestTilesReachEveryoneOrNobody(t *testing.T) {
	m := New(Options{Input: nil, Source: fakeSource{runs: make(chan Params, 1)}})
	st := newStream(m, Params{FPS: 30}, protocol.Rect{}, 1)
	defer st.cancel()
	viewer := func(c tileChannel) *session {
		s := &session{m: m, st: st, tileDC: c}
		s.live.Store(true)
		return s
	}
	a, b := &fakeChannel{}, &fakeChannel{}
	va, vb, old := viewer(a), viewer(b), viewer(nil)
	at := []tile{someTile(image.Rect(20, 30, 36, 46))}
	st.viewers = []*session{va, old}
	if st.tiles.send(at) {
		t.Fatal("a viewer that cannot show tiles misses the change")
	}
	st.viewers = []*session{va, vb}
	if !st.tiles.send(at) || len(a.msgs) != 1 || len(b.msgs) != 1 {
		t.Fatalf("%d and %d messages", len(a.msgs), len(b.msgs))
	}

	// One whose channel is full goes without until the next keyframe, which
	// also removes what it still shows.
	b.backlog = maxTileBacklog + 1
	if !st.tiles.send(at) || len(a.msgs) != 2 || len(b.msgs) != 1 || vb.live.Load() || !vb.skipped.Load() {
		t.Fatalf("%d and %d messages, live %v", len(a.msgs), len(b.msgs), vb.live.Load())
	}
	b.backlog = 0
	vb.joined.Store(true)
	vb.live.Store(true)
	if st.departed(2, 500) {
		t.Error("another frame although this one had everything")
	}
	if len(a.msgs) != 2 || len(b.msgs) != 2 || b.msgs[1][0] != tileErase {
		t.Fatalf("%d and %d messages", len(a.msgs), len(b.msgs))
	}
	// A tile sent after the keyframe was made is not in it.
	vb.joined.Store(true)
	if !st.departed(1, 600) {
		t.Error("a tile sent before the viewer joined is lost to it")
	}
	if st.departed(1, 700) {
		t.Error("frames are repeated although nobody joined")
	}
}

// When the resolution changes everyone goes on with the new one: the picture,
// the positions of the input and those who join later.
func TestFollowsTheResolution(t *testing.T) {
	e := newEnv(t, 0)
	alice := e.watch(t, "alice")
	if m := alice.message("display"); m["w"] != float64(1920) {
		t.Fatalf("told %v", m)
	}
	alice.send(alice.control, `{"t":"take"}`)
	alice.who("alice")
	if p := <-e.runs; p.Display.W != 1920 {
		t.Fatalf("captures %+v", p.Display)
	}
	e.size.Store(&protocol.Rect{X: 10, W: 1280, H: 720})
	if m := alice.message("display"); m["w"] != float64(1280) || m["h"] != float64(720) || m["x"] != float64(10) {
		t.Fatalf("told %v", m)
	}
	// The bitrate goes by the size, as nobody asked for another.
	for p := range e.runs {
		if p.Display.W == 1280 && p.BitrateKbps == defaultBitrate(p.Display) {
			break
		}
	}
	alice.send(alice.input, `{"t":"md","b":0,"x":1900,"y":1000}`)
	waitFor(t, "a click within the new display", func() bool { return contains(e.in.calls(), "move 1289,719", "button left true") })

	v := newViewer(t)
	res, err := e.m.Open(context.Background(), OpenRequest{SDP: v.offer, Holder: "bob", View: true})
	if err != nil || res.Display.W != 1280 {
		t.Fatalf("bob gets %+v, %v", res, err)
	}
}
