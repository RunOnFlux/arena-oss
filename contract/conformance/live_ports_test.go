package conformance

import (
	"context"
	"net"
	"testing"

	"github.com/runonflux/arena-oss/framework/transport"
)

// TestLiveFrameworkPort (arena plan P2.2-transports D5, D9): a port the platform declares both, because players connect by
// WebTransport and WebSocket, passes on our framework, and fails on a server that answers over UDP alone.
func TestLiveFrameworkPort(t *testing.T) {
	l, err := transport.Listen(transport.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp.Close() }()
	for name, c := range map[string]struct {
		port     int
		protocol string
		lacks    int
	}{
		"framework": {l.Ports()[0], Both, 0}, "udp-only": {udp.LocalAddr().(*net.UDPAddr).Port, Both, 1},
		"udp-only-as-udp": {udp.LocalAddr().(*net.UDPAddr).Port, UDP, 0},
	} {
		live := &Live{GameHost: "127.0.0.1"}
		live.o.Ports = []Port{{Number: c.port, Protocol: c.protocol}}
		missing, detail, err := live.Listening(context.Background())
		if err != nil || len(missing) != c.lacks {
			t.Errorf("%s: %s %v, want %d missing", name, detail, err, c.lacks)
		}
	}
}
