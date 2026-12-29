//go:build windows

package remote

import (
	"bytes"
	"image"
	"sync"
	"time"

	"github.com/CIPFZ/go-agent-platform/internal/platform/win"
)

const (
	// earlyFor is how long after an input a reaction is looked for. Later
	// than this the compositor's image is about as early.
	earlyFor = 40 * time.Millisecond
	// earlyAfter is how long it is looked for more once one was found.
	earlyAfter  = 10 * time.Millisecond
	earlyPeriod = 1500 * time.Microsecond
	// earlySettle is how long the content has to stay the same to be taken
	// for finished rather than half painted.
	earlySettle = 700 * time.Microsecond
)

// earlyReader shows the reaction to an input before the compositor does. The
// desktop's image is a frame or two old: a change waits for the next
// composition and that one for the next refresh, 29 ms together on a machine
// without GPU. The foreground window's own content has it 2 to 4 ms after
// the key. Applications that draw through the GPU cannot be read this way;
// nothing changes for them.
type earlyReader struct {
	g    *duplicationGrabber
	wake chan struct{}

	mu        sync.Mutex
	until     time.Time
	ref, cur  win.WindowImage // before the change, and the latest
	reference bool            // ref holds what the picture shows
}

func newEarlyReader(g *duplicationGrabber) *earlyReader {
	return &earlyReader{g: g, wake: make(chan struct{}, 1)}
}

// arm is called right before an input is applied.
func (e *earlyReader) arm() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if !now.Before(e.until) || !e.reference {
		e.reference = e.ref.Read() == nil
	}
	if !e.reference {
		return
	}
	e.until = now.Add(earlyFor)
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *earlyReader) run() {
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.ref.Close()
		e.cur.Close()
	}()
	for {
		select {
		case <-e.g.quit:
			return
		case <-e.wake:
		}
		for e.look() {
			time.Sleep(earlyPeriod)
		}
	}
}

// look checks once for a change and shows it. It reports whether to go on.
func (e *earlyReader) look() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.reference || !time.Now().Before(e.until) {
		return false
	}
	seen := win.Ticks()
	if e.cur.Read() != nil || e.cur.Window != e.ref.Window || e.cur.Bounds != e.ref.Bounds {
		// Another window, or this one moved: the compositor's to show.
		e.reference = false
		return false
	}
	w, h := int(e.cur.Bounds.Right-e.cur.Bounds.Left), int(e.cur.Bounds.Bottom-e.cur.Bounds.Top)
	if bytes.Equal(e.ref.Pix, e.cur.Pix) {
		return true
	}
	// Wait until the application has finished painting.
	var rects []image.Rectangle
	for try := 0; ; try++ {
		rects = mergeRects(rects, changedRects(e.ref.Pix, e.cur.Pix, e.cur.Stride, w, h))
		e.ref, e.cur = e.cur, e.ref // the change is the reference from now on
		time.Sleep(earlySettle)
		again := win.Ticks()
		if e.cur.Read() != nil || e.cur.Window != e.ref.Window || e.cur.Bounds != e.ref.Bounds {
			e.reference = false
			return false
		}
		if bytes.Equal(e.ref.Pix, e.cur.Pix) {
			e.show(rects, seen)
			break
		}
		if try == 4 {
			// Moving content, not a reaction that is over.
			e.reference = false
			return false
		}
		seen = again
	}
	if end := time.Now().Add(earlyAfter); end.Before(e.until) {
		e.until = end
	}
	return true
}

func (e *earlyReader) show(rects []image.Rectangle, seen int64) {
	b := e.ref.Bounds
	origin := image.Pt(int(b.Left), int(b.Top)).Sub(e.g.display.Min)
	visible := image.Rectangle{Max: e.g.display.Size()}
	var ps []patch
	for _, r := range rects {
		r = r.Add(origin).Intersect(visible)
		if r.Empty() {
			continue
		}
		d := r.Add(e.g.display.Min)
		if !win.Shows(e.ref.Window, win.RECT{Left: int32(d.Min.X), Top: int32(d.Min.Y), Right: int32(d.Max.X), Bottom: int32(d.Max.Y)}) {
			continue
		}
		ps = append(ps, patch{bgra: cut(e.ref.Pix, e.ref.Stride, origin, r), seen: seen})
	}
	if len(ps) > 0 {
		e.g.patch(ps)
	}
}
