package remote

import (
	"net"
	"net/netip"
	"strings"

	"github.com/pion/ice/v4"
)

// tcpSendBuffer bounds what the system queues for a viewer connected over
// TCP. Little is queued so that a slow network is felt at once: writing then
// blocks, which holds up the encoder's output and makes the pump skip frames
// instead of adding delay. It covers 10 Mbit/s over a round trip of 100 ms.
const tcpSendBuffer = 128 << 10

// lowDelayListener sets up accepted connections for live video.
type lowDelayListener struct{ net.Listener }

func (l lowDelayListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if t, ok := c.(*net.TCPConn); ok {
		_ = t.SetNoDelay(true)
		_ = t.SetWriteBuffer(tcpSendBuffer)
	}
	return c, err
}

// newTCPMux carries sessions over TCP on one port, for networks that let no
// UDP through. No WriteBufferSize: pion would drop packets when it is full.
func newTCPMux(port int) (*ice.TCPMuxDefault, error) {
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{Port: port})
	if err != nil {
		return nil, err
	}
	return ice.NewTCPMuxDefault(ice.TCPMuxParams{Listener: lowDelayListener{l}, ReadBufferSize: 64}), nil
}

// advertise adds the address the viewer reached this machine at to the
// candidates of an answer. Behind address translation (a cloud machine's
// public address) this side only knows its private addresses, which the
// viewer cannot reach; the ports are the same on both.
func advertise(sdp, host string) string {
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Is4() || addr.IsLoopback() || addr.IsUnspecified() {
		return sdp
	}
	type key struct{ component, transport, port string }
	const prefix = "a=candidate:"
	var fields [][]string
	known := false
	lines := strings.SplitAfter(sdp, "\r\n")
	for _, line := range lines {
		// foundation component transport priority address port typ host ...
		f := strings.Fields(strings.TrimPrefix(line, prefix))
		if !strings.HasPrefix(line, prefix) || len(f) < 8 || f[7] != "host" {
			fields = append(fields, nil)
			continue
		}
		fields = append(fields, f)
		known = known || f[4] == addr.String()
	}
	if known {
		return sdp
	}
	var out strings.Builder
	added := map[key]bool{}
	for i, line := range lines {
		out.WriteString(line)
		f := fields[i]
		if f == nil || !strings.Contains(f[4], ".") || added[key{f[1], f[2], f[5]}] {
			continue
		}
		added[key{f[1], f[2], f[5]}] = true
		public := append([]string(nil), f...)
		public[0] += "9" // a foundation of its own
		public[4] = addr.String()
		out.WriteString(prefix + strings.Join(public, " ") + "\r\n")
	}
	return out.String()
}
