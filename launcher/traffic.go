//go:build linux

package launcher

import (
	"os"
	"strconv"
	"strings"
)

// The columns of /proc/net/dev after an interface's name: the bytes received, and the bytes sent.
const (
	devReceived = 0
	devSent     = 8
)

// traffic is what the container's interfaces sent and received since it was made, but for loopback (arena plan P2.8
// container lending T36): the containers of a server share its line, and nothing else says which of them fills it.
func traffic() (sent, received uint64) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	return parseTraffic(string(b))
}

func parseTraffic(dev string) (sent, received uint64) {
	for _, l := range strings.Split(dev, "\n") {
		name, counts, ok := strings.Cut(l, ":")
		f := strings.Fields(counts)
		if !ok || strings.TrimSpace(name) == "lo" || len(f) <= devSent {
			continue
		}
		r, _ := strconv.ParseUint(f[devReceived], 10, 64)
		s, _ := strconv.ParseUint(f[devSent], 10, 64)
		sent, received = sent+s, received+r
	}
	return sent, received
}
