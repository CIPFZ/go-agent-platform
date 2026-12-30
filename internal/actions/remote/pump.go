package remote

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// grabber keeps a picture up to date with the desktop.
type grabber interface {
	// Next waits up to timeout for a change and applies it to the picture.
	Next(timeout time.Duration) (changed bool, err error)
	// Size of the picture; it never changes.
	Size() (w, h int)
	// Take returns what changed since it was called last, and says whether
	// the next changes are wanted as tiles at all.
	Take(tiles bool) change
	// WriteTo writes the picture (NV12).
	WriteTo(w io.Writer) (int64, error)
	Close()
}

// The encoder reads frames in the IVF container because it carries a
// timestamp per frame: ffmpeg's command line has no way to ask for a
// keyframe at will, but it can force one by an expression over the
// timestamp. Ticks are half milliseconds; an odd one asks for a keyframe.
const (
	ivfTicksPerSecond = 2000
	ivfHeaderSize     = 32
	ivfFrameHeader    = 12
	keyframeExpr      = "expr:eq(mod(round(t*2000),2),1)"
)

func ivfHeader(w, h int) []byte {
	b := make([]byte, ivfHeaderSize)
	copy(b, "DKIF")
	binary.LittleEndian.PutUint16(b[6:], ivfHeaderSize)
	copy(b[8:], "NV12")
	binary.LittleEndian.PutUint16(b[12:], uint16(w))
	binary.LittleEndian.PutUint16(b[14:], uint16(h))
	binary.LittleEndian.PutUint32(b[16:], ivfTicksPerSecond)
	binary.LittleEndian.PutUint32(b[20:], 1)
	return b
}

const (
	// maxInFlight is how many frames may be inside the encoder. When it
	// falls behind, newer content replaces older instead of queueing.
	maxInFlight = 2
	// ackLost gives up on frames whose end was never seen.
	ackLost = 500 * time.Millisecond
	// keyframeGap bounds how often the viewer's requests are honoured.
	keyframeGap = 500 * time.Millisecond
	// grabWait is the longest single wait for a change; it bounds how long a
	// stop or a keyframe request goes unnoticed.
	grabWait = 50 * time.Millisecond
)

// After a change the encoder has only had one frame's share of bits for it.
// The picture is sent again until the encoder has nothing left to improve,
// which shows in frames that carry next to nothing. Some do so earlier, while
// the bits of a large frame are being paid back, hence the least time.
const (
	refineEvery = 40 * time.Millisecond
	refineLeast = 600 * time.Millisecond
	refineMost  = 3 * time.Second
	refineQuiet = 5   // frames in a row
	quietFrame  = 600 // bytes
	// repeatEvery is how often a finished picture is sent. It costs some 60
	// bytes. A viewer that lost the last packets notices the gap, and Chrome
	// does not take the silence for a failure: after three seconds without a
	// frame it asks for a keyframe, which starts the picture's quality over.
	repeatEvery = 2 * time.Second
)

// pump feeds an encoder with the desktop: a frame when something changed, at
// most fps a second, always the newest content.
type pump struct {
	fps int
	// interactive reports whether the viewer is operating the desktop. The
	// frame rate is then doubled, up to MaxFPS: what the hand does has to
	// follow it, while watching is as good at the nominal rate.
	interactive func() bool
	// keyframe is signalled when the viewer needs one.
	keyframe <-chan struct{}
	// tiles shows small changes without the encoder; nil if the viewer
	// cannot.
	tiles *tileSender
	// clears holds, for each frame inside the encoder, what tiles it makes
	// obsolete.
	mu     sync.Mutex
	clears []tileClear
	// departed is told of every frame that leaves the encoder: the number of
	// the first tile it does not contain, and its timestamp. It reports
	// whether someone needs another frame at once.
	departed func(before, timestamp uint32) bool
	refresh  chan struct{}
	// acks is signalled for every frame that left the encoder.
	acks chan struct{}
	// quiet counts the frames in a row that carried next to nothing.
	quiet atomic.Int32
	// oldest is when the oldest frame inside the encoder was written, in
	// Unix nanoseconds, or 0: what tells a stalled encoder from a still
	// desktop.
	oldest atomic.Int64
	frames atomic.Uint64
	// sending is set while encoded video waits for the network.
	sending atomic.Bool
}

func newPump(p Params) *pump {
	return &pump{fps: p.FPS, keyframe: p.Keyframe, interactive: p.Interactive, tiles: p.tiles, departed: p.departed, refresh: make(chan struct{}, 1), acks: make(chan struct{}, 64)}
}

// interval is the shortest time between two frames at the moment.
func (p *pump) interval() time.Duration {
	fps := p.fps
	if p.interactive != nil && p.interactive() {
		fps = max(fps, min(2*fps, MaxFPS))
	}
	return time.Second / time.Duration(fps)
}

// ack reports that a frame left the encoder, with the timestamp it carries
// to the viewer and its size.
func (p *pump) ack(timestamp uint32, size int) {
	if size <= quietFrame {
		p.quiet.Add(1)
	} else {
		p.quiet.Store(0)
	}
	p.mu.Lock()
	var c tileClear
	if len(p.clears) > 0 {
		c, p.clears = p.clears[0], p.clears[1:]
	}
	p.mu.Unlock()
	p.tiles.clear(c, timestamp)
	if p.departed != nil && p.departed(c.before, timestamp) {
		select {
		case p.refresh <- struct{}{}:
		default:
		}
	}
	select {
	case p.acks <- struct{}{}:
	default:
	}
}

// stalled reports whether a frame has been inside the encoder for longer
// than d.
func (p *pump) stalled(d time.Duration) bool {
	t := p.oldest.Load()
	return t != 0 && time.Since(time.Unix(0, t)) > d
}

func (p *pump) run(ctx context.Context, g grabber, w io.Writer) error {
	width, height := g.Size()
	if _, err := w.Write(ivfHeader(width, height)); err != nil {
		return err
	}
	var (
		start   time.Time   // of the first frame; zero before it
		due     time.Time   // when the next frame may be written
		wrote   time.Time   // when the last frame was written
		keyed   time.Time   // when the last keyframe was
		inside  []time.Time // when each frame inside the encoder was written
		have    bool        // the picture holds the desktop
		wantKey bool        // a viewer asked for a keyframe
		again   bool        // a viewer needs the picture once more
		since   time.Time   // when the picture last changed
		tick    int64
		head    [ivfFrameHeader]byte
		lost    tileClear // of frames whose end was never seen
		budget  tileBudget
	)
	acked := func() {
		if len(inside) > 0 {
			inside = inside[1:]
		}
		p.setOldest(inside)
	}
	for ctx.Err() == nil {
		for more := true; more; {
			select {
			case <-p.acks:
				acked()
			case <-p.keyframe:
				wantKey = true
			case <-p.refresh:
				again = true
			default:
				more = false
			}
		}
		now := time.Now()
		if len(inside) >= maxInFlight && now.Sub(wrote) > ackLost && !p.sending.Load() {
			inside = inside[:0]
			p.mu.Lock()
			for _, c := range p.clears {
				lost.add(c)
			}
			p.clears = nil
			p.mu.Unlock()
		}
		// While a frame could not be written anyway, let changes gather: the
		// desktop is then read once per frame sent, not once per refresh.
		busy := len(inside) >= maxInFlight
		if busy || now.Before(due) {
			wait := due.Sub(now)
			if busy {
				wait = grabWait
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case <-t.C:
			case <-p.acks:
				acked()
			}
			t.Stop()
			continue
		}

		repeatAt := wrote.Add(repeatEvery)
		if age := now.Sub(since); age < refineLeast || age < refineMost && p.quiet.Load() < refineQuiet {
			repeatAt = wrote.Add(refineEvery)
		}
		key := wantKey && now.Sub(keyed) >= keyframeGap
		pending := have && (key || again || !now.Before(repeatAt))
		var wait time.Duration
		if !pending {
			wait = grabWait
			if have {
				wait = min(wait, repeatAt.Sub(now)+time.Millisecond)
			}
		}
		changed, err := g.Next(wait)
		if err != nil {
			return err
		}
		obsolete := lost
		if changed {
			c := g.Take(!budget.moving(now))
			if !have && !c.large {
				continue // a patch, before there is a desktop to put it on
			}
			if have && budget.allow(c, now) && p.tiles.send(c.tiles) {
				// The viewer has it; the video gets it with its next frame.
				changed = false
				due = time.Now().Add(p.interval())
			} else {
				obsolete.add(tileClear{before: p.tiles.next(), rects: c.rects})
			}
			have = true
		}
		if !changed && !pending {
			continue
		}
		// Whatever tiles there are, this frame has their content.
		obsolete.add(tileClear{before: p.tiles.next()})
		lost, again = tileClear{}, false
		now = time.Now()

		if changed || key {
			since = now
			p.quiet.Store(0)
		}
		if start.IsZero() {
			// The first frame is a keyframe by itself. Its tick has to be 0:
			// ffmpeg subtracts it from the others.
			start, keyed = now, now
		} else {
			tick = max(now.Sub(start).Milliseconds()*2, tick&^1+2)
			if key {
				tick |= 1
				keyed, wantKey = now, false
			}
		}
		binary.LittleEndian.PutUint32(head[:], uint32(width*height*3/2))
		binary.LittleEndian.PutUint64(head[4:], uint64(tick))
		inside = append(inside, now)
		p.setOldest(inside)
		p.mu.Lock()
		p.clears = append(p.clears, obsolete)
		p.mu.Unlock()
		wrote = now
		// Keep the average rate exact. A late frame, or the first after a
		// pause, may be followed by one other at once, but no more: reading
		// the desktop can take most of an interval by itself (13 ms where
		// Windows renders in software), and waiting out a whole interval
		// after every late frame halved the rate.
		if due = due.Add(p.interval()); due.Before(now) {
			due = now
		}
		if _, err := w.Write(head[:]); err != nil {
			return err
		}
		if _, err := g.WriteTo(w); err != nil {
			return err
		}
		p.frames.Add(1)
	}
	return nil
}

func (p *pump) setOldest(inside []time.Time) {
	if len(inside) == 0 {
		p.oldest.Store(0)
		return
	}
	p.oldest.Store(inside[0].UnixNano())
}
