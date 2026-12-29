package remote

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
)

// errNotComposed means the desktop is not being composed for any display, so
// that Desktop Duplication has nothing to deliver.
var errNotComposed = errors.New("the desktop is not being composed: no active display")

// feeder captures the desktop and writes it to an encoder process.
type feeder struct {
	pump   *pump
	grab   grabber
	r, w   *os.File
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // nil until start
}

// newFeeder opens the capture and becomes the standard input of cmd.
func newFeeder(c *candidate, p Params, cmd *exec.Cmd) (*feeder, error) {
	g, err := c.grab(p)
	if err != nil {
		return nil, err
	}
	// The pipe holds one frame, so writing one does not wait for ffmpeg to
	// read it piece by piece.
	width, height := g.Size()
	r, w, err := framePipe(width*height*3/2 + 64<<10)
	if err != nil {
		g.Close()
		return nil, err
	}
	cmd.Stdin = r
	f := &feeder{pump: newPump(p.FPS, p.Keyframe, p.Interactive), grab: g, r: r, w: w}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	return f, nil
}

// start begins feeding once the encoder runs. The channel receives why the
// feed ended, unless it was stopped.
func (f *feeder) start() <-chan error {
	// Only the child keeps the reading end, so that its exit fails a write
	// in progress.
	_ = f.r.Close()
	ended := make(chan error, 1)
	f.done = make(chan struct{})
	go func() {
		defer close(f.done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := f.pump.run(f.ctx, f.grab, f.w); err != nil && f.ctx.Err() == nil {
			ended <- err
		}
	}()
	return ended
}

// stop ends the feed; the encoder must have exited or never have started.
func (f *feeder) stop() {
	f.cancel()
	_ = f.r.Close()
	if f.done != nil {
		<-f.done
	}
	_ = f.w.Close()
	f.grab.Close()
}
