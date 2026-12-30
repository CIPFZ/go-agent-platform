package remote

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"

	"github.com/CIPFZ/go-agent-platform/internal/protocol"
)

// blinkGrabber changes a square of its picture every period while active.
type blinkGrabber struct {
	stillPicture
	period time.Duration
	active time.Duration
	start  time.Time
	n      int
}

func (g *blinkGrabber) Close() {}
func (g *blinkGrabber) Next(timeout time.Duration) (bool, error) {
	if g.start.IsZero() {
		g.start = time.Now()
	}
	at := time.Duration(g.n) * g.period
	if at > g.active || time.Until(g.start.Add(at)) > timeout {
		time.Sleep(timeout)
		return false, nil
	}
	time.Sleep(time.Until(g.start.Add(at)))
	g.n++
	for y := 40; y < 200; y++ {
		for x := 40; x < 200; x++ {
			g.pic.pix[y*g.pic.w+x] = byte(16 + (x*y+g.n*37)%200)
		}
	}
	return true, nil
}

// isIDR reports whether an H.264 RTP payload starts or carries an IDR slice.
func isIDR(payload []byte) bool {
	switch payload[0] & 31 {
	case 5:
		return true
	case 24: // STAP-A
		for b := payload[1:]; len(b) > 2; {
			n := int(b[0])<<8 | int(b[1])
			if b[2]&31 == 5 {
				return true
			}
			b = b[min(2+n, len(b)):]
		}
	case 28: // FU-A
		return payload[1]&0x9f == 0x85
	}
	return false
}

func withX264(t *testing.T, g grabber) (string, candidate) {
	t.Helper()
	ffmpeg := os.Getenv("FFMPEG")
	if ffmpeg == "" {
		ffmpeg, _ = exec.LookPath("ffmpeg")
	}
	if out, err := exec.Command(ffmpeg, "-hide_banner", "-encoders").Output(); err != nil || !strings.Contains(string(out), "libx264") {
		t.Skip("needs an ffmpeg with libx264; set FFMPEG")
	}
	c := nativeCandidates()[0]
	c.grab = func(Params) (grabber, error) { return g, nil }
	return ffmpeg, c
}

// noiseGrabber changes its whole picture for every frame.
type noiseGrabber struct {
	stillPicture
	rnd *rand.Rand
}

func (g *noiseGrabber) Close() {}
func (g *noiseGrabber) Next(time.Duration) (bool, error) {
	g.rnd.Read(g.pic.pix)
	return true, nil
}

// TestNativePipelineUsesItsBitrate guards the picture's quality: an encoder
// that takes the timestamp resolution for the frame rate gives each frame a
// sixtieth of its share.
func TestNativePipelineUsesItsBitrate(t *testing.T) {
	ffmpeg, c := withX264(t, &noiseGrabber{stillPicture: stillPicture{newNV12(1280, 720)}, rnd: rand.New(rand.NewSource(1))})
	s := &ffmpegSource{ffmpeg: ffmpeg, displayActive: func() bool { return true }, bad: map[string]setback{}}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	size := 0
	var first, last time.Time
	if out, err := s.runOne(ctx, &c, true, Params{FPS: 30, BitrateKbps: 4000}, func(p *rtp.Packet) {
		if last = time.Now(); first.IsZero() {
			first = last
		}
		size += len(p.Payload)
	}, func(Status) {}); out != outcomeStopped || err != nil {
		t.Fatalf("outcome %v: %v", out, err)
	}
	if kbps := float64(size) * 8 / 1000 / last.Sub(first).Seconds(); kbps < 2000 || kbps > 6000 {
		t.Errorf("%.0f kbit/s for a picture that needs all of 4000", kbps)
	}
}

// TestNativePipeline runs the real encoder on a synthetic desktop: every
// frame has to come out at once, although on a still desktop no other
// follows, and a keyframe has to come when it is asked for.
func TestNativePipeline(t *testing.T) {
	const period = 250 * time.Millisecond // slower than the frame rate: each change is a lone frame
	g := &blinkGrabber{stillPicture: stillPicture{newNV12(1280, 720)}, period: period, active: 2 * time.Second}
	ffmpeg, c := withX264(t, g)
	want := make(chan struct{}, 1)
	s := &ffmpegSource{ffmpeg: ffmpeg, displayActive: func() bool { return true }, bad: map[string]setback{}}
	type frame struct {
		at  time.Time
		key bool
		ts  uint32
	}
	var mu sync.Mutex
	var frames []frame
	key := false
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var asked time.Time
	time.AfterFunc(3500*time.Millisecond, func() { mu.Lock(); asked = time.Now(); mu.Unlock(); want <- struct{}{} })
	out, err := s.runOne(ctx, &c, true, Params{FPS: 30, BitrateKbps: 4000, Display: protocol.Rect{W: 1280, H: 720}, Keyframe: want}, func(p *rtp.Packet) {
		key = key || isIDR(p.Payload)
		if p.Marker {
			mu.Lock()
			frames = append(frames, frame{time.Now(), key, p.Timestamp})
			mu.Unlock()
			key = false
		}
	}, func(Status) {})
	if out != outcomeStopped || err != nil {
		t.Fatalf("outcome %v: %v", out, err)
	}
	if len(frames) < 9 || !frames[0].key {
		t.Fatalf("%d frames, first is a keyframe: %v", len(frames), len(frames) > 0 && frames[0].key)
	}
	// The first frame is repeated 100 ms later; a longer gap means that it
	// was lost and the repeat taken for it.
	if gap := time.Duration(frames[1].ts-frames[0].ts) * time.Second / 90000; gap > 130*time.Millisecond {
		t.Errorf("the first frame is missing: %v to the next", gap)
	}
	var late []time.Duration
	for i := 1; i <= 8; i++ {
		at := g.start.Add(time.Duration(i) * period)
		for _, f := range frames {
			if f.at.After(at) {
				if d := f.at.Sub(at); d > 100*time.Millisecond {
					late = append(late, d)
				}
				break
			}
		}
	}
	if len(late) > 2 {
		t.Errorf("frames are held back: %v", late)
	}
	answered := false
	for i, f := range frames[1:] {
		if f.key && f.at.Before(asked) {
			t.Errorf("frame %d is a keyframe nobody asked for", i+1)
		}
		if f.key && f.at.After(asked) && f.at.Sub(asked) < 300*time.Millisecond {
			answered = true
		}
	}
	if !answered {
		t.Error("the requested keyframe did not come")
	}
	// Timestamps are capture times on the 90 kHz clock.
	last := frames[len(frames)-1]
	got := time.Duration(last.ts-frames[0].ts) * time.Second / 90000
	if d := got - last.at.Sub(frames[0].at); d < -150*time.Millisecond || d > 150*time.Millisecond {
		t.Errorf("timestamps span %v, arrivals %v", got, last.at.Sub(frames[0].at))
	}
}

// brokenGrabber works for a few pictures and then fails.
type brokenGrabber struct {
	blinkGrabber
	left int
}

func (g *brokenGrabber) Next(timeout time.Duration) (bool, error) {
	if g.left--; g.left < 0 {
		return false, errors.New("broken")
	}
	return g.blinkGrabber.Next(timeout)
}

// TestFallsBackToFFmpegCapture covers a machine this process cannot capture:
// the session goes on with ffmpeg's capture, without being interrupted by
// further attempts all the time.
func TestFallsBackToFFmpegCapture(t *testing.T) {
	for _, tc := range []struct {
		name     string
		grab     func(Params) (grabber, error)
		attempts int32
		run      time.Duration
	}{
		{"cannot start", func(Params) (grabber, error) { return nil, errors.New("no duplication") }, 1, 9 * time.Second},
		{"keeps failing", func(Params) (grabber, error) {
			return &brokenGrabber{blinkGrabber{stillPicture: stillPicture{newNV12(320, 240)}, period: 50 * time.Millisecond, active: time.Hour}, 20}, nil
		}, maxSourceFailures, 15 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ffmpeg, native := withX264(t, nil)
			var attempts atomic.Int32
			native.grab = func(p Params) (grabber, error) { attempts.Add(1); return tc.grab(p) }
			other := candidate{name: "test+libx264", capture: "gdi", encoder: "libx264", args: func(p Params) []string {
				return []string{"-re", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=30", "-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p"}
			}}
			s := &ffmpegSource{ffmpeg: ffmpeg, candidates: []candidate{native, other}, displayActive: func() bool { return true }, bad: map[string]setback{}}
			ctx, cancel := context.WithTimeout(context.Background(), tc.run)
			defer cancel()
			fallback := 0
			err := s.Run(ctx, Params{FPS: 30, BitrateKbps: 1000, Display: protocol.Rect{W: 320, H: 240}}, func(*rtp.Packet) {}, func(st Status) {
				if st.Capture == "gdi" {
					fallback++
				}
			})
			if err != nil || fallback != 1 || attempts.Load() != tc.attempts {
				t.Errorf("error %v, the fallback started %d times, native was tried %d times", err, fallback, attempts.Load())
			}
		})
	}
}

func TestCandidateRetryBacksOff(t *testing.T) {
	c := &candidate{name: "x"}
	s := &ffmpegSource{bad: map[string]setback{}}
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		s.markBad(c)
		if got := s.bad["x"].wait; got != want {
			t.Errorf("waits %v, want %v", got, want)
		}
	}
	for range 10 {
		s.markBad(c)
	}
	if got := s.bad["x"].wait; got != maxCandidateRetry {
		t.Errorf("waits %v at most", got)
	}
	if s.markGood(c); !s.usable(*c, time.Now()) {
		t.Error("still held back")
	}
}
