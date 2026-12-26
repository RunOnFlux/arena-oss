package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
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

// newCode makes the code side of the agent (arena plan P2.8 T10): idle until a slot config carries code.
func (a *Agent) newCode() (*code.Manager, error) {
	return code.New(code.Config{CacheDir: filepath.Join(a.cfg.StateDir, codeCache), GameDir: a.cfg.GameDir,
		Link: a.codeLink, HTTP: a.cfg.CodeHTTP, Idle: a.slot.Idle, Hold: a.slot.CodeHold, Changed: a.announceNow,
		Vacate: a.slot.Vacate, Cleaned: a.configureAgain,
		Logs: a.launcherLogs, Ports: a.cfg.GamePorts, Log: a.cfg.Log.With("part", "code")})
}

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

// launcherLogs adds the game's output and the launcher's events to the slot's logs, by their source.
func (a *Agent) launcherLogs(ls []launcherapi.LogLine) {
	for _, l := range ls {
		level := "info"
		if l.Source == launcherapi.SourceStderr {
			level = "warn"
		}
		a.slot.AddLog(l.At, l.Source, level, l.Text)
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

// configureCode gives the code side the slot config's code and, on a runtime slot, makes .arena/'s files the
// tenancy's (arena plan P2.8 Q16 A) before the secrets are written.
func (a *Agent) configureCode(sc *natsapi.SlotConfig) error {
	c := sc.GetCode()
	a.code.Configure(c)
	a.code.Ahead(sc.GetCodeAhead())
	if c == nil {
		return nil
	}
	if !a.code.Vacated(c) {
		return errCleaning
	}
	if t := c.GetTenancy(); t != a.tenancy {
		a.tenancy, a.secretsVersion = t, "" // whatever version it held, its files are another's or gone
	}
	uid, err := a.code.User(c.GetLauncher())
	if err != nil {
		return fmt.Errorf("slot config: %w", err)
	}
	return a.slot.Tenancy(uid, uid)
}

// apiHandler serves the game the agent API and, on its own path, the launcher its API with the slot's key.
func (a *Agent) apiHandler() http.Handler {
	game, launcher := a.recording(a.slot.Handler()), a.code.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, launcherapi.Prefix+"/") {
			launcher.ServeHTTP(w, r)
			return
		}
		game.ServeHTTP(w, r)
	})
}
