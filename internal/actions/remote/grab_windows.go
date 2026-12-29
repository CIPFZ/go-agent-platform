//go:build windows

package remote

import (
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"runtime"
	"sync"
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
	// patchOverdue is when the desktop is asked to confirm a patch that no
	// composed image has replaced yet.
	patchOverdue = 200 * time.Millisecond
	// composeMargin allows for the time between the compositor collecting
	// the windows' contents and the time it reports.
	composeMargin = 4 * time.Millisecond
)

// duplicationGrabber is a grabber on Desktop Duplication, with a shortcut
// for what follows an input: see earlyReader.
type duplicationGrabber struct {
	display image.Rectangle // on the desktop
	hook    *InputHook
	early   *earlyReader

	mu      sync.Mutex // guards overlay and the picture
	overlay overlay

	// The duplication belongs to one goroutine. It takes one image for each
	// request, so that changes gather until a frame is wanted.
	dup     *win.Duplication
	changed time.Time // when the last image arrived; zero before the first
	request chan struct{}
	result  chan grabResult
	asked   bool // Next's: a request is under way
	quit    chan struct{}
	done    sync.WaitGroup
	patched chan struct{}
}

type grabResult struct {
	changed bool
	err     error
}

func ticks(d time.Duration) int64 {
	return int64(d.Seconds() * float64(win.TicksPerSecond()))
}

func newDuplicationGrabber(p Params) (grabber, error) {
	d, err := win.NewDuplication(p.Display.X, p.Display.Y)
	if err != nil {
		return nil, err
	}
	g := &duplicationGrabber{
		display: image.Rect(0, 0, d.Width, d.Height).Add(image.Pt(p.Display.X, p.Display.Y)),
		overlay: overlay{pic: newNV12(d.Width, d.Height), margin: ticks(composeMargin)},
		hook:    p.BeforeInput, dup: d,
		request: make(chan struct{}, 1), result: make(chan grabResult, 1), quit: make(chan struct{}), patched: make(chan struct{}, 1),
	}
	g.done.Go(g.capture)
	if g.hook != nil {
		g.early = newEarlyReader(g)
		g.done.Go(g.early.run)
		g.hook.set(g.early.arm)
	}
	return g, nil
}

func (g *duplicationGrabber) Size() (w, h int) { return g.overlay.pic.w, g.overlay.pic.h }

func (g *duplicationGrabber) WriteTo(w io.Writer) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	n, err := w.Write(g.overlay.pic.pix)
	return int64(n), err
}

func (g *duplicationGrabber) Close() {
	if g.hook != nil {
		g.hook.clear()
	}
	close(g.quit)
	g.done.Wait()
}

func (g *duplicationGrabber) Next(timeout time.Duration) (bool, error) {
	if !g.asked {
		g.asked = true
		g.request <- struct{}{}
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-g.patched:
		return true, nil
	case r := <-g.result:
		g.asked = false
		return r.changed, r.err
	case <-t.C:
		return false, nil
	}
}

// capture answers the requests.
func (g *duplicationGrabber) capture() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() { g.dup.Close() }()
	for {
		select {
		case <-g.quit:
			return
		case <-g.request:
		}
		changed, err := g.image()
		g.result <- grabResult{changed, err}
	}
}

func (g *duplicationGrabber) image() (bool, error) {
	if time.Since(g.changed) <= probeAfter && !g.overdue() {
		return g.next(grabWait)
	}
	done := win.NudgeCompositor(g.display.Min.X, g.display.Min.Y)
	defer done()
	for end := time.Now().Add(probeWait); time.Now().Before(end); {
		before := g.changed
		if changed, err := g.next(grabWait); err != nil || g.changed != before {
			return changed, err
		}
	}
	return false, errNotComposed
}

func (g *duplicationGrabber) overdue() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	t := g.overlay.oldest()
	return t != 0 && win.Ticks()-t > ticks(patchOverdue)
}

func (g *duplicationGrabber) next(timeout time.Duration) (bool, error) {
	different := false
	arrived, err := g.dup.Next(timeout, func(composed int64) []win.RECT {
		g.mu.Lock()
		defer g.mu.Unlock()
		var out []win.RECT
		for _, r := range g.overlay.settle(composed) {
			out = append(out, win.RECT{Left: int32(r.Min.X), Top: int32(r.Min.Y), Right: int32(r.Max.X), Bottom: int32(r.Max.Y)})
		}
		return out
	}, func(pix []byte, stride int, dirty []win.RECT) {
		rects := make([]image.Rectangle, len(dirty))
		for i, r := range dirty {
			rects[i] = image.Rect(int(r.Left), int(r.Top), int(r.Right), int(r.Bottom))
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		different = g.overlay.composed(pix, stride, rects)
	})
	if errors.Is(err, win.ErrDuplicationLost) {
		return false, g.reopen()
	}
	first := g.changed.IsZero()
	if arrived {
		g.changed = time.Now()
	}
	return arrived && (different || first), err
}

// patch shows ps at once.
func (g *duplicationGrabber) patch(ps []patch) {
	g.mu.Lock()
	g.overlay.add(ps...)
	g.mu.Unlock()
	select {
	case g.patched <- struct{}{}:
	default:
	}
}

// reopen duplicates the monitor again. Its first frame then replaces the
// whole picture.
func (g *duplicationGrabber) reopen() error {
	g.dup.Close()
	for start := time.Now(); ; {
		d, err := win.NewDuplication(g.display.Min.X, g.display.Min.Y)
		if err == nil {
			g.dup, g.changed = d, time.Time{}
			if w, h := g.Size(); d.Width&^1 != w || d.Height&^1 != h {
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
