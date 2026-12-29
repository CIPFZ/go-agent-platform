//go:build windows

package remote

import (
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
	earlyAfter  = 4 * time.Millisecond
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
	armed     time.Time
	until     time.Time
	ref, cur  win.WindowImage // before the change, and the latest
	reference bool            // ref holds what the picture shows
	// near is where the last change was, in the window: looked at first,
	// because reading and comparing a whole window takes 1.5 ms of CPU.
	near   []image.Rectangle
	wideAt time.Time // when to look at the whole window next
	found  bool      // a reaction to the last input
	misses int       // inputs in a row without one
}

func newEarlyReader(g *duplicationGrabber) *earlyReader {
	return &earlyReader{g: g, wake: make(chan struct{}, 1)}
}

func rect(r image.Rectangle) win.RECT {
	return win.RECT{Left: int32(r.Min.X), Top: int32(r.Min.Y), Right: int32(r.Max.X), Bottom: int32(r.Max.Y)}
}

func whole(m *win.WindowImage) image.Rectangle {
	return image.Rect(0, 0, int(m.Bounds.Right-m.Bounds.Left), int(m.Bounds.Bottom-m.Bounds.Top))
}

// widePeriod is how often the whole window is looked at: rarely if the change
// is expected elsewhere, or if this application never shows any.
func (e *earlyReader) widePeriod() time.Duration {
	switch {
	case e.misses >= 3:
		return 15 * time.Millisecond
	case e.near != nil:
		return 8 * time.Millisecond
	}
	return 3 * time.Millisecond
}

// arm is called right before an input is applied.
func (e *earlyReader) arm() {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if !e.armed.IsZero() {
		if e.found {
			e.misses = 0
		} else {
			e.misses++
		}
	}
	e.found = false
	if !now.Before(e.until) || !e.reference {
		e.reference = e.near != nil && readParts(&e.ref, e.near) == nil
		if !e.reference {
			e.near = nil
			e.reference = e.ref.Read(win.RECT{}) == nil
		}
	}
	if !e.reference {
		return
	}
	e.armed, e.until, e.wideAt = now, now.Add(earlyFor), now.Add(e.widePeriod())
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
	now := time.Now()
	if !e.reference || !now.Before(e.until) {
		return false
	}
	all := []image.Rectangle{whole(&e.ref)}
	parts := e.near
	if !now.Before(e.wideAt) {
		e.wideAt = now.Add(e.widePeriod())
		parts = all
	}
	if parts == nil {
		return true
	}
	seen := win.Ticks()
	if !e.read(parts) {
		return false
	}
	rects := changedWithin(e.ref.Pix, e.cur.Pix, e.cur.Stride, parts)
	if len(rects) == 0 {
		return true
	}
	// Wait until the application has finished painting.
	for try := 0; ; try++ {
		if cutOff(rects, parts, all[0]) {
			parts = all
			if seen = win.Ticks(); !e.read(parts) {
				return false
			}
			rects = changedWithin(e.ref.Pix, e.cur.Pix, e.cur.Stride, parts)
		}
		// The change is the reference from now on.
		for _, r := range rects {
			copyPart(e.ref.Pix, e.cur.Pix, e.ref.Stride, r)
		}
		time.Sleep(earlySettle)
		again := win.Ticks()
		if !e.read(parts) {
			return false
		}
		more := changedWithin(e.ref.Pix, e.cur.Pix, e.cur.Stride, parts)
		if len(more) == 0 {
			break
		}
		if try == 4 {
			// Moving content, not a reaction that is over.
			e.reference = false
			return false
		}
		rects, seen = mergeRects(rects, more), again
	}
	e.show(rects, seen)
	e.found = true
	e.near = around(rects, all[0])
	if end := time.Now().Add(earlyAfter); end.Before(e.until) {
		e.until = end
	}
	return true
}

func readParts(m *win.WindowImage, parts []image.Rectangle) error {
	for _, r := range parts {
		if err := m.Read(rect(r)); err != nil {
			return err
		}
	}
	return nil
}

// read gets the latest content of parts of the window.
func (e *earlyReader) read(parts []image.Rectangle) bool {
	var err error
	if e.cur.Window != e.ref.Window || e.cur.Bounds != e.ref.Bounds {
		err = e.cur.Read(win.RECT{})
	} else {
		err = readParts(&e.cur, parts)
	}
	if err != nil || e.cur.Window != e.ref.Window || e.cur.Bounds != e.ref.Bounds {
		// Another window, or this one moved: the compositor's to show.
		e.reference, e.near = false, nil
		return false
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
		if !win.Shows(e.ref.Window, rect(d)) {
			continue
		}
		ps = append(ps, patch{bgra: cut(e.ref.Pix, e.ref.Stride, origin, r), seen: seen})
	}
	if len(ps) > 0 {
		e.g.patch(ps)
	}
}
