package netcode

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

// The cases both languages answer alike: sdk/web/test/netcode.test.mjs reads the same file.
type vectors struct {
	Ticker []struct {
		Name       string
		StepMs     float64
		MaxCatchUp int
		Calls      [][3]float64
	}
	Clock []struct {
		Name            string
		Keep            int
		Answers         [][3]float64
		RttMs, OffsetMs float64
	}
	Inputs struct {
		Add  int
		Acks [][2]json.RawMessage
	}
	Applied struct {
		Take [][2]any
		Last int64
	}
	Snapshots struct {
		Keep    int
		Add, At [][2]float64
	}
	History struct {
		KeepMs float64
		Add    [][2]float64
		Rewind [][2]*float64
	}
}

func load(t *testing.T) (v vectors) {
	t.Helper()
	b, err := os.ReadFile("testdata/vectors.json")
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mix(a, b, at float64) float64 { return a + (b-a)*at }

func TestTicker(t *testing.T) {
	for _, c := range load(t).Ticker {
		t.Run(c.Name, func(t *testing.T) {
			k := Ticker{StepMs: c.StepMs, MaxCatchUp: c.MaxCatchUp}
			for _, call := range c.Calls {
				if steps, skipped := k.Due(call[0]); float64(steps) != call[1] || float64(skipped) != call[2] {
					t.Errorf("at %v: %d steps, %d skipped, want %v", call[0], steps, skipped, call[1:])
				}
			}
		})
	}
	t.Run("run", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		k, n, start := Ticker{StepMs: 5}, 0, time.Now()
		k.Run(ctx, func(skipped int) {
			if n += 1 + skipped; n >= 20 {
				cancel()
			}
		})
		if took := time.Since(start); n < 20 || took < 95*time.Millisecond {
			t.Errorf("%d steps in %s", n, took)
		}
	})
}

func TestClockSync(t *testing.T) {
	if _, _, ok := (&ClockSync{}).Best(); ok {
		t.Error("an estimate from nothing")
	}
	for _, c := range load(t).Clock {
		s := ClockSync{Keep: c.Keep}
		for _, a := range c.Answers {
			s.Add(a[0], a[1], a[2])
		}
		if rtt, off, ok := s.Best(); !ok || rtt != c.RttMs || off != c.OffsetMs {
			t.Errorf("%s: %v, %v, want %v, %v", c.Name, rtt, off, c.RttMs, c.OffsetMs)
		}
	}
}

func TestInputAck(t *testing.T) {
	v := load(t)
	var in Inputs[string]
	for range v.Inputs.Add {
		in.Add("x")
	}
	for _, a := range v.Inputs.Acks {
		var seq int64
		var want []int64
		if json.Unmarshal(a[0], &seq) != nil || json.Unmarshal(a[1], &want) != nil {
			t.Fatal("bad vector")
		}
		in.Ack(seq)
		got := []int64{}
		for _, p := range in.Pending() {
			got = append(got, p.Seq)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("after ack %d: %v, want %v", seq, got, want)
		}
	}
	var ap Applied
	for _, c := range v.Applied.Take {
		if got := ap.Take(int64(c[0].(float64))); got != c[1].(bool) {
			t.Errorf("take %v: %v", c[0], got)
		}
	}
	if ap.Last() != v.Applied.Last {
		t.Errorf("last %d", ap.Last())
	}
}

func TestInterpolation(t *testing.T) {
	v := load(t).Snapshots
	s := Snapshots[float64]{Keep: v.Keep}
	if _, ok := s.At(0, mix); ok {
		t.Error("a state from nothing")
	}
	for _, a := range v.Add {
		s.Add(a[0], a[1])
	}
	for _, c := range v.At {
		if got, ok := s.At(c[0], mix); !ok || got != c[1] {
			t.Errorf("at %v: %v, want %v", c[0], got, c[1])
		}
	}
}

func TestRewind(t *testing.T) {
	v := load(t).History
	h := History[float64]{KeepMs: v.KeepMs}
	for _, a := range v.Add {
		h.Add(a[0], a[1])
	}
	for _, c := range v.Rewind {
		got, ok := h.Rewind(*c[0], mix)
		if ok != (c[1] != nil) || ok && got != *c[1] {
			t.Errorf("rewind to %v: %v, %v", *c[0], got, ok)
		}
	}
}
