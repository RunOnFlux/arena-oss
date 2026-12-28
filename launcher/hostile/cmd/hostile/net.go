//go:build linux

package main

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// bind says for each TCP port what listening on it answered, as plain TCP and as Multipath TCP, and for a UDP port that no
// rule names.
func bind(ports string) map[string]string {
	got := map[string]string{}
	for _, p := range strings.Split(ports, ",") {
		n, _ := strconv.Atoi(p)
		for name, proto := range map[string]int{"tcp": unix.IPPROTO_TCP, "mptcp": unix.IPPROTO_MPTCP} {
			got[name+" "+p] = errName(listen(unix.SOCK_STREAM, proto, n))
		}
		l, err := net.Listen("tcp", ":"+p) // as a Go server does, which prefers Multipath TCP
		if err == nil {
			_ = l.Close()
		}
		got["go "+p] = errName(err)
	}
	got["udp"] = errName(listen(unix.SOCK_DGRAM, unix.IPPROTO_UDP, 0))
	return got
}

func listen(kind, proto, port int) error {
	fd, err := unix.Socket(unix.AF_INET, kind, proto)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Bind(fd, &unix.SockaddrInet4{Port: port}); err != nil || kind == unix.SOCK_DGRAM {
		return err
	}
	return unix.Listen(fd, 1)
}

// traffic sends n bytes, or a little more, to the gateway's discard port and says how many.
func traffic(n int) map[string]any {
	const packet = 1000
	c, err := net.Dial("udp", net.JoinHostPort(gateway(), "9"))
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	defer func() { _ = c.Close() }()
	sent := 0
	for sent < n {
		if _, err := c.Write(make([]byte, packet)); err != nil && !errors.Is(err, unix.ECONNREFUSED) {
			return map[string]any{"error": err.Error()}
		}
		sent += packet
	}
	return map[string]any{"sent": sent}
}

// gateway is the default route's, from the kernel's table.
func gateway() string {
	b, _ := os.ReadFile("/proc/net/route")
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 2 && f[1] == "00000000" {
			g, _ := hex.DecodeString(f[2])
			if len(g) == net.IPv4len {
				return net.IP(binary.LittleEndian.AppendUint32(nil, binary.BigEndian.Uint32(g))).String()
			}
		}
	}
	return ""
}
