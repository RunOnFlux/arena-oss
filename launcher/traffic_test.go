//go:build linux

package launcher

import "testing"

func TestParseTraffic(t *testing.T) {
	sent, received := parseTraffic(`Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 900 9 0 0 0 0 0 0 900 9 0 0 0 0 0 0
  eth0:1000 10 0 0 0 0 0 0 250 5 0 0 0 0 0 0
  eth1: 5 1 0 0 0 0 0 0 7 1 0 0 0 0 0 0
`)
	if sent != 257 || received != 1005 {
		t.Errorf("sent %d received %d, want 257 and 1005", sent, received)
	}
	if s, r := parseTraffic("nothing"); s != 0 || r != 0 {
		t.Errorf("%d %d", s, r)
	}
}
