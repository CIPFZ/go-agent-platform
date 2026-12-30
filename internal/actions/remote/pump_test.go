package remote

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"io"
	"math/rand"
	"testing"
	"testing/synctest"
	"time"
)

// stillPicture is the part of a grabber that holds the picture.
type stillPicture struct{ pic *nv12 }

func (s stillPicture) Take(bool) change { return change{large: true} }
func (s stillPicture) Size() (int, int) { return s.pic.w, s.pic.h }
func (s stillPicture) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(s.pic.pix)
	return int64(n), err
}

// scriptedGrabber changes the desktop every period until stop; reads counts
// how often a change was picked up.
type scriptedGrabber struct {
	stillPicture
	period time.Duration
	stop   time.Time
	next   time.Time
	reads  int
}

func (g *scriptedGrabber) Close() {}
func (g *scriptedGrabber) Next(timeout time.Duration) (bool, error) {
	now := time.Now()
	if g.next.After(g.stop) || g.next.After(now.Add(timeout)) {
		time.Sleep(timeout)
		return false, nil
	}
	time.Sleep(max(g.next.Sub(now), 0))
	for !g.next.After(time.Now()) {
		g.next = g.next.Add(g.period)
	}
	g.reads++
	return true, nil
}

type sentFrame struct {
	at   time.Duration
	tick int64
}

// encoderPipe records the frames a pump writes and acknowledges each after
// delay; a negative delay never does.
type encoderPipe struct {
	// refines is how many frames after a change still carry something.
	refines int
	p       *pump
	start   time.Time
	delay   time.Duration
	header  []byte
	frames  []sentFrame
}

func (e *encoderPipe) size(frame uint32) int {
	if int(frame) <= e.refines {
		return 5000
	}
	return 80
}

func (e *encoderPipe) Write(b []byte) (int, error) {
	switch len(b) {
	case ivfHeaderSize:
		e.header = bytes.Clone(b)
	case ivfFrameHeader:
		e.frames = append(e.frames, sentFrame{time.Since(e.start), int64(binary.LittleEndian.Uint64(b[4:]))})
		if e.delay >= 0 {
			at := uint32(len(e.frames))
			time.AfterFunc(e.delay, func() { e.p.ack(at, e.size(at)) })
		}
	}
	return len(b), nil
}

func runPump(t *testing.T, period, active, total, delay time.Duration, keyframe chan struct{}, during func()) (*encoderPipe, *scriptedGrabber) {
	t.Helper()
	p := newPump(Params{FPS: 30, Keyframe: keyframe})
	start := time.Now()
	g := &scriptedGrabber{stillPicture: stillPicture{newNV12(4, 4)}, period: period, next: start, stop: start.Add(active)}
	e := &encoderPipe{p: p, start: start, delay: delay}
	ctx, cancel := context.WithTimeout(context.Background(), total)
	defer cancel()
	if during != nil {
		go during()
	}
	if err := p.run(ctx, g, e); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(e.frames); i++ {
		if e.frames[i].tick <= e.frames[i-1].tick {
			t.Fatalf("ticks do not increase: %v then %v", e.frames[i-1], e.frames[i])
		}
	}
	if e.frames[0].tick != 0 {
		t.Fatalf("the first tick is %d", e.frames[0].tick)
	}
	return e, g
}

func keys(e *encoderPipe) (n int) {
	for _, f := range e.frames {
		n += int(f.tick & 1)
	}
	return n
}

func TestPumpHoldsTheRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A desktop refreshing at 64 Hz, viewed at 30 frames a second.
		e, g := runPump(t, time.Second/64, 10*time.Second, 10*time.Second, 10*time.Millisecond, nil, nil)
		if n := len(e.frames); n < 290 || n > 302 {
			t.Errorf("%d frames in 10 s, want about 300", n)
		}
		// Between frames changes gather instead of being read one by one.
		if g.reads > len(e.frames)*3/2 {
			t.Errorf("%d reads for %d frames", g.reads, len(e.frames))
		}
	})
}

// slowGrabber takes long to read the desktop.
type slowGrabber struct {
	scriptedGrabber
	cost time.Duration
}

func (g *slowGrabber) Next(timeout time.Duration) (bool, error) {
	changed, err := g.scriptedGrabber.Next(timeout)
	if changed {
		time.Sleep(g.cost)
	}
	return changed, err
}

func TestPumpKeepsUpWithSlowReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Waiting for a refresh and reading it take up to 36 ms, a little
		// more than the interval.
		p := newPump(Params{FPS: 30})
		start := time.Now()
		g := &slowGrabber{scriptedGrabber{stillPicture: stillPicture{newNV12(4, 4)}, period: time.Second / 64, next: start, stop: start.Add(time.Hour)}, 20 * time.Millisecond}
		e := &encoderPipe{p: p, start: start, delay: 10 * time.Millisecond}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := p.run(ctx, g, e); err != nil {
			t.Fatal(err)
		}
		if n := len(e.frames); n < 270 || n > 302 {
			t.Errorf("%d frames in 10 s, want nearly 300", n)
		}
	})
}

func TestPumpSpeedsUpWhileOperated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		p := newPump(Params{FPS: 30, Interactive: func() bool { return time.Since(start) < 5*time.Second }})
		g := &scriptedGrabber{stillPicture: stillPicture{newNV12(4, 4)}, period: time.Second / 64, next: start, stop: start.Add(time.Hour)}
		e := &encoderPipe{p: p, start: start, delay: 5 * time.Millisecond}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := p.run(ctx, g, e); err != nil {
			t.Fatal(err)
		}
		var fast int
		for _, f := range e.frames {
			if f.at < 5*time.Second {
				fast++
			}
		}
		if slow := len(e.frames) - fast; fast < 280 || fast > 302 || slow < 140 || slow > 153 {
			t.Errorf("%d frames in 5 s of operating and %d in 5 s of watching, want 300 and 150", fast, slow)
		}
	})
}

func TestPumpIdlesOnAStillDesktop(t *testing.T) {
	for _, c := range []struct{ refines, least, most int }{
		{1, 22, 28},      // simple: 0.6 s of repeats, then one every 2 s
		{30, 40, 48},     // improved by 30 frames, 5 quiet ones to be sure
		{1000, 80, 88}} { // never done: 3 s at most
		synctest.Test(t, func(t *testing.T) {
			p := newPump(Params{FPS: 30})
			start := time.Now()
			g := &scriptedGrabber{stillPicture: stillPicture{newNV12(4, 4)}, period: time.Second, next: start, stop: start}
			e := &encoderPipe{p: p, start: start, delay: 10 * time.Millisecond, refines: c.refines}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if err := p.run(ctx, g, e); err != nil {
				t.Fatal(err)
			}
			if n := len(e.frames); n < c.least || n > c.most {
				t.Errorf("%d frames in 20 still seconds, want %d to %d", n, c.least, c.most)
			}
			if keys(e) != 0 {
				t.Errorf("a still desktop sent %d keyframes nobody asked for", keys(e))
			}
		})
	}
}

func TestPumpReactsAtOnceAfterIdling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Changes 700 ms apart must not wait for the rate limit.
		e, _ := runPump(t, 700*time.Millisecond, 7*time.Second, 7*time.Second, 10*time.Millisecond, nil, nil)
		for i := 1; i <= 9; i++ {
			at, found := time.Duration(i)*700*time.Millisecond, false
			for _, f := range e.frames {
				found = found || f.at >= at && f.at < at+5*time.Millisecond
			}
			if !found {
				t.Errorf("the change at %v was not sent within 5 ms: %v", at, e.frames)
			}
		}
	})
}

func TestPumpSkipsWhenTheEncoderIsSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 200 ms per frame, two in flight: ten a second, not thirty queued.
		e, _ := runPump(t, time.Second/64, 5*time.Second, 5*time.Second, 200*time.Millisecond, nil, nil)
		if n := len(e.frames); n < 45 || n > 55 {
			t.Errorf("%d frames in 5 s, want about 50", n)
		}
	})
}

func TestPumpSurvivesLostAcknowledgements(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := runPump(t, time.Second/64, 5*time.Second, 5*time.Second, -1, nil, nil)
		if len(e.frames) < 10 {
			t.Errorf("%d frames in 5 s", len(e.frames))
		}
	})
}

func TestPumpWaitsForABlockedNetwork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The network takes nothing for three seconds. Frames sent into it
		// meanwhile would all be shown late.
		p := newPump(Params{FPS: 30})
		start := time.Now()
		g := &scriptedGrabber{stillPicture: stillPicture{newNV12(4, 4)}, period: time.Second / 64, next: start, stop: start.Add(time.Hour)}
		e := &encoderPipe{p: p, start: start, delay: -1}
		p.sending.Store(true)
		time.AfterFunc(3*time.Second, func() { p.sending.Store(false); p.ack(0, 0); p.ack(0, 0) })
		ctx, cancel := context.WithTimeout(t.Context(), 3100*time.Millisecond)
		defer cancel()
		if err := p.run(ctx, g, e); err != nil {
			t.Fatal(err)
		}
		var during int
		for _, f := range e.frames {
			if f.at < 3*time.Second {
				during++
			}
		}
		if during != maxInFlight || len(e.frames) == during {
			t.Errorf("%d frames while blocked, %d after", during, len(e.frames)-during)
		}
	})
}

func TestPumpKeyframesOnRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := make(chan struct{}, 1)
		e, g := runPump(t, time.Second, 0, 3500*time.Millisecond, 10*time.Millisecond, want, func() {
			time.Sleep(2500 * time.Millisecond)
			// A viewer repeats its request until the keyframe arrives.
			for range 4 {
				select {
				case want <- struct{}{}:
				default:
				}
				time.Sleep(30 * time.Millisecond)
			}
		})
		if n := keys(e); n < 1 || n > 2 {
			t.Errorf("%d keyframes for one burst of requests: %v", n, e.frames)
		}
		for _, f := range e.frames {
			if f.tick&1 == 1 {
				if f.at > 2600*time.Millisecond {
					t.Errorf("the keyframe came at %v, requested at 2.5 s", f.at)
				}
				break
			}
		}
		if g.reads != 1 {
			t.Errorf("%d reads of a still desktop", g.reads)
		}
	})
}

func TestNV12(t *testing.T) {
	const w, h, stride = 64, 48, 64*4 + 32
	src := make([]byte, stride*h)
	fill := func(r image.Rectangle, b, g, rr byte) {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				copy(src[y*stride+x*4:], []byte{b, g, rr, 255})
			}
		}
	}
	// Known BT.709 limited range values.
	for _, c := range []struct {
		name      string
		b, g, r   byte
		y, cb, cr byte
	}{{"black", 0, 0, 0, 16, 128, 128}, {"white", 255, 255, 255, 235, 128, 128}, {"red", 0, 0, 255, 63, 102, 240},
		{"green", 0, 255, 0, 173, 42, 26}, {"blue", 255, 0, 0, 32, 240, 118}} {
		p := newNV12(w, h)
		fill(image.Rect(0, 0, w, h), c.b, c.g, c.r)
		p.convert(src, stride, image.Rect(0, 0, w, h))
		for _, v := range []struct{ got, want byte }{{p.pix[0], c.y}, {p.pix[w*h-1], c.y}, {p.pix[w*h], c.cb}, {p.pix[w*h+1], c.cr}, {p.pix[len(p.pix)-1], c.cr}} {
			if d := int(v.got) - int(v.want); d < -1 || d > 1 {
				t.Errorf("%s: got %d want %d", c.name, v.got, v.want)
			}
		}
	}
	// Converting only what changed gives the same picture as converting all.
	rnd := rand.New(rand.NewSource(1))
	part, whole := newNV12(w, h), newNV12(w, h)
	part.convert(src, stride, image.Rect(0, 0, w, h))
	for range 200 {
		x, y := rnd.Intn(w), rnd.Intn(h)
		r := image.Rect(x, y, x+1+rnd.Intn(w-x), y+1+rnd.Intn(h-y))
		fill(r, byte(rnd.Int()), byte(rnd.Int()), byte(rnd.Int()))
		part.convert(src, stride, r)
	}
	whole.convert(src, stride, image.Rect(0, 0, w, h))
	if !bytes.Equal(part.pix, whole.pix) {
		t.Error("partial conversion differs from a full one")
	}
}

func TestNV12InParallel(t *testing.T) {
	const w, h = 1366, 768
	src := make([]byte, w*h*4)
	rand.New(rand.NewSource(1)).Read(src)
	a, b := newNV12(w, h), newNV12(w, h)
	a.convert(src, w*4, image.Rect(0, 0, w, h))
	b.rows(bgra{src, w * 4, image.Rect(0, 0, w, h)}, image.Rect(0, 0, w, h))
	if !bytes.Equal(a.pix, b.pix) {
		t.Error("converting in bands differs")
	}
}

func BenchmarkNV12(b *testing.B) {
	const w, h = 1920, 1080
	src := make([]byte, w*h*4)
	p := newNV12(w, h)
	b.Run("bands", func(b *testing.B) {
		for b.Loop() {
			p.convert(src, w*4, image.Rect(0, 0, w, h))
		}
	})
	b.Run("one core", func(b *testing.B) {
		for b.Loop() {
			p.rows(bgra{src, w * 4, image.Rect(0, 0, w, h)}, image.Rect(0, 0, w, h))
		}
	})
}
