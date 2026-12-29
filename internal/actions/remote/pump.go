package remote

import (
	"context"
	"encoding/binary"
	"io"
	"sync/atomic"
	"time"
)

// grabber keeps a picture up to date with the desktop.
type grabber interface {
	// Next waits up to timeout for a change and applies it to the picture.
	Next(timeout time.Duration) (changed bool, err error)
	// Size of the picture; it never changes.
	Size() (w, h int)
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

// settle is when the last picture is sent again after the desktop stopped
// changing. The encoder spends the repeats on quality, and a viewer that
// lost the last packets notices the gap; the final interval repeats for ever.
var settle = []time.Duration{100 * time.Millisecond, 400 * time.Millisecond, 1500 * time.Millisecond, 5 * time.Second}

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
	// acks is signalled for every frame that left the encoder.
	acks chan struct{}
	// oldest is when the oldest frame inside the encoder was written, in
	// Unix nanoseconds, or 0: what tells a stalled encoder from a still
	// desktop.
	oldest atomic.Int64
	frames atomic.Uint64
	// sending is set while encoded video waits for the network.
	sending atomic.Bool
}

func newPump(fps int, keyframe <-chan struct{}, interactive func() bool) *pump {
	return &pump{fps: fps, keyframe: keyframe, interactive: interactive, acks: make(chan struct{}, 64)}
}

// interval is the shortest time between two frames at the moment.
func (p *pump) interval() time.Duration {
	fps := p.fps
	if p.interactive != nil && p.interactive() {
		fps = max(fps, min(2*fps, MaxFPS))
	}
	return time.Second / time.Duration(fps)
}

// ack reports that a frame left the encoder.
func (p *pump) ack() {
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
		wantKey bool        // the viewer asked for a keyframe
		repeats int         // of the last picture so far
		tick    int64
		head    [ivfFrameHeader]byte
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
			default:
				more = false
			}
		}
		now := time.Now()
		if len(inside) >= maxInFlight && now.Sub(wrote) > ackLost && !p.sending.Load() {
			inside = inside[:0]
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

		repeatAt := wrote.Add(settle[repeats])
		key := wantKey && now.Sub(keyed) >= keyframeGap
		pending := have && (key || !now.Before(repeatAt))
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
		have = have || changed
		if !changed && !pending {
			continue
		}
		now = time.Now()

		if changed {
			repeats = 0
		} else if !key {
			repeats = min(repeats+1, len(settle)-1)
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
