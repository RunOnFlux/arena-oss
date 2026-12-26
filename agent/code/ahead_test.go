package code

import (
	"context"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// TestAhead (arena plan P2.8 quick start D4): the next version is in the cache before the slot is given it, beside the
// one that runs, and the slot never waits for it.
func TestAhead(t *testing.T) {
	// first is a slot running one version, a match on it, and another version in the store.
	first := func(t *testing.T, bytes int) (h *harness, st *store, sha1, sha2 string, sc2 *natsapi.SlotCode) {
		t.Helper()
		st = newStore(t)
		b1, one := makeBundle(t, []byte("one"))
		b2, two := makeBundle(t, randomBytes(t, bytes))
		st.put(b1)
		st.put(b2)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		h = start(t, st, "")
		go h.launcher(ctx, launcherapi.StateRunning)
		h.m.Configure(slotCode(one, b1))
		h.wait(one, natsapi.CodeState_STATE_RUNNING)
		h.idle.Store(false)
		return h, st, one, two, slotCode(two, b2)
	}
	cached := func(h *harness, sha string) bool { return contains(h.m.State().GetCached(), sha) }
	until := func(t *testing.T, what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("no " + what)
			}
		}
	}

	t.Run("cached-before-the-change", func(t *testing.T) {
		t.Parallel()
		h, st, one, two, sc2 := first(t, 100<<10)
		h.m.Ahead(&natsapi.CodeAhead{Code: sc2})
		until(t, "version in the cache", func() bool { return cached(h, two) })
		if s := h.m.State(); s.GetSha256() != one || s.GetState() != natsapi.CodeState_STATE_RUNNING || s.GetRunning() != one || h.held.Load() {
			t.Fatalf("the slot's own version: %v, held %v", s, h.held.Load())
		}
		gets := st.gets.Load()
		h.idle.Store(true)
		h.m.Configure(sc2)
		h.m.Ahead(nil)
		h.wait(two, natsapi.CodeState_STATE_RUNNING)
		if st.gets.Load() != gets {
			t.Error("the version was downloaded again for the change")
		}
	})
	t.Run("paced", func(t *testing.T) {
		t.Parallel()
		h, _, _, two, sc2 := first(t, 100<<10)
		began := time.Now()
		h.m.Ahead(&natsapi.CodeAhead{Code: sc2, BytesPerSecond: 200 << 10})
		until(t, "version in the cache", func() bool { return cached(h, two) })
		if took := time.Since(began); took < 400*time.Millisecond {
			t.Errorf("100 KiB at 200 KiB/s took %s", took)
		}
	})
	// The slot is given the version while it is still fetched slowly: the rest comes at full speed.
	t.Run("wanted-meanwhile", func(t *testing.T) {
		t.Parallel()
		h, st, _, two, sc2 := first(t, 200<<10)
		h.m.Ahead(&natsapi.CodeAhead{Code: sc2, BytesPerSecond: 20 << 10}) // 10 s
		until(t, "download", func() bool { return st.gets.Load() >= 2 })
		time.Sleep(300 * time.Millisecond) // some of it
		began := time.Now()
		h.idle.Store(true)
		h.m.Configure(sc2)
		h.wait(two, natsapi.CodeState_STATE_RUNNING)
		if took := time.Since(began); took > 5*time.Second || st.ranged.Load() == 0 {
			t.Errorf("the change took %s, resumed %d times", took, st.ranged.Load())
		}
	})
	t.Run("another-version-instead", func(t *testing.T) {
		t.Parallel()
		h, st, _, _, sc2 := first(t, 200<<10)
		b3, three := makeBundle(t, []byte("three"))
		st.put(b3)
		h.m.Ahead(&natsapi.CodeAhead{Code: sc2, BytesPerSecond: 20 << 10})
		until(t, "download", func() bool { return st.gets.Load() >= 2 })
		h.idle.Store(true)
		h.m.Configure(slotCode(three, b3)) // waits for none of it
		began := time.Now()
		h.wait(three, natsapi.CodeState_STATE_RUNNING)
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("the change waited %s for a download it did not need", took)
		}
	})
	t.Run("cannot-be-had", func(t *testing.T) {
		t.Parallel()
		h, st, one, _, sc2 := first(t, 1<<10)
		sc2.CacheBytes = 1
		h.m.Ahead(&natsapi.CodeAhead{Code: sc2})
		time.Sleep(200 * time.Millisecond)
		if s := h.m.State(); s.GetSha256() != one || s.GetState() != natsapi.CodeState_STATE_RUNNING || h.held.Load() || st.gets.Load() != 1 {
			t.Errorf("a version that does not fit: %v, %d downloads", s, st.gets.Load())
		}
	})
}
