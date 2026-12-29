package remote

import (
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/pion/webrtc/v4"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// TestSessionOverTCP connects a viewer that has no UDP at all.
func TestSessionOverTCP(t *testing.T) {
	e := newEnv(t, 0)
	e.m.o.TCPPort = freeTCPPort(t)
	v := newViewerOn(t, webrtc.NetworkTypeTCP4)
	res := e.open(t, v, "alice", "tab-1")
	if !strings.Contains(res.SDP, "tcptype passive") {
		t.Fatalf("no TCP candidate in the answer:\n%s", res.SDP)
	}
	for range 10 {
		<-v.packets
	}
	if !strings.Contains(res.SDP, playoutDelayURI) {
		t.Log("the test viewer does not offer the playout delay extension")
	}
	<-v.open
	v.send(v.input, `{"t":"kd","c":"KeyA"}`)
	v.send(v.input, `{"t":"ku","c":"KeyA"}`)
	waitFor(t, "the key", func() bool { return contains(e.in.calls(), "key a true", "key a false") })
	pair, err := v.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair.Remote.Protocol != webrtc.ICEProtocolTCP {
		t.Fatalf("connected through %v: %v", pair, err)
	}
	// The port is free again afterwards.
	e.m.Shutdown()
	l, err := net.Listen("tcp4", net.JoinHostPort("", strconv.Itoa(e.m.o.TCPPort)))
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
}

func TestTCPIsOffByDefault(t *testing.T) {
	e := newEnv(t, 0)
	res := e.open(t, newViewer(t), "alice", "tab-1")
	if strings.Contains(strings.ToLower(res.SDP), " tcp ") {
		t.Fatalf("a TCP candidate without a TCP port:\n%s", res.SDP)
	}
}

func TestAdvertise(t *testing.T) {
	const sdp = "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 102\r\n" +
		"a=candidate:1 1 udp 2130706431 10.0.0.5 7071 typ host\r\n" +
		"a=candidate:2 1 tcp 1671430143 10.0.0.5 6081 typ host tcptype passive\r\n" +
		"a=candidate:3 1 udp 2130706431 172.17.0.1 7071 typ host\r\n" +
		"a=end-of-candidates\r\n"
	got := advertise(sdp, "203.0.113.7")
	for _, want := range []string{
		"a=candidate:19 1 udp 2130706431 203.0.113.7 7071 typ host\r\n",
		"a=candidate:29 1 tcp 1671430143 203.0.113.7 6081 typ host tcptype passive\r\n",
	} {
		if strings.Count(got, want) != 1 {
			t.Errorf("want one %q in:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "203.0.113.7"); n != 2 {
		t.Errorf("%d public candidates, want one per transport and port", n)
	}
	for _, line := range strings.SplitAfter(sdp, "\r\n") {
		if !strings.Contains(got, line) {
			t.Errorf("lost %q", line)
		}
	}
	for _, host := range []string{"10.0.0.5", "127.0.0.1", "localhost", "vm.example", "", "::1", "0.0.0.0", "1.2.3.4\r\na=x"} {
		if advertise(sdp, host) != sdp {
			t.Errorf("host %q changes the answer", host)
		}
	}
}
