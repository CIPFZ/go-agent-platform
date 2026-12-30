package remote

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"

	"github.com/CIPFZ/go-agent-platform/internal/actions/screen"
	"github.com/CIPFZ/go-agent-platform/internal/protocol"
)

// stream is the desktop's picture and sound, captured and encoded once for
// everyone who watches. It runs while anyone does.
type stream struct {
	m        *Manager
	ctx      context.Context
	cancel   context.CancelFunc
	keyframe chan struct{}
	hook     *InputHook
	tiles    *tileSender

	mu sync.Mutex
	// display is what every viewer sees; vsize and scale are what a virtual
	// monitor is given.
	display   protocol.Rect
	vsize     protocol.Rect
	scale     float64
	fps       int
	kbps      int
	viewers   []*session // connected, in the order they came
	status    Status
	recovered time.Time          // when viewers who missed frames last caused a keyframe
	restart   context.CancelFunc // ends the pipeline run, to start with new parameters
	videoOn   bool
	audioRun  bool

	cursorMu  sync.Mutex
	lastShape map[string]any
	lastPos   map[string]any

	audioOn atomic.Bool

	// One continuous RTP stream across pipeline restarts; each is owned by
	// its source goroutine.
	videoSplice, audioSplice splicer
}

func newStream(m *Manager, p Params, vsize protocol.Rect, scale float64) *stream {
	ctx, cancel := context.WithCancel(context.Background())
	st := &stream{m: m, ctx: ctx, cancel: cancel, display: p.Display, vsize: vsize, scale: scale, fps: p.FPS, kbps: p.BitrateKbps,
		keyframe: make(chan struct{}, 1), hook: &InputHook{}}
	st.tiles = &tileSender{to: st.tileTargets, all: st.tileChannels}
	return st
}

// params describes the stream as it is wanted now.
func (st *stream) params() Params {
	st.mu.Lock()
	defer st.mu.Unlock()
	return Params{FPS: st.fps, BitrateKbps: st.kbps, Display: st.display, Keyframe: st.keyframe, BeforeInput: st.hook,
		Interactive: st.interactive, tiles: st.tiles, departed: st.departed}
}

// area is the display everyone sees, in API coordinates.
func (st *stream) area() protocol.Rect {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.display
}

// interactive reports whether a person is operating the desktop right now.
func (st *stream) interactive() bool {
	c := st.m.controller.Load()
	return c != nil && c.interactive()
}

// join adds a viewer whose connection is up. Its picture begins with the next
// keyframe.
func (st *stream) join(v *session) {
	st.mu.Lock()
	st.viewers = append(st.viewers, v)
	startVideo := !st.videoOn
	st.videoOn = true
	startAudio := v.audioTrack != nil && !st.audioRun
	st.audioRun = st.audioRun || startAudio
	st.mu.Unlock()
	if startVideo {
		go st.video()
		go st.cursor()
		go st.clipboard()
		go st.tend()
	} else {
		st.requestKeyframe()
	}
	if startAudio {
		go st.audio()
	}
	st.retune()
}

func (st *stream) leave(v *session) {
	st.mu.Lock()
	for i, x := range st.viewers {
		if x == v {
			st.viewers = append(st.viewers[:i:i], st.viewers[i+1:]...)
			break
		}
	}
	st.mu.Unlock()
	st.retune()
}

func (st *stream) watching() []*session {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.viewers
}

// retune applies the frame rate and bitrate asked for by whoever operates
// the desktop, or by the one who has watched longest. The pipeline restarts
// only if they differ.
func (st *stream) retune() {
	lead := st.m.controller.Load()
	st.mu.Lock()
	defer st.mu.Unlock()
	if lead == nil && len(st.viewers) > 0 {
		lead = st.viewers[0]
	}
	if lead == nil || lead.fps == st.fps && lead.kbps == st.kbps {
		return
	}
	st.fps, st.kbps = lead.fps, lead.kbps
	if st.restart != nil {
		st.restart()
	}
}

// rejoin asks for a keyframe for viewers who missed frames and have caught
// up since. Those who do so within a while of each other share it.
func (st *stream) rejoin() {
	now := time.Now()
	st.mu.Lock()
	due := now.Sub(st.recovered) > skipKeyframes
	if due {
		st.recovered = now
	}
	st.mu.Unlock()
	if due {
		st.requestKeyframe()
	}
}

// requestKeyframe passes on that a viewer cannot continue without one.
func (st *stream) requestKeyframe() {
	select {
	case st.keyframe <- struct{}{}:
	default:
	}
}

// Video sources of a stream.
const (
	modeDesktop = iota // the user's desktop, captured by this process
	modeSecure         // the lock screen, captured by the helper
	modeWait           // locked and no helper: nothing to show
)

func (st *stream) mode() int {
	switch {
	case !st.m.locked():
		return modeDesktop
	case st.m.secure():
		return modeSecure
	}
	return modeWait
}

// video runs the source that fits the desktop's state and changes over when
// the desktop is locked or unlocked.
func (st *stream) video() {
	secureFailures := 0
	for st.ctx.Err() == nil {
		mode := st.mode()
		ctx, cancel := context.WithCancel(st.ctx)
		st.mu.Lock()
		st.restart = cancel
		st.mu.Unlock()
		p := st.params()
		go func() {
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if st.mode() != mode {
						cancel()
						return
					}
				}
			}
		}()
		var err error
		switch mode {
		case modeDesktop:
			err = st.m.src.Run(ctx, p, st.emit, st.setStatus)
		case modeSecure:
			err = st.secureVideo(ctx, p)
		case modeWait:
			<-ctx.Done()
		}
		changed := ctx.Err() != nil
		cancel()
		switch {
		case st.ctx.Err() != nil:
			return
		case changed || err == nil:
			secureFailures = 0
		case mode == modeSecure:
			// The lock screen may not be capturable for a moment while the
			// desktop switches; keep trying, slowly.
			if secureFailures++; secureFailures <= 3 {
				logf("lock screen video: %v", err)
			}
			select {
			case <-st.ctx.Done():
			case <-time.After(2 * time.Second):
			}
		case st.mode() == modeDesktop:
			logf("video: %v", err)
			st.send(map[string]any{"t": "error", "message": err.Error()})
			for _, v := range st.watching() {
				v.close("video_failed")
			}
			return
		}
	}
}

func (st *stream) setStatus(s Status) {
	st.mu.Lock()
	st.status = s
	st.mu.Unlock()
	if s.Capture != "native" {
		st.tiles.reset() // nothing else clears them
	}
	st.send(statusMessage(s))
}

func statusMessage(s Status) map[string]any {
	return map[string]any{"t": "status", "capture": s.Capture, "encoder": s.Encoder}
}

// send tells every viewer.
func (st *stream) send(v any) {
	for _, s := range st.watching() {
		s.send(v)
	}
}

// secureVideo has the helper capture the lock screen and forwards the RTP
// it sends to a loopback port.
func (st *stream) secureVideo(ctx context.Context, p Params) error {
	conn, rtcpConn, err := listenRTP()
	if err != nil {
		return err
	}
	defer conn.Close()
	defer rtcpConn.Close()
	_ = conn.SetReadBuffer(4 << 20)
	ended := make(chan error, 1)
	go func() {
		ended <- st.m.o.Secure.Video(ctx, SecureVideo{FPS: p.FPS, BitrateKbps: p.BitrateKbps,
			Port: conn.LocalAddr().(*net.UDPAddr).Port, W: p.Display.W, H: p.Display.H})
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
					st.setStatus(Status{Capture: "lock", Encoder: "libx264"})
				}
				st.emit(pkt)
			}
		} else if !first && time.Since(started) > firstPacketTimeout {
			return errors.New("the helper sent no video")
		}
	}
}

// stallOthers is how long the one who sets the pace may hold up the rest.
const stallOthers = 3 * time.Second

// emit gives one video packet to every viewer. After a whole frame it waits
// for a viewer to have it, so that a slow network slows the encoder down
// instead of adding delay: for the one who operates the desktop, or the only
// one there is, or else half of them. With the last, viewers who share one
// slow link all get fewer frames, and a few slow ones do not hold up the
// rest. Who falls too far behind misses frames.
func (st *stream) emit(pkt *rtp.Packet) {
	st.videoSplice.apply(pkt, uint32(90000/st.nominal()))
	viewers := st.watching()
	alone := len(viewers) == 1
	var pace *session
	if alone {
		pace = viewers[0]
	} else {
		pace = st.m.controller.Load()
	}
	begins := beginsKeyframe(pkt.Payload)
	for _, v := range viewers {
		v.queueVideo(pkt, begins, v == pace)
	}
	if !pkt.Marker || len(viewers) == 0 {
		return
	}
	if alone {
		pace.flush(st.ctx, nil)
		return
	}
	t := time.NewTimer(stallOthers)
	defer t.Stop()
	// One who is not live has held the others up long enough already.
	if pace != nil && pace.live.Load() {
		pace.flush(st.ctx, t.C)
		return
	}
	live := slices.DeleteFunc(slices.Clone(viewers), func(v *session) bool { return !v.live.Load() })
	half := newMark((len(live) + 1) / 2)
	for _, v := range live {
		if !v.enqueuePacket(outgoing{mark: half}, false) {
			half.hit() // about to miss frames, so not worth waiting for
		}
	}
	if len(live) == 0 {
		return
	}
	select {
	case <-half.reached:
	case <-st.ctx.Done():
	case <-t.C:
		for _, v := range live {
			if len(v.queue) > 0 {
				v.skip()
			}
		}
	}
}

func (st *stream) nominal() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.fps
}

// beginsKeyframe reports whether an H.264 RTP payload carries a sequence
// parameter set, which the pipelines send in front of every keyframe.
func beginsKeyframe(payload []byte) bool {
	const sps, stapA = 7, 24
	if len(payload) == 0 {
		return false
	}
	switch payload[0] & 31 {
	case sps:
		return true
	case stapA:
		for b := payload[1:]; len(b) > 2; {
			if b[2]&31 == sps {
				return true
			}
			b = b[min(2+int(b[0])<<8+int(b[1]), len(b)):]
		}
	}
	return false
}

// departed is told of every frame that left the encoder: which tiles it
// already contains and the timestamp it has. For viewers whose picture
// begins with it, it reports whether they lack tiles sent since.
func (st *stream) departed(before, timestamp uint32) bool {
	joined := false
	for _, v := range st.watching() {
		if v.joined.Swap(false) {
			joined = true
			// What the viewer still shows from before a gap is outdated.
			st.tiles.eraseFor(v.tileChannel(), before, timestamp)
		}
	}
	return joined && st.tiles.next() > before
}

// tileTargets lists who a small change can be sent to as tiles; ok is false
// if someone can only be reached by the video.
func (st *stream) tileTargets() (to []tileChannel, ok bool) {
	for _, v := range st.watching() {
		if !v.live.Load() {
			continue // begins with a keyframe that has the whole picture
		}
		c := v.tileChannel()
		if c == nil {
			return nil, false
		}
		if c.BufferedAmount() > maxTileBacklog {
			if len(st.watching()) == 1 {
				return nil, false // the video slows down with the network
			}
			v.skip()
			continue
		}
		to = append(to, c)
	}
	return to, true
}

func (st *stream) tileChannels() (all []tileChannel) {
	for _, v := range st.watching() {
		if c := v.tileChannel(); c != nil {
			all = append(all, c)
		}
	}
	return all
}

// audio forwards sound to every viewer that asked for it. A capture that
// failed on the lock screen gets another chance on the user's desktop.
func (st *stream) audio() {
	defer func() {
		// The next one who wants sound tries again.
		st.mu.Lock()
		st.audioRun = false
		st.mu.Unlock()
	}()
	for st.ctx.Err() == nil {
		startedLocked := st.m.locked()
		err := st.m.aud.Run(st.ctx, func(pkt *rtp.Packet) {
			st.audioSplice.apply(pkt, 480)
			st.audioOn.Store(true)
			for _, v := range st.watching() {
				v.queueAudio(pkt)
			}
		})
		st.audioOn.Store(false)
		if err == nil || st.ctx.Err() != nil {
			return
		}
		// Everyone who joins tries again; a machine without sound says so once.
		msg := err.Error()
		if last := st.m.audioErr.Swap(&msg); last == nil || *last != msg {
			logf("audio: %v", err)
		}
		// The source has already tried to recover. Unlock can happen
		// during those attempts or after the source gives up.
		if !startedLocked && !st.m.locked() {
			return
		}
		for st.m.locked() {
			select {
			case <-st.ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
}

// cursor sends the pointer: its shape to everyone, for whoever operates the
// desktop draws it as the browser's own and so without the video's delay,
// and its position to those who only watch.
func (st *stream) cursor() {
	const period, shapeEvery = 33 * time.Millisecond, 3
	t := time.NewTicker(period)
	defer t.Stop()
	var last uint64
	hidden := false
	x, y := -1, -1
	for n := 0; ; n++ {
		select {
		case <-st.ctx.Done():
			return
		case <-t.C:
		}
		watched := false
		c := st.m.controller.Load()
		for _, v := range st.watching() {
			watched = watched || v != c
		}
		if n%shapeEvery != 0 && !watched {
			continue
		}
		ctx, cancel := context.WithTimeout(st.ctx, time.Second)
		state, err := st.m.o.Screen.Cursor(ctx)
		var img *cursorShape
		if err == nil && state.Visible && n%shapeEvery == 0 {
			img, err = st.shape(ctx)
		}
		cancel()
		if err != nil {
			continue
		}
		if state.Visible && (state.X != x || state.Y != y) {
			x, y = state.X, state.Y
			msg := map[string]any{"t": "pos", "x": x, "y": y}
			st.cursorMu.Lock()
			st.lastPos = msg
			st.cursorMu.Unlock()
			for _, v := range st.watching() {
				if v != c {
					v.send(msg)
				}
			}
		}
		var shape map[string]any
		switch {
		case !state.Visible && !hidden:
			hidden, last = true, 0
			shape = map[string]any{"t": "cursor", "hidden": true}
		case state.Visible && img != nil && (img.sum != last || hidden):
			hidden, last = false, img.sum
			shape = map[string]any{"t": "cursor", "w": img.w, "h": img.h, "hx": img.hx, "hy": img.hy, "png": img.png()}
		}
		if shape != nil {
			st.cursorMu.Lock()
			st.lastShape = shape
			st.cursorMu.Unlock()
			st.send(shape)
		}
	}
}

// greet tells a viewer whose control channel just opened what the others
// were told before.
func (st *stream) greet(v *session) {
	st.mu.Lock()
	status, display := st.status, st.display
	st.mu.Unlock()
	v.send(displayMessage(display)) // it may have changed since the session was opened
	if status.Capture != "" {
		v.send(statusMessage(status))
	}
	st.cursorMu.Lock()
	shape, pos := st.lastShape, st.lastPos
	st.cursorMu.Unlock()
	for _, msg := range []map[string]any{shape, pos} {
		if msg != nil {
			v.send(msg)
		}
	}
}

// clipboard tells whoever operates the desktop when its clipboard changes,
// so text copied there can be pasted on that person's machine. It is not
// shown to those who only watch.
func (st *stream) clipboard() {
	cb := st.m.o.Clipboard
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
		case <-st.ctx.Done():
			return
		case <-t.C:
		}
		seq, _ := cb.Sequence()
		if seq == last {
			continue
		}
		last = seq
		c := st.m.controller.Load()
		if c == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(st.ctx, 3*time.Second)
		content, err := cb.Read(ctx)
		cancel()
		if err != nil || content.Text == nil || *content.Text == "" {
			continue
		}
		if len(*content.Text) > MaxClipboardText {
			c.send(map[string]any{"t": "clip", "large": true})
			continue
		}
		c.send(map[string]any{"t": "clip", "text": *content.Text})
	}
}

// tend looks after the virtual monitor and follows the primary display when
// its resolution changes or another one takes its place.
func (st *stream) tend() {
	const period, tendEvery = 250 * time.Millisecond, 4
	t := time.NewTicker(period)
	defer t.Stop()
	var seen protocol.Rect
	for n := 1; ; n++ {
		select {
		case <-st.ctx.Done():
			return
		case <-t.C:
		}
		if n%tendEvery == 0 {
			st.mu.Lock()
			vsize, scale := st.vsize, st.scale
			st.mu.Unlock()
			st.m.tendDisplay(vsize, scale)
		}
		ctx, cancel := context.WithTimeout(st.ctx, time.Second)
		displays, err := st.m.o.Screen.Displays(ctx)
		cancel()
		if err != nil || len(displays) == 0 || displays[0].Bounds.W <= 0 || displays[0].Bounds.H <= 0 {
			continue // in the middle of a change
		}
		d := displays[0]
		if d.Bounds != st.area() && d.Bounds == seen {
			st.follow(d)
		}
		seen = d.Bounds
	}
}

// follow changes over to the display as it is now.
func (st *stream) follow(d screen.Display) {
	st.m.rememberDisplay(d)
	vsize, scale := st.m.virtualGeometry(d)
	st.mu.Lock()
	logf("the display changed from %dx%d to %dx%d", st.display.W, st.display.H, d.Bounds.W, d.Bounds.H)
	st.display, st.vsize, st.scale = d.Bounds, vsize, scale
	for _, v := range st.viewers {
		if v.autoKbps {
			v.kbps = defaultBitrate(d.Bounds)
		}
	}
	st.mu.Unlock()
	// Positions on the old display mean nothing on the new one.
	st.tiles.reset()
	st.send(displayMessage(d.Bounds))
	st.retune()
	st.mu.Lock()
	if st.restart != nil {
		st.restart()
	}
	st.mu.Unlock()
}

func displayMessage(d protocol.Rect) map[string]any {
	return map[string]any{"t": "display", "x": d.X, "y": d.Y, "w": d.W, "h": d.H}
}

func durationMS(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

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
