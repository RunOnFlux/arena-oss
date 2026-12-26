package match

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestRate(t *testing.T) {
	r := Rate{PerSecond: 5, Burst: 3}
	took := 0
	for at := 0.0; at < 10_000; at += 20 { // 50 a second for 10 s
		if r.Allow(at) {
			took++
		}
	}
	if took != 52 { // 5 a second, and the burst's two more
		t.Errorf("%d shots in 10 s", took)
	}
	if r = (Rate{PerSecond: 5}); !r.Allow(0) || !r.Allow(0) || !r.Allow(0) || !r.Allow(0) || r.Allow(0) {
		t.Error("the default burst is not 4 of 5 a second")
	}
	if r.Allow(100) || !r.Allow(200) {
		t.Error("the next is not 200 ms later")
	}
	if new(Rate).Allow(0) {
		t.Error("a rate of 0 allowed one")
	}

	// An honest player at the full rate, each shot up to 200 ms late.
	dice := rand.New(rand.NewPCG(1, 1)) //nolint:gosec // a test's dice
	r = Rate{PerSecond: 5}
	for i, last := 0, 0.0; i < 10_000; i++ {
		last = max(last, float64(i)*200+dice.Float64()*200)
		if !r.Allow(last) {
			t.Fatalf("shot %d was refused", i)
		}
	}
}

const speed = 30.0 // units a second

// walk has a client at times its allowed speed send a place every 50 ms for a minute, each held back by delay(sent), in
// order. It answers how far the server let it come and how often it was corrected.
func walk(m *Mover, times float64, delay func(sent float64) float64) (far float64, corrected int) {
	m.Place(0, Point{})
	arrives := 0.0
	for sent := 50.0; sent <= 60_000; sent += 50 {
		arrives = max(arrives, sent+delay(sent))
		if _, ok := m.Move(arrives, Point{X: speed * times * sent / 1000}); !ok {
			corrected++
		}
	}
	return m.At().X, corrected
}

func TestMoverHonest(t *testing.T) {
	dice := rand.New(rand.NewPCG(1, 1)) //nolint:gosec // a test's dice
	for name, delay := range map[string]func(float64) float64{
		"no delay":                    func(float64) float64 { return 0 },
		"up to 200 ms, unevenly":      func(float64) float64 { return dice.Float64() * 200 },
		"0 or 200 ms":                 func(float64) float64 { return float64(dice.IntN(2)) * 200 },
		"a second's silence every 10": func(sent float64) float64 { return max(0, 1000-math.Mod(sent, 10_000)) },
		"3 s of silence, and 0 to 200 ms": func(sent float64) float64 {
			return max(dice.Float64()*200, 3000-math.Mod(sent, 20_000))
		},
	} {
		if far, corrected := walk(&Mover{Speed: speed}, 1, delay); corrected > 0 || math.Abs(far-60*speed) > 1e-6 {
			t.Errorf("%s: corrected %d times, and came %v", name, corrected, far)
		}
	}
}

func TestMoverHeld(t *testing.T) {
	most := 60*speed + speed*defaultLagMs/1000
	for _, times := range []float64{1.1, 2, 100} {
		if far, corrected := walk(&Mover{Speed: speed}, times, func(float64) float64 { return 0 }); far > most+1e-6 || corrected == 0 {
			t.Errorf("at %v times the speed: came %v in a minute, more than %v; corrected %d times", times, far, most, corrected)
		}
	}

	// Standing still, or silence, saves up no more than the time that passed, and it does not last.
	m := Mover{Speed: speed}
	m.Place(0, Point{})
	for at := 50.0; at <= 10_000; at += 50 {
		m.Move(at, Point{})
	}
	if p, ok := m.Move(10_000, Point{X: 100}); ok || math.Abs(p.X-speed*0.3) > 1e-6 { // the lag's, and the last gap's
		t.Errorf("after standing still: %+v, %v", p, ok)
	}

	// The farthest place is on the way there, in every direction.
	m = Mover{Speed: speed, LagMs: 1}
	m.Place(0, Point{1, 2, 3})
	if p, ok := m.Move(999, Point{X: 1 + 100, Y: 2 + 200, Z: 3 + 200}); ok || math.Abs(p.X-11) > 1e-6 || math.Abs(p.Y-22) > 1e-6 || math.Abs(p.Z-23) > 1e-6 {
		t.Errorf("held at %+v, %v", p, ok)
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), math.MaxFloat64} {
		if p, ok := m.Move(999, Point{X: bad}); ok || !finite(p) || p != m.At() {
			t.Errorf("a place of %v: %+v, %v", bad, p, ok)
		}
	}
	if p, ok := new(Mover).Move(5, Point{X: 9}); !ok || p.X != 9 {
		t.Errorf("the first place: %+v, %v", p, ok)
	}
}
