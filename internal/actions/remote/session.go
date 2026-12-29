package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash/fnv"
	"image/png"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/CIPFZ/go-agent-platform/internal/actions/input"
	"github.com/CIPFZ/go-agent-platform/internal/protocol"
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

type session struct {
	m        *Manager
	id       string
	holder   string
	clientID string
	remote   string
	started  time.Time
	params   Params
	keyframe chan struct{}
	// playoutDelayID is the negotiated id of the extension, 0 for none.
	playoutDelayID uint8
	// vsize and scale are what a virtual monitor is given.
	vsize protocol.Rect
	scale float64

	pc    *webrtc.PeerConnection
	track *webrtc.TrackLocalStaticRTP

	ctx    context.Context
	cancel context.CancelFunc
	events chan message
	done   chan struct{}

	mu         sync.Mutex
	state      string
	lastInput  time.Time
	lastViewed time.Time
	status     Status
	client     map[string]any
	control    *webrtc.DataChannel
	videoOn    bool
	closeOnce  sync.Once

	// Owned by the input worker.
	keys    map[string]input.Key
	buttons map[input.Button]bool
	wheelX  float64
	wheelY  float64

	// One continuous RTP stream per track across pipeline restarts; each is
	// owned by its source goroutine.
	videoSplice, audioSplice splicer
	audioTrack               *webrtc.TrackLocalStaticRTP
	audioOn                  atomic.Bool

	packets, frames, keyEvents, mouseEvents atomic.Uint64
	// operated is when the last input arrived, in Unix nanoseconds.
	operated atomic.Int64
}

func newSession(m *Manager, r OpenRequest, p Params) *session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{m: m, id: newID(), holder: r.Holder, clientID: r.ClientID, remote: r.RemoteAddr, started: m.o.Now(),
		params: p, ctx: ctx, cancel: cancel, events: make(chan message, eventBacklog), done: make(chan struct{}),
		state: "connecting", keys: map[string]input.Key{}, buttons: map[input.Button]bool{}}
	s.lastInput = s.started
	s.keyframe = make(chan struct{}, 1)
	s.params.Keyframe = s.keyframe
	s.params.Interactive = s.interactive
	s.params.BeforeInput = &InputHook{}
	s.params.tiles = &tileSender{}
	go s.inputWorker()
	return s
}

func (s *session) info() Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := Info{SessionID: s.id, Holder: s.holder, Remote: s.remote, State: s.state, StartedAt: s.started.UTC(),
		FPS: s.params.FPS, BitrateKbps: s.params.BitrateKbps, Capture: s.status.Capture, Encoder: s.status.Encoder,
		PacketsSent: s.packets.Load(), FramesSent: s.frames.Load(), KeyEvents: s.keyEvents.Load(), MouseEvents: s.mouseEvents.Load(),
		Client: s.client, Audio: s.audioOn.Load()}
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
		s.state = "connected"
		start := !s.videoOn
		s.videoOn = true
		s.mu.Unlock()
		if start {
			// The encoder starts once the path is up, so its first keyframe
			// is not sent into a connection that is still being made.
			go s.video()
			if s.audioTrack != nil {
				go s.audio()
			}
		}
	case webrtc.PeerConnectionStateFailed:
		s.close("connection_lost")
	case webrtc.PeerConnectionStateClosed:
		s.close("closed")
	}
}

func (s *session) locked() bool { return s.m.o.Desktop != nil && s.m.o.Desktop().Locked }

// secure reports whether the desktop is locked and the helper can show and
// operate it.
func (s *session) secure() bool {
	return s.locked() && s.m.o.Secure != nil && s.m.o.Secure.Available()
}

// Video sources of a session.
const (
	modeDesktop = iota // the user's desktop, captured by this process
	modeSecure         // the lock screen, captured by the helper
	modeWait           // locked and no helper: nothing to show
)

func (s *session) mode() int {
	switch {
	case !s.locked():
		return modeDesktop
	case s.secure():
		return modeSecure
	}
	return modeWait
}

// video runs the source that fits the desktop's state and changes over when
// the desktop is locked or unlocked.
func (s *session) video() {
	secureFailures := 0
	for s.ctx.Err() == nil {
		mode := s.mode()
		ctx, cancel := context.WithCancel(s.ctx)
		go func() {
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if s.mode() != mode {
						cancel()
						return
					}
				}
			}
		}()
		var err error
		switch mode {
		case modeDesktop:
			err = s.m.src.Run(ctx, s.params, s.emit, s.setStatus)
		case modeSecure:
			err = s.secureVideo(ctx)
		case modeWait:
			<-ctx.Done()
		}
		changed := ctx.Err() != nil
		cancel()
		switch {
		case s.ctx.Err() != nil:
			return
		case changed || err == nil:
			secureFailures = 0
		case mode == modeSecure:
			// The lock screen may not be capturable for a moment while the
			// desktop switches; keep trying, slowly.
			if secureFailures++; secureFailures <= 3 {
				logf("session %s: lock screen video: %v", s.id, err)
			}
			select {
			case <-s.ctx.Done():
			case <-time.After(2 * time.Second):
			}
		case s.mode() == modeDesktop:
			logf("session %s: %v", s.id, err)
			s.send(map[string]any{"t": "error", "message": err.Error()})
			s.close("video_failed")
			return
		}
	}
}

func (s *session) setStatus(st Status) {
	s.mu.Lock()
	s.status = st
	s.mu.Unlock()
	if st.Capture != "native" {
		s.params.tiles.reset() // nothing else clears them
	}
	s.send(map[string]any{"t": "status", "capture": st.Capture, "encoder": st.Encoder})
}

// requestKeyframe passes on that the viewer lost the picture.
func (s *session) requestKeyframe() {
	select {
	case s.keyframe <- struct{}{}:
	default:
	}
}

// secureVideo has the helper capture the lock screen and forwards the RTP
// it sends to a loopback port.
func (s *session) secureVideo(ctx context.Context) error {
	conn, rtcpConn, err := listenRTP()
	if err != nil {
		return err
	}
	defer conn.Close()
	defer rtcpConn.Close()
	_ = conn.SetReadBuffer(4 << 20)
	ended := make(chan error, 1)
	go func() {
		ended <- s.m.o.Secure.Video(ctx, SecureVideo{FPS: s.params.FPS, BitrateKbps: s.params.BitrateKbps,
			Port: conn.LocalAddr().(*net.UDPAddr).Port, W: s.params.Display.W, H: s.params.Display.H})
	}()
	started, first := time.Now(), false
	buf := make([]byte, 2048)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-ended:
			if err == nil {
				err = errors.New("the helper stopped the capture")
			}
			return err
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, rerr := conn.Read(buf)
		if rerr == nil && n > 12 {
			pkt := &rtp.Packet{}
			if pkt.Unmarshal(append([]byte(nil), buf[:n]...)) == nil {
				if !first {
					first = true
					s.setStatus(Status{Capture: "lock", Encoder: "libx264"})
				}
				s.emit(pkt)
			}
		} else if !first && time.Since(started) > firstPacketTimeout {
			return errors.New("the helper sent no video")
		}
	}
}

// splicer joins the RTP streams of successive pipeline runs into one: a
// restarted pipeline begins a new stream with its own numbering.
type splicer struct {
	have    bool
	ssrc    uint32
	seqOff  uint16
	tsOff   uint32
	lastSeq uint16
	lastTS  uint32
}

// apply renumbers pkt; step is the timestamp gap left between two streams.
func (sp *splicer) apply(pkt *rtp.Packet, step uint32) {
	if !sp.have || pkt.SSRC != sp.ssrc {
		if sp.have {
			sp.seqOff = sp.lastSeq + 1 - pkt.SequenceNumber
			sp.tsOff = sp.lastTS + step - pkt.Timestamp
		}
		sp.have, sp.ssrc = true, pkt.SSRC
	}
	pkt.SequenceNumber += sp.seqOff
	pkt.Timestamp += sp.tsOff
	sp.lastSeq, sp.lastTS = pkt.SequenceNumber, pkt.Timestamp
}

// audio forwards sound on the negotiated track. A capture that failed on
// the lock screen gets another chance on the user's desktop.
func (s *session) audio() {
	for s.ctx.Err() == nil {
		startedLocked := s.locked()
		err := s.m.aud.Run(s.ctx, func(pkt *rtp.Packet) {
			s.audioSplice.apply(pkt, 480)
			s.audioOn.Store(true)
			_ = s.audioTrack.WriteRTP(pkt)
		})
		s.audioOn.Store(false)
		if err == nil || s.ctx.Err() != nil {
			return
		}
		logf("session %s: audio: %v", s.id, err)
		// The source has already tried to recover. Unlock can happen
		// during those attempts or after the source gives up.
		if !startedLocked && !s.locked() {
			return
		}
		for s.locked() {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
}

// emit forwards one video packet; the viewer sees a single stream that
// resumes at the next keyframe after a pipeline restart.
func (s *session) emit(pkt *rtp.Packet) {
	s.videoSplice.apply(pkt, uint32(90000/s.params.FPS))
	s.packets.Add(1)
	if pkt.Marker {
		s.frames.Add(1)
	}
	if s.playoutDelayID != 0 {
		_ = pkt.SetExtension(s.playoutDelayID, []byte{0, 0, 0}) // no less and no more than 0
	}
	_ = s.track.WriteRTP(pkt)
}

// interactive reports whether the person is operating the desktop right now.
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
				s.params.tiles.attach(dc)
			}
		})
	case "control":
		dc.OnOpen(func() {
			s.mu.Lock()
			s.control = dc
			s.mu.Unlock()
			s.send(map[string]any{"t": "hello", "session_id": s.id, "holder": s.holder})
			go s.cursor()
			go s.clipboard()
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
	case "release":
		go s.close("released")
	}
}

func (s *session) enqueue(data []byte) {
	if len(data) > maxMessage {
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
	d := s.params.Display
	return input.Point{X: min(max(x, d.X), d.X+d.W-1), Y: min(max(y, d.Y), d.Y+d.H-1)}
}

func (s *session) apply(msg message) {
	if s.secure() {
		s.applySecure(msg)
		return
	}
	switch msg.T {
	case "kd", "tx", "md", "mu", "mw":
		s.params.BeforeInput.run()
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

// cursor sends the pointer shape whenever it changes; the page shows it as
// its own cursor, so moving the mouse is not delayed by the video.
func (s *session) cursor() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	var last uint64
	hidden := false
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Second)
		state, err := s.m.o.Screen.Cursor(ctx)
		var img *cursorShape
		if err == nil && state.Visible {
			img, err = s.shape(ctx)
		}
		cancel()
		if err != nil {
			continue
		}
		if !state.Visible {
			if !hidden {
				hidden, last = true, 0
				s.send(map[string]any{"t": "cursor", "hidden": true})
			}
			continue
		}
		if img.sum != last || hidden {
			hidden, last = false, img.sum
			s.send(map[string]any{"t": "cursor", "w": img.w, "h": img.h, "hx": img.hx, "hy": img.hy, "png": img.png()})
		}
	}
}

type cursorShape struct {
	w, h, hx, hy int
	sum          uint64
	encode       func() []byte
}

func (c *cursorShape) png() string { return base64.StdEncoding.EncodeToString(c.encode()) }

func (s *session) shape(ctx context.Context) (*cursorShape, error) {
	ci, err := s.m.o.Screen.CursorImage(ctx)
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

// clipboard tells the page when the desktop's clipboard changes, so text
// copied there can be pasted on the viewer's machine. Only changes made
// after the session began are sent.
func (s *session) clipboard() {
	cb := s.m.o.Clipboard
	if cb == nil {
		return
	}
	last, ok := cb.Sequence()
	if !ok {
		return
	}
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		seq, _ := cb.Sequence()
		if seq == last {
			continue
		}
		last = seq
		ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
		content, err := cb.Read(ctx)
		cancel()
		if err != nil || content.Text == nil || *content.Text == "" {
			continue
		}
		if len(*content.Text) > MaxClipboardText {
			s.send(map[string]any{"t": "clip", "large": true})
			continue
		}
		s.send(map[string]any{"t": "clip", "text": *content.Text})
	}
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
		if locked, operable := s.locked(), s.secure(); locked != wasLocked || operable != wasOperable {
			wasLocked, wasOperable = locked, operable
			s.send(map[string]any{"t": "desk", "locked": locked, "operable": operable})
		}
		s.m.tendDisplay(s.vsize, s.scale)
		// Told once the page listens, and again whenever it changes (the
		// lid is opened or closed).
		// The lock screen's video also carries the pointer.
		if e := s.m.cursorEmbedded() || s.secure(); s.listening() && (!embeddedSent || e != embedded) {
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

// close ends the session once: the page is told why, held keys and buttons
// are released, the encoder stops and the desktop becomes free.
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
		// The encoder has stopped by now; a replaced session leaves the
		// monitor for its successor.
		if reason != "replaced" {
			s.m.releaseDisplay()
		}
		s.m.release(s)
		s.m.event("remote_close", map[string]string{"session_id": s.id, "holder": s.holder, "remote": s.remote, "reason": reason,
			"duration_ms": strconv.FormatInt(s.m.o.Now().Sub(s.started).Milliseconds(), 10),
			"key_events":  strconv.FormatUint(s.keyEvents.Load(), 10), "mouse_events": strconv.FormatUint(s.mouseEvents.Load(), 10)})
		close(s.done)
	})
}
