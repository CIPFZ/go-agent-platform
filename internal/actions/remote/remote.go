// Package remote implements the web remote desktop
// (docs/remote-desktop-design.md): a browser receives the desktop as a WebRTC
// video track and sends mouse and keyboard events back over data channels.
// Any number of people watch; one at a time has control of the desktop, and
// while someone does the input API is refused.
package remote

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"github.com/CIPFZ/go-agent-platform/internal/actions/clipboard"
	"github.com/CIPFZ/go-agent-platform/internal/actions/input"
	"github.com/CIPFZ/go-agent-platform/internal/actions/screen"
	"github.com/CIPFZ/go-agent-platform/internal/protocol"
)

// Page is the viewer served at /remote/.
//
//go:embed web/index.html
var Page []byte

// Limits of a session request.
const (
	DefaultFPS     = 30
	MinFPS         = 5
	MaxFPS         = 60
	MinBitrateKbps = 500
	MaxBitrateKbps = 50000
	// MaxHolder bounds the display name of the person using the desktop.
	MaxHolder = 64
)

// Timing of a session's life cycle.
const (
	connectTimeout    = 20 * time.Second
	iceDisconnected   = 5 * time.Second
	iceFailed         = 30 * time.Second
	iceKeepAlive      = 2 * time.Second
	releaseKeysWithin = 2 * time.Second
)

// playoutDelayURI is the header extension that bounds how long a browser may
// hold a frame back. With 0 to 0 Chrome shows frames as soon as they are
// decoded instead of pacing them for smoothness; the page's own hints only
// set the lower bound.
const playoutDelayURI = "http://www.webrtc.org/experiments/rtp-hdrext/playout-delay"

// Options configures a Manager.
type Options struct {
	// FFmpeg is the resolved ffmpeg executable; empty disables the service.
	FFmpeg string
	// UDPPort carries the WebRTC media and data of every session; 0 picks a
	// free port (tests).
	UDPPort int
	// TCPPort also offers the sessions over TCP, for viewers that UDP does
	// not reach; 0 does not.
	TCPPort int
	// IdleRelease ends a session with neither input nor foreground viewing
	// activity for this long; 0 never does.
	IdleRelease time.Duration
	Input       *input.Service
	Screen      *screen.Service
	// Clipboard lets the page follow the desktop's clipboard; nil turns
	// that off.
	Clipboard *clipboard.Service
	// Desktop reports whether the desktop is locked or showing an elevation
	// prompt, which this process can neither capture nor operate; nil means
	// it never is.
	Desktop func() Desktop
	// NativeCapture prefers capturing in this process over letting ffmpeg
	// capture.
	NativeCapture bool
	// Source overrides the ffmpeg pipeline (tests).
	Source Source
	// Audio overrides the capture of the desktop's sound (tests).
	Audio AudioSource
	// Secure shows and operates the lock screen; nil cannot.
	Secure SecureDesktop
	// VirtualDisplay adds a monitor while no display is active; nil never
	// does.
	VirtualDisplay VirtualDisplay
	// StateDir holds the marker of a virtual monitor this process added.
	StateDir string
	// Loopback also offers loopback addresses, for a viewer on this machine.
	Loopback bool
	Now      func() time.Time
	// OnInput is called after every input event that was applied.
	OnInput func()
	// OnEvent records session life cycle events for the audit log.
	OnEvent func(kind string, details map[string]string)
}

// Desktop is the state of the interactive desktop.
type Desktop struct {
	Locked bool
}

// MaxClipboardText is the longest clipboard text sent to the page inside a
// control message; longer text is fetched by the page from /v1/clipboard.
const MaxClipboardText = 32 << 10

// maxViewers bounds how many can watch at once.
const maxViewers = 10

// Manager owns the sessions, the stream they share and who has control.
type Manager struct {
	o   Options
	src Source
	aud AudioSource
	vd  vdisplayState

	initOnce sync.Once
	initErr  error
	api      *webrtc.API
	mux      *ice.MultiUDPMuxDefault
	tcpMux   *ice.TCPMuxDefault

	// controller is the session that operates the desktop, nil if none does.
	// It changes under mu.
	controller atomic.Pointer[session]
	audioErr   atomic.Pointer[string] // last logged

	mu       sync.Mutex
	sessions []*session // in the order they came
	st       *stream    // while there are sessions
	closed   bool
}

// New returns a Manager. Nothing is opened until the first session.
func New(o Options) *Manager {
	if o.Now == nil {
		o.Now = time.Now
	}
	src := o.Source
	if src == nil {
		src = newFFmpegSource(o.FFmpeg, o.NativeCapture)
	}
	aud := o.Audio
	if aud == nil {
		aud = newFFmpegAudio(o.FFmpeg)
	}
	m := &Manager{o: o, src: src, aud: aud}
	m.reclaimDisplay()
	if o.VirtualDisplay != nil && o.Screen != nil {
		// vm-agent usually starts at logon, with the real display on.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if displays, err := o.Screen.Displays(ctx); err == nil && len(displays) > 0 {
			m.rememberDisplay(displays[0])
		}
		cancel()
	}
	return m
}

// Available reports why sessions cannot be opened, or nil.
func (m *Manager) Available() error { return m.src.Available() }

func (m *Manager) init() error {
	m.initOnce.Do(func() {
		opts := []ice.UDPMuxFromPortOption{ice.UDPMuxFromPortWithNetworks(ice.NetworkTypeUDP4)}
		if m.o.Loopback {
			opts = append(opts, ice.UDPMuxFromPortWithLoopback())
		}
		mux, err := ice.NewMultiUDPMuxFromPort(m.o.UDPPort, opts...)
		if err != nil {
			m.initErr = protocol.Errorf(protocol.CodeIOFailed, "listen on UDP port %d for the remote desktop: %v", m.o.UDPPort, err)
			return
		}
		networks := []webrtc.NetworkType{webrtc.NetworkTypeUDP4}
		if m.o.TCPPort != 0 {
			if m.tcpMux, err = newTCPMux(m.o.TCPPort); err != nil {
				_ = mux.Close()
				m.initErr = protocol.Errorf(protocol.CodeIOFailed, "listen on TCP port %d for the remote desktop: %v", m.o.TCPPort, err)
				return
			}
			networks = append(networks, webrtc.NetworkTypeTCP4)
		}
		media := &webrtc.MediaEngine{}
		feedback := []webrtc.RTCPFeedback{{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}}
		// Browsers offer several H.264 profiles; whichever is agreed, the
		// stream is what the encoder produces and their decoders accept it.
		for i, profile := range []string{"42e01f", "42001f", "4d001f", "64001f", "640032"} {
			if err := media.RegisterCodec(webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
					SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile,
					RTCPFeedback: feedback},
				PayloadType: webrtc.PayloadType(102 + i),
			}, webrtc.RTPCodecTypeVideo); err != nil {
				m.initErr = err
				return
			}
		}
		if err := media.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
				SDPFmtpLine: "minptime=10;useinbandfec=1"},
			PayloadType: 111,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			m.initErr = err
			return
		}
		if err := media.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: playoutDelayURI}, webrtc.RTPCodecTypeVideo); err != nil {
			m.initErr = err
			return
		}
		registry := &interceptor.Registry{}
		if err := webrtc.RegisterDefaultInterceptors(media, registry); err != nil {
			m.initErr = err
			return
		}
		var se webrtc.SettingEngine
		se.SetICEUDPMux(mux)
		if m.tcpMux != nil {
			se.SetICETCPMux(m.tcpMux)
		}
		se.SetNetworkTypes(networks)
		// Browsers hide their addresses behind mDNS names; the connection is
		// made from their checks against this side's addresses instead.
		se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
		se.SetICETimeouts(iceDisconnected, iceFailed, iceKeepAlive)
		se.SetIncludeLoopbackCandidate(m.o.Loopback)
		m.mux = mux
		m.api = webrtc.NewAPI(webrtc.WithMediaEngine(media), webrtc.WithInterceptorRegistry(registry), webrtc.WithSettingEngine(se))
	})
	return m.initErr
}

// OpenRequest asks for the desktop.
type OpenRequest struct {
	SDP string
	// Holder names the person, shown to the others.
	Holder string
	// View only watches. Otherwise the session takes control, and is refused
	// while someone else has it.
	View bool
	// ClientID identifies a browser tab so its reconnect replaces its own
	// earlier session instead of being refused.
	ClientID    string
	FPS         int
	BitrateKbps int
	Display     int
	// RemoteAddr is the caller's address, for the session list and audit.
	RemoteAddr string
	// Host is the address the caller used for this machine, without port. It
	// is offered to the caller besides the machine's own addresses.
	Host string
}

// OpenResult answers an OpenRequest.
type OpenResult struct {
	SessionID     string        `json:"session_id"`
	SDP           string        `json:"sdp"`
	Display       protocol.Rect `json:"display"`
	Scale         float64       `json:"scale"`
	FPS           int           `json:"fps"`
	BitrateKbps   int           `json:"bitrate_kbps"`
	IdleReleaseMS int64         `json:"idle_release_ms"`
	// Mode is "control" or "view".
	Mode string `json:"mode"`
}

// Info describes a session for the list endpoint.
type Info struct {
	SessionID string `json:"session_id"`
	Holder    string `json:"holder"`
	// Mode is "control" for the one who operates the desktop, else "view".
	Mode        string     `json:"mode"`
	Remote      string     `json:"remote"`
	State       string     `json:"state"`
	StartedAt   time.Time  `json:"started_at"`
	LastInputAt *time.Time `json:"last_input_at"`
	FPS         int        `json:"fps"`
	BitrateKbps int        `json:"bitrate_kbps"`
	Capture     string     `json:"capture"`
	Encoder     string     `json:"encoder"`
	// Audio is true while the desktop's sound is being sent.
	Audio       bool   `json:"audio"`
	PacketsSent uint64 `json:"packets_sent"`
	FramesSent  uint64 `json:"frames_sent"`
	KeyEvents   uint64 `json:"key_events"`
	MouseEvents uint64 `json:"mouse_events"`
	// Client is what the viewer last reported about its decoder.
	Client map[string]any `json:"client,omitempty"`
}

// SecureAvailable reports whether the lock screen can be shown and operated.
func (m *Manager) SecureAvailable() bool { return m.o.Secure != nil && m.o.Secure.Available() }

func (m *Manager) locked() bool { return m.o.Desktop != nil && m.o.Desktop().Locked }

// secure reports whether the desktop is locked and the helper can show and
// operate it.
func (m *Manager) secure() bool { return m.locked() && m.SecureAvailable() }

// InUse returns the error given to the input API and to others who want
// control while someone has it, or nil when nobody does. Watching does not
// count.
func (m *Manager) InUse() error {
	if s := m.controller.Load(); s != nil {
		return inUse(s)
	}
	return nil
}

func inUse(s *session) *protocol.Error {
	return protocol.Errorf(protocol.CodeConflict, "%s has control of the desktop", s.holder).
		WithReason(protocol.ReasonRemoteInUse).WithDetail("holder", s.holder).WithDetail("since", time.Unix(0, s.taken.Load()).UTC().Format(time.RFC3339))
}

// take gives s control. While someone else has it, that takes force.
func (m *Manager) take(s *session, force bool) bool {
	m.mu.Lock()
	old := m.controller.Load()
	if s.ctx.Err() != nil || m.closed || old != nil && old != s && !force {
		m.mu.Unlock()
		if old != nil {
			s.send(map[string]any{"t": "refused", "holder": old.holder})
		}
		return false
	}
	s.mu.Lock()
	s.lastInput = m.o.Now()
	s.mu.Unlock()
	if old != s {
		s.taken.Store(m.o.Now().UnixNano())
	}
	m.controller.Store(s)
	m.mu.Unlock()
	if old == s {
		return true
	}
	details := map[string]string{"session_id": s.id, "holder": s.holder, "action": "take"}
	if old != nil {
		old.letGo()
		details["from"] = old.holder
	}
	m.event("remote_control", details)
	s.st.retune()
	m.announce()
	return true
}

// yield gives control back. Agents can operate the desktop again.
func (m *Manager) yield(s *session) {
	m.mu.Lock()
	had := m.controller.CompareAndSwap(s, nil)
	m.mu.Unlock()
	if !had {
		return
	}
	s.letGo()
	m.event("remote_control", map[string]string{"session_id": s.id, "holder": s.holder, "action": "yield"})
	m.announce()
}

// announce tells every page who has control and who is there.
func (m *Manager) announce() {
	m.mu.Lock()
	sessions, c := m.sessions, m.controller.Load()
	m.mu.Unlock()
	names := make([]string, len(sessions))
	for i, s := range sessions {
		names[i] = s.holder
	}
	holder := ""
	if c != nil {
		holder = c.holder
	}
	for _, s := range sessions {
		s.send(map[string]any{"t": "who", "controller": holder, "you": s == c, "viewers": names})
	}
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "rd-" + hex.EncodeToString(b[:])
}

// defaultBitrate scales with the picture: 8 Mbit/s at 2560x1600.
func defaultBitrate(r protocol.Rect) int {
	return min(max(r.W*r.H/512, 2000), 20000)
}

// Open starts a session from a browser's offer and returns the answer.
func (m *Manager) Open(ctx context.Context, r OpenRequest) (*OpenResult, error) {
	if err := m.Available(); err != nil {
		return nil, err
	}
	r.Holder = strings.TrimSpace(r.Holder)
	switch {
	case strings.TrimSpace(r.SDP) == "":
		return nil, protocol.Errorf(protocol.CodeInvalidRequest, "sdp is required")
	case r.Holder == "" || len(r.Holder) > MaxHolder:
		return nil, protocol.Errorf(protocol.CodeInvalidRequest, "holder must be 1 to %d bytes", MaxHolder)
	case r.FPS != 0 && (r.FPS < MinFPS || r.FPS > MaxFPS):
		return nil, protocol.Errorf(protocol.CodeInvalidRequest, "fps must be %d to %d", MinFPS, MaxFPS)
	case r.BitrateKbps != 0 && (r.BitrateKbps < MinBitrateKbps || r.BitrateKbps > MaxBitrateKbps):
		return nil, protocol.Errorf(protocol.CodeInvalidRequest, "bitrate_kbps must be %d to %d", MinBitrateKbps, MaxBitrateKbps)
	case r.Display != 0:
		return nil, protocol.Errorf(protocol.CodeInvalidRequest, "only the primary display (0) can be viewed")
	}
	displays, err := m.o.Screen.Displays(ctx)
	if err != nil {
		return nil, err
	}
	if len(displays) == 0 {
		return nil, protocol.Errorf(protocol.CodeNoDisplay, "no display")
	}
	display := displays[0]
	m.rememberDisplay(display)
	p := Params{FPS: r.FPS, BitrateKbps: r.BitrateKbps, Display: display.Bounds}
	if p.FPS == 0 {
		p.FPS = DefaultFPS
	}
	if p.BitrateKbps == 0 {
		p.BitrateKbps = defaultBitrate(display.Bounds)
	}

	vsize, vscale := m.virtualGeometry(display)

	// Control is taken before any slow work so two callers cannot both
	// proceed; a failed setup releases it.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, protocol.Errorf(protocol.CodeIOFailed, "vm-agent is shutting down")
	}
	var replaced *session
	for _, x := range m.sessions {
		if r.ClientID != "" && x.clientID == r.ClientID {
			replaced = x
		}
	}
	c := m.controller.Load()
	// A page that reconnects keeps the control it had.
	control := !r.View || c != nil && c == replaced
	switch {
	case control && c != nil && c != replaced:
		m.mu.Unlock()
		return nil, inUse(c)
	case replaced == nil && len(m.sessions) >= maxViewers:
		m.mu.Unlock()
		return nil, protocol.Errorf(protocol.CodeConflict, "%d people are watching already", maxViewers)
	}
	st, fresh := m.st, m.st == nil
	if fresh {
		st = newStream(m, p, vsize, vscale)
		m.st = st
	}
	s := newSession(m, st, r, p)
	m.sessions = append(m.sessions[:len(m.sessions):len(m.sessions)], s)
	if control {
		s.taken.Store(m.o.Now().UnixNano())
		if c != nil {
			s.taken.Store(c.taken.Load())
		}
		m.controller.Store(s)
	}
	m.mu.Unlock()
	if replaced != nil {
		replaced.close("replaced")
	}
	vdisplay := ""
	if fresh {
		// With no active display (a closed lid) a virtual monitor is added,
		// of the size and scale the desktop already has, so that capture can
		// use Desktop Duplication. It is removed when the last viewer goes.
		vdisplay = m.ensureDisplay(vsize, vscale)
	}

	answer, err := m.connect(ctx, s, r.SDP)
	if err != nil {
		s.close("setup_failed")
		return nil, err
	}
	mode := ModeView
	if control {
		mode = ModeControl
	}
	details := map[string]string{"session_id": s.id, "holder": s.holder, "remote": s.remote, "mode": mode}
	if vdisplay != "" {
		details["virtual_display"] = vdisplay
	}
	m.event("remote_open", details)
	go s.watch()
	return &OpenResult{SessionID: s.id, SDP: advertise(answer, r.Host), Display: st.display, Scale: display.Scale, FPS: p.FPS,
		BitrateKbps: p.BitrateKbps, IdleReleaseMS: m.o.IdleRelease.Milliseconds(), Mode: mode}, nil
}

func (m *Manager) connect(ctx context.Context, s *session, offer string) (string, error) {
	if err := m.init(); err != nil {
		return "", err
	}
	pc, err := m.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", protocol.Errorf(protocol.CodeIOFailed, "create the peer connection: %v", err)
	}
	s.pc = pc
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000}, "video", "vm-agent")
	if err != nil {
		return "", err
	}
	s.track = track
	sender, err := pc.AddTrack(track)
	if err != nil {
		return "", protocol.Errorf(protocol.CodeIOFailed, "add the video track: %v", err)
	}
	// Reading RTCP drives the interceptors (retransmissions, reports).
	go func() {
		for {
			pkts, _, err := sender.ReadRTCP()
			if err != nil {
				return
			}
			for _, pkt := range pkts {
				switch pkt.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					s.st.requestKeyframe()
				}
			}
		}
	}()
	// Sound is sent when the page asks for it and it can be captured.
	if strings.Contains(offer, "m=audio") && m.aud.Available() == nil {
		audio, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "vm-agent-audio")
		if err != nil {
			return "", err
		}
		audioSender, err := pc.AddTrack(audio)
		if err != nil {
			return "", protocol.Errorf(protocol.CodeIOFailed, "add the audio track: %v", err)
		}
		go func() {
			buf := make([]byte, 1500)
			for {
				if _, _, err := audioSender.Read(buf); err != nil {
					return
				}
			}
		}()
		s.audioTrack = audio
	}
	pc.OnDataChannel(s.onDataChannel)
	pc.OnConnectionStateChange(s.onConnectionState)
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", protocol.Errorf(protocol.CodeInvalidRequest, "sdp is not a usable offer: %v", err)
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", protocol.Errorf(protocol.CodeInvalidRequest, "sdp cannot be answered (it must offer H.264 video): %v", err)
	}
	for _, e := range sender.GetParameters().HeaderExtensions {
		if e.URI == playoutDelayURI {
			s.playoutDelayID = uint8(e.ID)
		}
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return "", protocol.Errorf(protocol.CodeIOFailed, "set the local description: %v", err)
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return pc.LocalDescription().SDP, nil
}

func (m *Manager) list() []*session {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions
}

// Sessions lists everyone who watches or operates the desktop.
func (m *Manager) Sessions() []Info {
	out := []Info{}
	for _, s := range m.list() {
		out = append(out, s.info())
	}
	return out
}

// Close ends the session with the given id.
func (m *Manager) Close(id string) error {
	for _, s := range m.list() {
		if s.id == id {
			s.close("released")
			return nil
		}
	}
	return protocol.Errorf(protocol.CodeNotFound, "no remote session %q", id)
}

// Shutdown ends the sessions and refuses new ones.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	for _, s := range m.list() {
		s.close("agent_shutdown")
	}
	m.releaseDisplay()
	if m.mux != nil {
		_ = m.mux.Close()
	}
	if m.tcpMux != nil {
		_ = m.tcpMux.Close()
	}
}

// UDPAddrs returns the addresses the media socket is bound to (tests).
func (m *Manager) UDPAddrs() []net.Addr {
	if m.mux == nil {
		return nil
	}
	return m.mux.GetListenAddresses()
}

// remove forgets a session. With the last one the stream ends.
func (m *Manager) remove(s *session) {
	s.st.leave(s)
	m.mu.Lock()
	m.controller.CompareAndSwap(s, nil)
	m.sessions = slices.DeleteFunc(slices.Clone(m.sessions), func(x *session) bool { return x == s })
	last := len(m.sessions) == 0
	if last {
		m.st = nil
	}
	m.mu.Unlock()
	if last {
		s.st.cancel()
		m.releaseDisplay()
		return
	}
	s.st.retune()
	m.announce()
}

func (m *Manager) event(kind string, details map[string]string) {
	if m.o.OnEvent != nil {
		m.o.OnEvent(kind, details)
	}
}

func logf(format string, args ...any) { log.Printf("vm-agent: remote: "+format, args...) }
