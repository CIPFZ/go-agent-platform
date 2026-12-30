package remote

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"

	"github.com/CIPFZ/go-agent-platform/internal/actions/process"
	"github.com/CIPFZ/go-agent-platform/internal/protocol"
)

// Params describe the video stream of one session.
type Params struct {
	FPS         int
	BitrateKbps int
	// Display is the captured monitor in API coordinates.
	Display protocol.Rect
	// Keyframe is signalled when the viewer cannot continue without a
	// keyframe. A source that only sends them periodically ignores it.
	Keyframe <-chan struct{}
	// Interactive reports whether the viewer is operating the desktop at the
	// moment, when a source may raise the frame rate; nil means never.
	Interactive func() bool
	// BeforeInput is run right before every input that may change what the
	// desktop shows; a source can hook into it. It may be nil.
	BeforeInput *InputHook
	// tiles shows small changes over the video; nil if the viewers cannot.
	tiles *tileSender
	// departed: see pump.
	departed func(before, timestamp uint32) bool
}

// InputHook calls a function that can be set and removed at any time.
type InputHook struct{ f atomic.Pointer[func()] }

func (h *InputHook) set(f func()) {
	if h != nil {
		h.f.Store(&f)
	}
}

func (h *InputHook) clear() {
	if h != nil {
		h.f.Store(nil)
	}
}

func (h *InputHook) run() {
	if h != nil {
		if f := h.f.Load(); f != nil {
			(*f)()
		}
	}
}

// Status is what the source is currently doing.
type Status struct {
	// Capture is "native" (Desktop Duplication by this process), "dda"
	// (Desktop Duplication by ffmpeg) or "gdi".
	Capture string `json:"capture"`
	Encoder string `json:"encoder"`
}

// Source produces the RTP video stream of a session. Run blocks until ctx is
// done or the source cannot continue, calling emit for every packet (from one
// goroutine) and status whenever the pipeline changes.
type Source interface {
	Available() error
	Run(ctx context.Context, p Params, emit func(*rtp.Packet), status func(Status)) error
}

// candidate is one capture and encoder combination, in order of preference.
type candidate struct {
	name    string
	capture string
	encoder string
	// live candidates need a display the compositor is presenting to. Those
	// with grab find out by themselves instead of asking displayActive.
	live bool
	// needs are the ffmpeg encoder and filter names the candidate uses.
	needs []string
	args  func(p Params) []string
	env   func(env []string) []string
	// grab captures in this process; ffmpeg then only encodes what it is
	// given on its standard input.
	grab func(p Params) (grabber, error)
}

// Timing of the ffmpeg pipeline supervision.
const (
	firstPacketTimeout = 6 * time.Second
	stallTimeout       = 3 * time.Second
	candidateRetry     = time.Minute // doubles with every failure in a row, up to maxCandidateRetry
	maxCandidateRetry  = time.Hour
	displayCheckPeriod = 2 * time.Second
	maxSourceFailures  = 5
	// steadyRun is how long a pipeline has to run for its earlier failures
	// not to count any more.
	steadyRun = 30 * time.Second
)

// setback keeps a candidate that failed from being used for a while.
type setback struct {
	until time.Time
	wait  time.Duration
}

// ffmpegSource runs ffmpeg with the first working candidate and forwards the
// RTP packets it sends to a loopback socket.
type ffmpegSource struct {
	ffmpeg        string
	candidates    []candidate
	displayActive func() bool
	// displayOn keeps the display on while the source runs; nil leaves that
	// to the power settings.
	displayOn func() (release func())

	mu      sync.Mutex
	probed  bool
	support map[string]bool
	bad     map[string]setback
}

// NewSource is the source a Manager uses by default; it is exported for the
// capture benchmark (test/capturebench).
func NewSource(ffmpeg string, native bool) Source { return newFFmpegSource(ffmpeg, native) }

func newFFmpegSource(ffmpeg string, native bool) *ffmpegSource {
	s := &ffmpegSource{ffmpeg: ffmpeg, candidates: platformCandidates(), displayActive: platformDisplayActive, bad: map[string]setback{}}
	if native && len(s.candidates) > 0 {
		s.candidates = append(nativeCandidates(), s.candidates...)
		s.displayOn = keepDisplayOn
	}
	return s
}

func (s *ffmpegSource) Available() error {
	if len(s.candidates) == 0 {
		return protocol.Unsupported("the remote desktop is not supported on this platform")
	}
	if s.ffmpeg == "" {
		return protocol.Unsupported("the remote desktop needs ffmpeg, which was not found")
	}
	return nil
}

// probe asks ffmpeg once which encoders and filters it has, so candidates it
// cannot run are skipped without starting them.
func (s *ffmpegSource) probe(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probed {
		return
	}
	s.probed = true
	s.support = map[string]bool{}
	for _, arg := range []string{"-encoders", "-filters", "-devices"} {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(ctx, s.ffmpeg, "-hide_banner", arg)
		hideWindow(cmd)
		out, err := cmd.Output()
		cancel()
		if err != nil {
			// Unknown support: let every candidate try.
			s.support = nil
			return
		}
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) >= 2 {
				s.support[f[1]] = true
			}
		}
	}
}

func (s *ffmpegSource) usable(c candidate, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.bad[c.name]; ok && now.Before(b.until) {
		return false
	}
	if s.support != nil {
		for _, need := range c.needs {
			if !s.support[need] {
				return false
			}
		}
	}
	return true
}

// pick returns the preferred usable candidate for the display state: live
// candidates only while a display is active, and the others as fallback.
func (s *ffmpegSource) pick(active bool) *candidate {
	now := time.Now()
	for pass := 0; pass < 2; pass++ {
		for i := range s.candidates {
			c := &s.candidates[i]
			if c.live == (pass == 0) && (active || !c.live || c.grab != nil) && s.usable(*c, now) {
				return c
			}
		}
	}
	return nil
}

func (s *ffmpegSource) markBad(c *candidate) {
	s.mu.Lock()
	wait := min(max(2*s.bad[c.name].wait, candidateRetry), maxCandidateRetry)
	s.bad[c.name] = setback{time.Now().Add(wait), wait}
	s.mu.Unlock()
}

func (s *ffmpegSource) markGood(c *candidate) {
	s.mu.Lock()
	delete(s.bad, c.name)
	s.mu.Unlock()
}

// retryNative lets the candidates that capture in this process try again,
// because the display they may have failed on has changed.
func (s *ffmpegSource) retryNative() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.candidates {
		if c.grab != nil {
			delete(s.bad, c.name)
		}
	}
}

type outcome int

const (
	outcomeStopped  outcome = iota // ctx is done
	outcomeNoStart                 // no packet ever arrived
	outcomeFailed                  // ran, then exited or stalled
	outcomeSwitched                // another candidate suits the display better now
)

func (s *ffmpegSource) Run(ctx context.Context, p Params, emit func(*rtp.Packet), status func(Status)) error {
	if err := s.Available(); err != nil {
		return err
	}
	s.probe(ctx)
	if s.displayOn != nil {
		defer s.displayOn()()
	}
	failures := 0
	var lastErr error
	wasActive := true
	for ctx.Err() == nil {
		active := s.displayActive()
		if active && !wasActive {
			s.retryNative()
		}
		wasActive = active
		c := s.pick(active)
		if c == nil {
			if lastErr == nil {
				lastErr = errors.New("ffmpeg has no usable capture and H.264 encoder combination")
			}
			return protocol.Errorf(protocol.CodeIOFailed, "no working capture pipeline: %v", lastErr)
		}
		started := time.Now()
		out, err := s.runOne(ctx, c, active, p, emit, status)
		if out != outcomeNoStart && time.Since(started) > steadyRun {
			failures = 0
			s.markGood(c)
		}
		switch out {
		case outcomeStopped:
			return nil
		case outcomeSwitched:
			failures = 0
		case outcomeNoStart:
			log.Printf("vm-agent: remote: %s did not start: %v", c.name, err)
			lastErr = fmt.Errorf("%s: %w", c.name, err)
			s.markBad(c)
		case outcomeFailed:
			log.Printf("vm-agent: remote: %s stopped: %v", c.name, err)
			lastErr = fmt.Errorf("%s: %w", c.name, err)
			if failures++; failures >= maxSourceFailures && c.grab != nil {
				failures = 0
				s.markBad(c) // ffmpeg may be able to capture
			} else if failures >= maxSourceFailures {
				return protocol.Errorf(protocol.CodeIOFailed, "the capture pipeline keeps failing: %v", lastErr)
			}
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	return nil
}

// listenRTP binds an even loopback port for RTP and the next one for the
// RTCP that ffmpeg's RTP muxer sends alongside.
func listenRTP() (rtpConn, rtcpConn *net.UDPConn, err error) {
	loopback := net.IPv4(127, 0, 0, 1)
	for i := 0; i < 64; i++ {
		c, lerr := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback})
		if lerr != nil {
			return nil, nil, lerr
		}
		port := c.LocalAddr().(*net.UDPAddr).Port
		if port%2 == 0 && port < 65535 {
			if c2, lerr := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback, Port: port + 1}); lerr == nil {
				return c, c2, nil
			}
		}
		c.Close()
	}
	return nil, nil, errors.New("no free loopback port pair for RTP")
}

func (s *ffmpegSource) runOne(ctx context.Context, c *candidate, active bool, p Params, emit func(*rtp.Packet), status func(Status)) (outcome, error) {
	conn, rtcpConn, err := listenRTP()
	if err != nil {
		return outcomeNoStart, err
	}
	defer conn.Close()
	defer rtcpConn.Close()
	_ = conn.SetReadBuffer(4 << 20)
	port := conn.LocalAddr().(*net.UDPAddr).Port

	args := append([]string{"-hide_banner", "-loglevel", "error", "-nostdin"}, c.args(p)...)
	// Parameter sets travel with every keyframe so a viewer can start
	// decoding at any of them.
	args = append(args, "-bsf:v", H264Filters, "-f", "rtp", "rtp://127.0.0.1:"+strconv.Itoa(port)+"?pkt_size=1200")
	cmd := exec.Command(s.ffmpeg, args...)
	var feed *feeder
	if c.grab != nil {
		if feed, err = newFeeder(c, p, cmd); err != nil {
			return outcomeNoStart, err
		}
		defer feed.stop()
	}
	cmd.Env = os.Environ()
	if c.env != nil {
		cmd.Env = c.env(cmd.Env)
	}
	stderr := &tail{max: 4 << 10}
	cmd.Stderr = stderr
	tree, err := process.StartTree(cmd)
	if err != nil {
		return outcomeNoStart, err
	}
	exited := make(chan error, 1)
	go func() { exited <- tree.Wait() }()
	var fed <-chan error
	if feed != nil {
		fed = feed.start()
	}
	stop := func() {
		_ = tree.Kill()
		<-exited
	}

	// The display state is sampled off the packet path: the check blocks for
	// several compositor intervals.
	var mismatch atomic.Bool
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go func() {
		if c.grab != nil {
			return
		}
		t := time.NewTicker(displayCheckPeriod)
		defer t.Stop()
		differ := 0
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-t.C:
				// A display that came back deserves another try with the
				// candidates that failed without it.
				if now := s.displayActive(); now && !active || s.pick(now) != c {
					if differ++; differ >= 2 {
						mismatch.Store(true)
					}
				} else {
					differ = 0
				}
			}
		}
	}()

	started := time.Now()
	var first, last time.Time
	buf := make([]byte, 2048)
	size := 0 // of the current frame
	for {
		select {
		case <-ctx.Done():
			stop()
			return outcomeStopped, nil
		case werr := <-exited:
			err := fmt.Errorf("ffmpeg exited: %s", firstLine(stderr.String(), werr))
			if first.IsZero() {
				return outcomeNoStart, err
			}
			return outcomeFailed, err
		case err := <-fed:
			// The encoder going away also ends the feed; its own exit says
			// more about why.
			select {
			case werr := <-exited:
				err = fmt.Errorf("ffmpeg exited: %s", firstLine(stderr.String(), werr))
			case <-time.After(200 * time.Millisecond):
				stop()
			}
			if first.IsZero() || errors.Is(err, errNotComposed) {
				return outcomeNoStart, err
			}
			return outcomeFailed, err
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, rerr := conn.Read(buf)
		now := time.Now()
		if rerr == nil && n > 12 {
			pkt := &rtp.Packet{}
			if pkt.Unmarshal(append([]byte(nil), buf[:n]...)) == nil {
				if first.IsZero() {
					first = now
					status(Status{Capture: c.capture, Encoder: c.encoder})
				}
				last = now
				if feed == nil {
					emit(pkt)
				} else {
					// The frame counts as done once the network took it, so
					// that a slow one slows the pump down.
					feed.pump.sending.Store(true)
					emit(pkt)
					feed.pump.sending.Store(false)
					size += len(pkt.Payload)
					if pkt.Marker {
						feed.pump.ack(pkt.Timestamp, size) // as emit renumbered it
						size = 0
					}
				}
			}
		} else if rerr != nil {
			var nerr net.Error
			if !errors.As(rerr, &nerr) || !nerr.Timeout() {
				stop()
				return outcomeFailed, rerr
			}
		}
		switch {
		case first.IsZero() && now.Sub(started) > firstPacketTimeout:
			stop()
			return outcomeNoStart, fmt.Errorf("no video within %s: %s", firstPacketTimeout, firstLine(stderr.String(), nil))
		case !first.IsZero() && now.Sub(last) > stallTimeout && (feed == nil || feed.pump.stalled(stallTimeout)):
			stop()
			return outcomeFailed, fmt.Errorf("video stalled for %s: %s", stallTimeout, firstLine(stderr.String(), nil))
		case !first.IsZero() && mismatch.Load():
			stop()
			return outcomeSwitched, nil
		}
	}
}

// tail keeps the last max bytes written to it.
type tail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func firstLine(msg string, err error) string {
	for _, line := range strings.Split(msg, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	if err != nil {
		return err.Error()
	}
	return "no diagnostic output"
}
