package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/runonflux/arena-oss/agent/code"
	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
)

// codeSubject is where the agent asks fleet for a link to its code version (arena's api/nats/subjects.yaml; arena
// plan P2.8 D13).
const codeSubject = "slot.%s.code"

// codeCache is the cache of code versions in the agent's own volume.
const codeCache = "code"

// codeLink asks fleet for a link to the version's bytes.
func (a *Agent) codeLink(ctx context.Context, sha string) (*natsapi.CodeLink, error) {
	a.mu.Lock()
	nc := a.nc
	a.mu.Unlock()
	if nc == nil {
		return nil, errors.New("no NATS connection")
	}
	b, err := proto.Marshal(&natsapi.CodeLinkRequest{Sha256: sha})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RequestTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(ctx, fmt.Sprintf(codeSubject, a.cfg.SlotID), b)
	if err != nil {
		return nil, err
	}
	var l natsapi.CodeLink
	if err := proto.Unmarshal(msg.Data, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// launcherLogs adds the output of tenancy's game and the launcher's events to the unit's logs, by their source, unless that
// game has left.
func (u *unit) launcherLogs(tenancy string, ls []launcherapi.LogLine) {
	mark, ok := u.slot.LogMarkOf(tenancy)
	if !ok {
		return
	}
	for _, l := range ls {
		level := "info"
		if l.Source == launcherapi.SourceStderr {
			level = "warn"
		}
		u.slot.AddLogSince(mark, l.At, l.Source, level, l.Text)
	}
}

// errCleaning: the last game is being removed. The config is applied to its end once it is gone, when configureAgain is called.
var errCleaning = errors.New("the last game is being removed from the server")

// configureAgain makes configure apply the slot config again.
func (a *Agent) configureAgain() {
	select {
	case a.reconfigure <- struct{}{}:
	default:
	}
}

// configureCode gives the code side of a group its config's code and, on a runtime slot, makes .arena/'s files the
// tenancy's (arena plan P2.8 Q16 A) before the secrets are written.
func (a *Agent) configureCode(g group, sc *natsapi.SlotConfig) error {
	c := sc.GetCode()
	for i, u := range g {
		u.leaving.Store(!u.code.Vacated(c))
		u.code.SetPorts(len(sc.GetPorts()))
		u.code.Configure(c)
		if i == 0 {
			u.code.Ahead(sc.GetCodeAhead()) // into the cache they share
		} else {
			u.code.Ahead(nil)
		}
	}
	if c == nil {
		return nil
	}
	if slices.ContainsFunc(g, func(u *unit) bool { return !u.code.Vacated(c) }) {
		return errCleaning
	}
	return g.each(func(u *unit) error {
		if t := c.GetTenancy(); t != u.tenancy {
			u.tenancy, u.secretsVersion = t, "" // whatever version it held, its files are another's or gone
		}
		u.leaving.Store(false)
		u.slot.WorksFor(c.GetTenancy())
		uid, err := u.code.User(c.GetLauncher())
		if err != nil {
			return fmt.Errorf("slot config: %w", err)
		}
		return u.slot.Tenancy(uid, uid)
	})
}

// apiHandler serves the game the agent API, to that game alone when the server has others (guard.go), and, on its own path,
// the launcher its API with the slot's key.
func (u *unit) apiHandler() http.Handler {
	game, launcher := u.guarded(u.recording(u.slot.Handler())), u.code.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, launcherapi.Prefix+"/") {
			launcher.ServeHTTP(w, r.WithContext(code.WithHost(r.Context(), r.Host)))
			return
		}
		game.ServeHTTP(w, r)
	})
}
