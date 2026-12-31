package transport

import (
	"errors"
	"net"
	"testing"
)

// A port the system chose on TCP may be another program's on UDP: bind asks for another, but only where the caller named none.
func TestTransportPortTakenOnUDP(t *testing.T) {
	taken := errors.New("address already in use")
	tries, free := 0, 3
	listenUDP = func(network, addr string) (net.PacketConn, error) {
		if tries++; tries < free {
			return nil, taken
		}
		return net.ListenPacket(network, addr)
	}
	t.Cleanup(func() { listenUDP = net.ListenPacket })

	tcp, udp, err := bind(0)
	if err != nil {
		t.Fatalf("after %d tries: %v", tries, err)
	}
	port := tcp.Addr().(*net.TCPAddr).Port
	if got := udp.LocalAddr().(*net.UDPAddr).Port; got != port || tries != free {
		t.Errorf("TCP %d, UDP %d, after %d tries", port, got, tries)
	}
	_, _ = tcp.Close(), udp.Close()

	tries, free = 0, 2
	if _, _, err := bind(port); !errors.Is(err, taken) || tries != 1 {
		t.Errorf("a port that was asked for: %v after %d tries", err, tries)
	}
	tries, free = 0, bindTries+1
	if _, _, err := bind(0); !errors.Is(err, taken) || tries != bindTries {
		t.Errorf("no port is free: %v after %d tries", err, tries)
	}
}
