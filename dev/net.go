package dev

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"
)

const (
	firstGamePort = 7001 // the port of the guides' examples, so a server that does not read ARENA_PORTS may work too
	lastGamePort  = 7999
	dialWait      = 100 * time.Millisecond
)

// listenPage listens on this computer only, on both of its addresses, since some systems and browsers take ::1 for
// localhost first. When port is taken it answers another.
func listenPage(port int) ([]net.Listener, int, error) {
	six := false
	if l, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		six = true
		_ = l.Close()
	}
	try := func(port int) ([]net.Listener, int, error) {
		if port != 0 && answers(port) {
			return nil, 0, errors.New("taken")
		}
		four, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			return nil, 0, err
		}
		port = four.Addr().(*net.TCPAddr).Port
		if !six {
			return []net.Listener{four}, port, nil
		}
		both, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(port))
		if err != nil {
			_ = four.Close()
			return nil, 0, err
		}
		return []net.Listener{four, both}, port, nil
	}
	ls, got, err := try(port)
	for range 10 {
		if err == nil {
			break
		}
		ls, got, err = try(0) // the system's choice for one address may be taken on the other
	}
	if err != nil {
		return nil, 0, fmt.Errorf("no port of this computer can be listened on: %w", err)
	}
	return ls, got, nil
}

// answers is whether a program listens on the port already, on any address: some systems let a second one in beside it.
func answers(port int) bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), dialWait)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// free is whether the port can be served, on TCP and UDP.
func free(port int) bool {
	if answers(port) {
		return false
	}
	at := "127.0.0.1:" + strconv.Itoa(port)
	t, err := net.Listen("tcp4", at)
	if err != nil {
		return false
	}
	defer func() { _ = t.Close() }()
	u, err := net.ListenPacket("udp4", at)
	if err != nil {
		return false
	}
	_ = u.Close()
	return true
}

// gamePorts are n free ports for the game, 7001 and on where they are free.
func gamePorts(n int) ([]int, error) {
	var out []int
	for port := firstGamePort; port <= lastGamePort && len(out) < n; port++ {
		if free(port) {
			out = append(out, port)
		}
	}
	if len(out) < n {
		return nil, fmt.Errorf("the game needs %d ports, and only %d of %d to %d are free", n, len(out), firstGamePort, lastGamePort)
	}
	return out, nil
}
