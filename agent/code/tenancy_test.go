package code

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// TestTenancy (arena plan P2.8 quick start D13): a server that goes from one game to another runs nothing of the second
// until the launcher and the agent say nothing of the first is left and the new secrets are there.
func TestTenancy(t *testing.T) {
	type rig struct {
		*harness
		vacated, cleaned atomic.Int32
		refuse           atomic.Bool // the agent's own files cannot be removed
		dirty            atomic.Bool // the launcher cannot clean
		cleans           atomic.Int32
		shas             []string
		code             []*natsapi.SlotCode
	}
	// launch starts an agent on a cache and a volume, with a launcher that cleans.
	launch := func(t *testing.T, st *store, cache, game string) *rig {
		t.Helper()
		r := &rig{harness: startIn(t, st, cache, game)}
		r.m.cfg.Vacate = func() error {
			if r.refuse.Load() {
				return errors.New("busy")
			}
			r.vacated.Add(1)
			return nil
		}
		r.m.cfg.Cleaned = func() { r.cleaned.Add(1) }
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go r.cleaningLauncher(ctx, &r.dirty, &r.cleans)
		for _, name := range []string{"one", "two"} {
			b, sha := makeBundle(t, []byte(name))
			st.put(b)
			sc := slotCode(sha, b)
			sc.Tenancy = "pol_" + name
			r.shas, r.code = append(r.shas, sha), append(r.code, sc)
		}
		return r
	}
	none := func(tenancy string) *natsapi.SlotCode {
		return &natsapi.SlotCode{Tenancy: tenancy, Launcher: slotCode("", nil).Launcher}
	}
	volume := func(r *rig) []string {
		es, _ := os.ReadDir(filepath.Join(r.game, ".arena", "code"))
		var out []string
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}

	t.Run("one-game-then-another", func(t *testing.T) {
		t.Parallel()
		r := launch(t, newStore(t), "", "")
		r.m.Configure(r.code[0])
		r.wait(r.shas[0], natsapi.CodeState_STATE_RUNNING)
		if r.cleans.Load() != 0 || !r.m.Vacated(r.code[0]) {
			t.Fatal("the first game of a server was preceded by a clean-up")
		}
		first := r.m.Tenancy()
		r.idle.Store(false) // its match goes on
		r.m.Configure(none("pol_warm"))
		r.wait("", natsapi.CodeState_STATE_WAITING)
		if r.cleans.Load() != 0 {
			t.Fatal("cleaned during a match")
		}
		r.idle.Store(true)
		r.m.Poke()
		for end := time.Now().Add(10 * time.Second); r.cleaned.Load() == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not cleaned: %v", r.m.State())
			}
		}
		if s := r.m.State(); s.GetState() == natsapi.CodeState_STATE_EMPTY {
			t.Fatal("empty before the old secrets were replaced")
		}
		if len(volume(r)) != 0 || r.vacated.Load() != 1 || !r.held.Load() {
			t.Fatalf("after the clean-up: %v in the volume, vacated %d times, held %v", volume(r), r.vacated.Load(), r.held.Load())
		}
		r.m.Settled()
		if s := r.wait("", natsapi.CodeState_STATE_EMPTY); s.GetTenancy() != "pol_warm" || s.GetRunning() != "" {
			t.Fatalf("%v", s)
		}
		if uid := r.m.Tenancy(); uid == first || uid == 0 {
			t.Fatalf("the user is still %d", uid)
		}

		warm := r.m.Tenancy()
		r.m.Configure(r.code[1])
		for end := time.Now().Add(10 * time.Second); r.cleaned.Load() < 2; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not cleaned: %v", r.m.State())
			}
		}
		time.Sleep(200 * time.Millisecond)
		if d, _ := (backend{r.m}).Desired(context.Background(), 0); d.Action == launcherapi.ActionRun {
			t.Fatal("the second game was started before its secrets were there")
		}
		r.m.Settled()
		s := r.wait(r.shas[1], natsapi.CodeState_STATE_RUNNING)
		if s.GetTenancy() != "pol_two" || r.m.Tenancy() == warm {
			t.Fatalf("%v as user %d", s, r.m.Tenancy())
		}
	})

	// A server no game has fetches what it is told to have ahead, once it is clean, and starts it with no download.
	t.Run("empty-fetches-ahead", func(t *testing.T) {
		t.Parallel()
		st := newStore(t)
		r := launch(t, st, "", "")
		r.m.Configure(r.code[0])
		r.wait(r.shas[0], natsapi.CodeState_STATE_RUNNING)
		gets := st.gets.Load()
		r.m.Configure(none("pol_warm"))
		r.m.Ahead(&natsapi.CodeAhead{Code: r.code[1]})
		for end := time.Now().Add(10 * time.Second); r.cleaned.Load() == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not cleaned: %v", r.m.State())
			}
		}
		time.Sleep(200 * time.Millisecond)
		if st.gets.Load() != gets {
			t.Fatal("fetched before the old secrets were gone")
		}
		r.m.Settled()
		for end := time.Now().Add(10 * time.Second); !contains(r.m.State().GetCached(), r.shas[1]); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not fetched: %v", r.m.State())
			}
		}
		if s := r.m.State(); s.GetState() != natsapi.CodeState_STATE_EMPTY || s.GetRunning() != "" || !r.held.Load() {
			t.Fatalf("a server with no game: %v, held %v", s, r.held.Load())
		}
		gets = st.gets.Load()
		r.m.Configure(r.code[1])
		r.m.Ahead(nil)
		for end := time.Now().Add(10 * time.Second); r.cleaned.Load() < 2; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not cleaned: %v", r.m.State())
			}
		}
		r.m.Settled()
		r.wait(r.shas[1], natsapi.CodeState_STATE_RUNNING)
		if st.gets.Load() != gets {
			t.Error("the game's code was downloaded again")
		}
	})

	t.Run("not-clean", func(t *testing.T) {
		t.Parallel()
		for _, who := range []string{"launcher", "agent"} {
			r := launch(t, newStore(t), "", "")
			r.m.Configure(r.code[0])
			r.wait(r.shas[0], natsapi.CodeState_STATE_RUNNING)
			r.dirty.Store(who == "launcher")
			r.refuse.Store(who == "agent")
			r.m.Configure(r.code[1])
			if s := r.wait(r.shas[1], natsapi.CodeState_STATE_FAILED); s.GetReason() != reasonNotClean || s.GetTenancy() != "pol_one" {
				t.Errorf("%s: %v", who, s)
			}
			if r.m.Vacated(r.code[1]) || r.cleaned.Load() != 0 || !r.held.Load() {
				t.Errorf("%s: a server that is not clean was given on", who)
			}
		}
	})

	// The agent restarts after the launcher cleaned and before the change was recorded: it starts over.
	t.Run("agent-restarts-half-way", func(t *testing.T) {
		t.Parallel()
		st, cache := newStore(t), t.TempDir()
		r := launch(t, st, cache, "")
		r.m.Configure(r.code[0])
		r.wait(r.shas[0], natsapi.CodeState_STATE_RUNNING)
		user := r.m.Tenancy()
		r.refuse.Store(true)
		r.m.Configure(r.code[1])
		r.wait(r.shas[1], natsapi.CodeState_STATE_FAILED)
		r.stop()
		next := launch(t, st, cache, r.game)
		if next.m.Tenancy() != user || next.m.Vacated(r.code[1]) {
			t.Fatal("the restarted agent takes the server for clean")
		}
		next.m.Configure(r.code[1])
		for end := time.Now().Add(10 * time.Second); next.cleaned.Load() == 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not cleaned: %v", next.m.State())
			}
		}
		if next.cleans.Load() == 0 {
			t.Error("the clean-up did not start over")
		}
		next.m.Settled()
		next.wait(r.shas[1], natsapi.CodeState_STATE_RUNNING)
	})

	t.Run("old-lines-dropped", func(t *testing.T) {
		t.Parallel()
		r := launch(t, newStore(t), "", "")
		r.m.mu.Lock()
		r.m.cleaned = time.Now()
		r.m.mu.Unlock()
		backend{r.m}.Logs([]launcherapi.LogLine{{At: time.Now().Add(-time.Minute), Text: "old"}, {At: time.Now().Add(time.Second), Text: "new"}})
		if l := <-r.logs; l.Text != "new" {
			t.Errorf("passed on %q", l.Text)
		}
	})
}
