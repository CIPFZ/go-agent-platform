//go:build windows

package remote

import (
	"errors"
	"fmt"
	"image"
	"os"
	"time"

	"github.com/CIPFZ/go-agent-platform/internal/platform/win"
)

// reopenWithin is how long a lost duplication is retried before the pipeline
// is given up: switching to the lock screen or a display mode takes a moment.
const reopenWithin = 2 * time.Second

const (
	// probeAfter is how long the desktop may be still before it is checked
	// that changes would still arrive: with a laptop's lid closed the
	// duplication stays open but never delivers a frame. How fast the
	// compositor runs does not tell: it also rests on a still desktop.
	probeAfter = 5 * time.Second
	probeWait  = time.Second
)

// duplicationGrabber is a grabber on Desktop Duplication.
type duplicationGrabber struct {
	x, y int
	dup  *win.Duplication
	pic  *nv12
	// changed is when the last change arrived; zero before the first frame.
	changed time.Time
}

func newDuplicationGrabber(p Params) (grabber, error) {
	d, err := win.NewDuplication(p.Display.X, p.Display.Y)
	if err != nil {
		return nil, err
	}
	return &duplicationGrabber{x: p.Display.X, y: p.Display.Y, dup: d, pic: newNV12(d.Width, d.Height)}, nil
}

func (g *duplicationGrabber) Picture() *nv12 { return g.pic }
func (g *duplicationGrabber) Close()         { g.dup.Close() }

func (g *duplicationGrabber) Next(timeout time.Duration) (bool, error) {
	if time.Since(g.changed) <= probeAfter {
		return g.next(timeout)
	}
	done := win.NudgeCompositor(g.x, g.y)
	defer done()
	for end := time.Now().Add(probeWait); time.Now().Before(end); {
		if changed, err := g.next(50 * time.Millisecond); changed || err != nil {
			return changed, err
		}
	}
	return false, errNotComposed
}

func (g *duplicationGrabber) next(timeout time.Duration) (bool, error) {
	changed, err := g.dup.Next(timeout, func(pix []byte, stride int, dirty []win.RECT) {
		for _, r := range dirty {
			g.pic.convert(pix, stride, image.Rect(int(r.Left), int(r.Top), int(r.Right), int(r.Bottom)))
		}
	})
	if errors.Is(err, win.ErrDuplicationLost) {
		return false, g.reopen()
	}
	if changed {
		g.changed = time.Now()
	}
	return changed, err
}

// reopen duplicates the monitor again. Its first frame then replaces the
// whole picture.
func (g *duplicationGrabber) reopen() error {
	g.dup.Close()
	for start := time.Now(); ; {
		d, err := win.NewDuplication(g.x, g.y)
		if err == nil {
			g.dup, g.changed = d, time.Time{}
			if d.Width&^1 != g.pic.w || d.Height&^1 != g.pic.h {
				return fmt.Errorf("the display changed to %dx%d", d.Width, d.Height)
			}
			return nil
		}
		if time.Since(start) > reopenWithin {
			return fmt.Errorf("%w and cannot be opened again: %v", win.ErrDuplicationLost, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// keepDisplayOn turns the display on, if Windows had turned it off for lack
// of input, and keeps it on until the returned function is called. With the
// display off nothing is composed: Desktop Duplication delivers no frame and
// GDI about four a second.
func keepDisplayOn() (release func()) {
	if platformDisplayActive() {
		return win.KeepDisplayOn()
	}
	release = win.KeepDisplayOn()
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end) && !platformDisplayActive(); {
		time.Sleep(50 * time.Millisecond)
	}
	return release
}

func framePipe(size int) (r, w *os.File, err error) {
	rh, wh, err := win.NewFramePipe(size)
	if err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(rh), "frames"), os.NewFile(uintptr(wh), "frames"), nil
}
