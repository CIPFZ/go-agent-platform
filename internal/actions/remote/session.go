package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"hash/fnv"
	"image/png"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/CIPFZ/go-agent-platform/internal/actions/input"
)

// Wire limits of the data channels.
const (
	maxMessage   = 16 << 10
	maxText      = 4096
	eventBacklog = 512
	// wheelPerPixel converts a browser wheel delta in CSS pixels (100 per
	// mouse notch) to wheel delta units (120 per notch).
	wheelPerPixel = 1.2
	// interactiveFor is how long after an input the desktop counts as being
	// operated.
	interactiveFor = time.Second
)

// message is one data channel message from the page. T is the type:
// kd/ku key down/up (C is KeyboardEvent.code), mm move, md/mu button
// down/up (B is MouseEvent.button), mw wheel, tx text, rel release all.
type message struct {
	T  string  `json:"t"`
	C  string  `json:"c,omitempty"`
	X  *int    `json:"x,omitempty"`
	Y  *int    `json:"y,omitempty"`
	B  int     `json:"b,omitempty"`
	DX float64 `json:"dx,omitempty"`
	DY float64 `json:"dy,omitempty"`
	S  string  `json:"s,omitempty"`
}

// session is one person's connection: what they are sent, and what they do
// while they have control.
type session struct {
	m        *Manager
	st       *stream
	id       string
	holder   string
	clientID string
	remote   string
	started  time.Time
	taken    atomic.Int64 // when it took control, Unix nanoseconds
	fps      int
	kbps     int
	autoKbps bool // kbps goes by the size of the display

	// playoutDelayID is the negotiated id of the extension, 0 for none.
	playoutDelayID uint8
	pc             *webrtc.PeerConnection
	track          *webrtc.TrackLocalStaticRTP
	audioTrack     *webrtc.TrackLocalStaticRTP

	ctx    context.Context
	cancel context.CancelFunc
	events chan message
	done   chan struct{}
	queue  chan outgoing

	mu         sync.Mutex
	state      string
	lastInput  time.Time
	lastViewed time.Time
	client     map[string]any
	control    *webrtc.DataChannel
	tileDC     tileChannel
	closeOnce  sync.Once

	// Owned by the input worker.
	keys    map[string]input.Key
	buttons map[input.Button]bool
	wheelX  float64
	wheelY  float64

	// live is set while the viewer gets every video packet; it becomes so
	// with a keyframe. joined is set by that keyframe until it has left.
	live, joined atomic.Bool
	// skipped is set when the viewer fell behind, until it asked for a
	// keyframe.
	skipped atomic.Bool
	// The viewer's own numbering, without gaps for what it was not sent;
	// owned by the source goroutines.
	videoSeq, audioSeq uint16

	packets, frames, keyEvents, mouseEvents atomic.Uint64
	// operated is when the last input arrived, in Unix nanoseconds.
	operated atomic.Int64
}

// mark is reached when as many connections as it needs have got to it.
type mark struct {
	left    atomic.Int32
	reached chan struct{}
}

func newMark(needs int) *mark {
	m := &mark{reached: make(chan struct{})}
	m.left.Store(int32(needs))
	return m
}

func (m *mark) hit() {
	if m.left.Add(-1) == 0 {
		close(m.reached)
	}
}

// outgoing is a packet on its way to a viewer, or a mark that is hit when
// everything before it has been sent.
type outgoing struct {
	track *webrtc.TrackLocalStaticRTP
	pkt   *rtp.Packet
	mark  *mark
}

const (
	// queuePackets is how far a viewer may fall behind: about 600 KB, more
	// than a keyframe takes.
	queuePackets = 512
	// skipKeyframes is how often viewers who missed frames cause a
	// keyframe, together: each costs everyone bandwidth.
	skipKeyframes = 5 * time.Second
)

func newSession(m *Manager, st *stream, r OpenRequest, p Params) *session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{m: m, st: st, id: newID(), holder: r.Holder, clientID: r.ClientID, remote: r.RemoteAddr, started: m.o.Now(),
		fps: p.FPS, kbps: p.BitrateKbps, autoKbps: r.BitrateKbps == 0, ctx: ctx, cancel: cancel, events: make(chan message, eventBacklog), done: make(chan struct{}),
		queue: make(chan outgoing, queuePackets), state: "connecting", keys: map[string]input.Key{}, buttons: map[input.Button]bool{}}
	s.lastInput = s.started
	go s.inputWorker()
	go s.sender()
	return s
}

// controls reports whether the person has control of the desktop.
func (s *session) controls() bool { return s.m.controller.Load() == s }

// Modes of a session.
const (
	ModeControl = "control"
	ModeView    = "view"
)

func (s *session) info() Info {
	st := s.st
	st.mu.Lock()
	fps, kbps, status := st.fps, st.kbps, st.status
	st.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	i := Info{SessionID: s.id, Holder: s.holder, Mode: ModeView, Remote: s.remote, State: s.state, StartedAt: s.started.UTC(),
		FPS: fps, BitrateKbps: kbps, Capture: status.Capture, Encoder: status.Encoder,
		PacketsSent: s.packets.Load(), FramesSent: s.frames.Load(), KeyEvents: s.keyEvents.Load(), MouseEvents: s.mouseEvents.Load(),
		Client: s.client, Audio: s.audioTrack != nil && st.audioOn.Load()}
	if s.controls() {
		i.Mode = ModeControl
	}
	if s.keyEvents.Load()+s.mouseEvents.Load() > 0 {
		t := s.lastInput.UTC()
		i.LastInputAt = &t
	}
	return i
}

func (s *session) onConnectionState(state webrtc.PeerConnectionState) {
	switch state {
	case webrtc.PeerConnectionStateConnected:
		s.mu.Lock()
		first := s.state == "connecting"
		s.state = "connected"
		s.mu.Unlock()
		if first {
			// The picture starts once the path is up, so its first keyframe
			// is not sent into a connection that is still being made.
			s.st.join(s)
		}
	case webrtc.PeerConnectionStateFailed:
		s.close("connection_lost")
	case webrtc.PeerConnectionStateClosed:
		s.close("closed")
	}
}

// queueVideo queues a copy of a video packet with the viewer's own numbering.
// begins is set for the first packet of a keyframe. A viewer that does not
// wait and cannot keep up misses everything until the next keyframe.
func (s *session) queueVideo(pkt *rtp.Packet, begins, wait bool) {
	if !s.live.Load() {
		// One that is still catching up would only fall behind again.
		if !begins || len(s.queue) > queuePackets/4 {
			return
		}
		s.skipped.Store(false)
		s.joined.Store(true)
		s.live.Store(true)
	}
	p := &rtp.Packet{Header: pkt.Header.Clone(), Payload: pkt.Payload}
	p.SequenceNumber = s.videoSeq
	if s.playoutDelayID != 0 {
		_ = p.SetExtension(s.playoutDelayID, []byte{0, 0, 0}) // no less and no more than 0
	}
	if !s.enqueuePacket(outgoing{track: s.track, pkt: p}, wait) {
		s.skip()
		return
	}
	s.videoSeq++
}

func (s *session) queueAudio(pkt *rtp.Packet) {
	if s.audioTrack == nil {
		return
	}
	p := &rtp.Packet{Header: pkt.Header.Clone(), Payload: pkt.Payload}
	p.SequenceNumber = s.audioSeq
	if s.enqueuePacket(outgoing{track: s.audioTrack, pkt: p}, false) {
		s.audioSeq++
	}
}

func (s *session) enqueuePacket(o outgoing, wait bool) bool {
	select {
	case s.queue <- o:
		return true
	default:
	}
	if !wait {
		return false
	}
	select {
	case s.queue <- o:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// skip leaves out video and tiles until the next keyframe.
func (s *session) skip() {
	s.live.Store(false)
	s.skipped.Store(true)
}

// flush waits until everything queued has been sent.
func (s *session) flush(ctx context.Context, limit <-chan time.Time) {
	mark := newMark(1)
	if !s.enqueuePacket(outgoing{mark: mark}, true) {
		return
	}
	select {
	case <-mark.reached:
	case <-s.ctx.Done():
	case <-ctx.Done():
	case <-limit:
		s.skip()
	}
}

// sender writes the queue to the connection.
func (s *session) sender() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case o := <-s.queue:
			s.write(o)
		case <-t.C:
		}
		// Having caught up, a viewer that was skipped needs a keyframe.
		if s.skipped.Load() && len(s.queue) == 0 {
			s.st.rejoin()
		}
	}
}

func (s *session) write(o outgoing) {
	if o.mark != nil {
		o.mark.hit()
		return
	}
	if o.track == s.track {
		s.packets.Add(1)
		if o.pkt.Marker {
			s.frames.Add(1)
		}
	}
	_ = o.track.WriteRTP(o.pkt)
}

func (s *session) tileChannel() tileChannel {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tileDC
}

// interactive reports whether the person did something a moment ago.
func (s *session) interactive() bool {
	t := s.operated.Load()
	return t != 0 && time.Since(time.Unix(0, t)) < interactiveFor
}

func (s *session) onDataChannel(dc *webrtc.DataChannel) {
	switch dc.Label() {
	case "input", "pointer":
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { s.enqueue(msg.Data) })
	case "tiles":
		// The page says when it can show tiles in step with the video.
		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			if string(msg.Data) == "on" {
				s.mu.Lock()
				s.tileDC = dc
				s.mu.Unlock()
			}
		})
	case "control":
		dc.OnOpen(func() {
			s.mu.Lock()
			s.control = dc
			s.mu.Unlock()
			s.send(map[string]any{"t": "hello", "session_id": s.id, "holder": s.holder})
			s.st.greet(s)
			s.m.announce()
		})
		dc.OnMessage(func(msg webrtc.DataChannelMessage) { s.onControl(msg.Data) })
	}
}

// listening reports whether the page's control channel is open.
func (s *session) listening() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.control != nil
}

func (s *session) send(v any) {
	s.mu.Lock()
	dc := s.control
	s.mu.Unlock()
	if dc == nil {
		return
	}
	if data, err := json.Marshal(v); err == nil {
		_ = dc.SendText(string(data))
	}
}

func (s *session) onControl(data []byte) {
	if len(data) > maxMessage {
		return
	}
	var msg struct {
		T     string         `json:"t"`
		Stats map[string]any `json:"stats"`
		Force bool           `json:"force"`
	}
	if json.Unmarshal(data, &msg) != nil {
		return
	}
	switch msg.T {
	case "viewing":
		// Watching is activity, but must not count as injected input.
		s.mu.Lock()
		s.lastViewed = s.m.o.Now()
		s.mu.Unlock()
	case "stats":
		s.mu.Lock()
		s.client = msg.Stats
		s.mu.Unlock()
	case "take":
		s.m.take(s, msg.Force)
	case "yield":
		s.m.yield(s)
	case "release":
		go s.close("released")
	}
}

func (s *session) enqueue(data []byte) {
	if len(data) > maxMessage || !s.controls() {
		return
	}
	var msg message
	if json.Unmarshal(data, &msg) != nil {
		return
	}
	s.operated.Store(time.Now().UnixNano())
	select {
	case s.events <- msg:
	default:
		// A full backlog means input is not being applied; stale moves are
		// the only events that can be dropped without losing meaning.
		if msg.T != "mm" {
			select {
			case s.events <- msg:
			case <-s.ctx.Done():
			}
		}
	}
}

// inputWorker applies events in order. Consecutive moves collapse into the
// latest one, so a slow desktop never falls behind the pointer.
func (s *session) inputWorker() {
	var pending *message
	for {
		var msg message
		if pending != nil {
			msg, pending = *pending, nil
		} else {
			select {
			case <-s.ctx.Done():
				return
			case msg = <-s.events:
			}
		}
		for msg.T == "mm" {
			select {
			case next := <-s.events:
				if next.T == "mm" {
					msg = next
					continue
				}
				pending = &next
			default:
			}
			break
		}
		s.apply(msg)
	}
}

func button(b int) (input.Button, bool) {
	switch b {
	case 0:
		return input.ButtonLeft, true
	case 1:
		return input.ButtonMiddle, true
	case 2:
		return input.ButtonRight, true
	}
	return "", false
}

// point clamps a position to the viewed display.
func (s *session) point(x, y int) input.Point {
	d := s.st.area()
	return input.Point{X: min(max(x, d.X), d.X+d.W-1), Y: min(max(y, d.Y), d.Y+d.H-1)}
}

func (s *session) apply(msg message) {
	// Control may have passed on while the event waited; what is held is
	// still let go of.
	if msg.T != "rel" && !s.controls() {
		return
	}
	if s.m.secure() {
		s.applySecure(msg)
		return
	}
	switch msg.T {
	case "kd", "tx", "md", "mu", "mw":
		s.st.hook.run()
	}
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	keyboard := false
	err := s.m.o.Input.Run(ctx, func(ctx context.Context, x *input.Exec) error {
		switch msg.T {
		case "mm":
			if msg.X == nil || msg.Y == nil {
				return nil
			}
			return x.MoveTo(ctx, s.point(*msg.X, *msg.Y), 0)
		case "md", "mu":
			btn, ok := button(msg.B)
			if !ok {
				return nil
			}
			// The position travels with the button so a click lands where
			// it was made even if a move on the unreliable channel was lost.
			if msg.X != nil && msg.Y != nil {
				if err := x.MoveTo(ctx, s.point(*msg.X, *msg.Y), 0); err != nil {
					return err
				}
			}
			down := msg.T == "md"
			if down {
				s.buttons[btn] = true
			} else {
				delete(s.buttons, btn)
			}
			return x.ButtonState(btn, down)
		case "mw":
			return s.wheel(x, msg.DX, msg.DY)
		case "kd", "ku":
			keyboard = true
			k, ok := keyForCode(msg.C)
			if !ok {
				return nil
			}
			down := msg.T == "kd"
			if down {
				s.keys[msg.C] = k
			} else {
				delete(s.keys, msg.C)
			}
			return x.KeyState(k, down)
		case "tx":
			keyboard = true
			if len(msg.S) == 0 || len(msg.S) > maxText {
				return nil
			}
			return x.Type(ctx, msg.S, 0, false)
		case "rel":
			s.releaseHeld(x)
		}
		return nil
	})
	if err != nil {
		if s.ctx.Err() == nil {
			logf("session %s: input %s: %v", s.id, msg.T, err)
		}
		return
	}
	s.applied(keyboard)
}

func (s *session) applied(keyboard bool) {
	if keyboard {
		s.keyEvents.Add(1)
	} else {
		s.mouseEvents.Add(1)
	}
	s.mu.Lock()
	s.lastInput = s.m.o.Now()
	s.mu.Unlock()
	if s.m.o.OnInput != nil {
		s.m.o.OnInput()
	}
}

// applySecure sends one event to the helper, which applies it on the lock
// screen. Positions are clamped here; the helper trusts them.
func (s *session) applySecure(msg message) {
	if msg.X != nil && msg.Y != nil {
		p := s.point(*msg.X, *msg.Y)
		msg.X, msg.Y = &p.X, &p.Y
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	if err := s.m.o.Secure.Input(data); err != nil {
		logf("session %s: lock screen input: %v", s.id, err)
		return
	}
	s.applied(msg.T == "kd" || msg.T == "ku" || msg.T == "tx")
}

// wheel scrolls by the browser's pixel deltas (positive dy scrolls down,
// positive dx right), keeping the fraction that has not been sent yet.
func (s *session) wheel(x *input.Exec, dx, dy float64) error {
	s.wheelX += dx * wheelPerPixel
	s.wheelY -= dy * wheelPerPixel
	ix, iy := int(s.wheelX), int(s.wheelY)
	if ix == 0 && iy == 0 {
		return nil
	}
	handled, err := x.ScrollDelta(ix, iy)
	if handled {
		s.wheelX -= float64(ix)
		s.wheelY -= float64(iy)
		return err
	}
	// Backends that scroll by whole notches get them as they accumulate.
	nx, ny := ix/input.WheelDelta, iy/input.WheelDelta
	if nx == 0 && ny == 0 {
		return nil
	}
	s.wheelX -= float64(nx * input.WheelDelta)
	s.wheelY -= float64(ny * input.WheelDelta)
	return x.Scroll(nx, ny)
}

// releaseHeld lets go of every key and button the session holds, so a lost
// connection or a page that lost focus never leaves one stuck down.
func (s *session) releaseHeld(x *input.Exec) {
	for code, k := range s.keys {
		_ = x.KeyState(k, false)
		delete(s.keys, code)
	}
	for btn := range s.buttons {
		_ = x.ButtonState(btn, false)
		delete(s.buttons, btn)
	}
}

// letGo releases what the person holds, after control has passed on.
func (s *session) letGo() {
	select {
	case s.events <- message{T: "rel"}:
	case <-s.ctx.Done():
	}
}

type cursorShape struct {
	w, h, hx, hy int
	sum          uint64
	encode       func() []byte
}

func (c *cursorShape) png() string { return base64.StdEncoding.EncodeToString(c.encode()) }

func (st *stream) shape(ctx context.Context) (*cursorShape, error) {
	ci, err := st.m.o.Screen.CursorImage(ctx)
	if err != nil {
		return nil, err
	}
	h := fnv.New64a()
	_, _ = h.Write(ci.Image.Pix)
	_, _ = h.Write([]byte(strconv.Itoa(ci.Hotspot.X) + "," + strconv.Itoa(ci.Hotspot.Y)))
	b := ci.Image.Bounds()
	return &cursorShape{w: b.Dx(), h: b.Dy(), hx: ci.Hotspot.X, hy: ci.Hotspot.Y, sum: h.Sum64() | 1, encode: func() []byte {
		var buf bytes.Buffer
		_ = png.Encode(&buf, ci.Image)
		return buf.Bytes()
	}}, nil
}

// watch ends a session that never connects or that has been idle too long,
// and tells the page when the desktop is locked or unlocked.
func (s *session) watch() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	wasLocked, wasOperable := false, false
	embedded, embeddedSent := false, false
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		// operable: the helper shows the lock screen, so it can be unlocked
		// from the page.
		if locked, operable := s.m.locked(), s.m.secure(); locked != wasLocked || operable != wasOperable {
			wasLocked, wasOperable = locked, operable
			s.send(map[string]any{"t": "desk", "locked": locked, "operable": operable})
		}
		// Told once the page listens, and again whenever it changes (the
		// lid is opened or closed).
		// The lock screen's video also carries the pointer.
		if e := s.m.cursorEmbedded() || s.m.secure(); s.listening() && (!embeddedSent || e != embedded) {
			embedded, embeddedSent = e, true
			s.send(map[string]any{"t": "pointer", "embedded": e})
		}
		now := s.m.o.Now()
		s.mu.Lock()
		lastActivity := s.lastInput
		if s.lastViewed.After(lastActivity) {
			lastActivity = s.lastViewed
		}
		state, idle := s.state, now.Sub(lastActivity)
		s.mu.Unlock()
		switch {
		case state == "connecting" && now.Sub(s.started) > connectTimeout:
			s.close("connect_timeout")
			return
		case s.m.o.IdleRelease > 0 && idle > s.m.o.IdleRelease:
			s.close("idle")
			return
		}
	}
}

// close ends the session once: the page is told why and held keys and buttons
// are released. Control becomes free, and with the last viewer the capture
// stops.
func (s *session) close(reason string) {
	s.closeOnce.Do(func() {
		s.send(map[string]any{"t": "bye", "reason": reason})
		s.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), releaseKeysWithin)
		_ = s.m.o.Input.Run(ctx, func(_ context.Context, x *input.Exec) error {
			s.releaseHeld(x)
			return nil
		})
		cancel()
		if s.pc != nil {
			_ = s.pc.Close()
		}
		s.m.remove(s)
		s.m.event("remote_close", map[string]string{"session_id": s.id, "holder": s.holder, "remote": s.remote, "reason": reason,
			"duration_ms": durationMS(s.m.o.Now().Sub(s.started)),
			"key_events":  strconv.FormatUint(s.keyEvents.Load(), 10), "mouse_events": strconv.FormatUint(s.mouseEvents.Load(), 10)})
		close(s.done)
	})
}
