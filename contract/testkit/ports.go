package testkit

import (
	"math/rand/v2"
	"net"
	"strconv"
	"testing"
)

// Test ports come from below every common ephemeral range (Linux 32768–60999, macOS and Windows 49152–65535). A port
// found with ":0" is an ephemeral one, which any outgoing connection on the machine may take between the test closing
// it and the game binding it; one from here is only ever taken by another test picking at random.
const (
	firstTestPort = 20000
	lastTestPort  = 32767
	portTries     = 100
)

// FreePort returns a port that is free for both TCP and UDP on every interface, as a game binds its ports.
func FreePort(tb testing.TB) int {
	tb.Helper()
	for range portTries {
		p := firstTestPort + rand.IntN(lastTestPort-firstTestPort+1)
		addr := net.JoinHostPort("", strconv.Itoa(p))
		tl, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		ul, err := net.ListenPacket("udp", addr)
		_ = tl.Close()
		if err != nil {
			continue
		}
		_ = ul.Close()
		return p
	}
	tb.Fatalf("testkit: no free port in %d–%d after %d tries", firstTestPort, lastTestPort, portTries)
	return 0
}
