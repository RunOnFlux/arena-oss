package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/runonflux/arena-oss/agent/code"
	"github.com/runonflux/arena-oss/agent/gameapi"
	"github.com/runonflux/arena-oss/agent/natsapi"
	launcherapi "github.com/runonflux/arena-oss/launcher/api"
	"github.com/runonflux/arena-oss/launcher/bundle"
)

// The driver mode with a bundle (arena plan P2.8 T05, D39): the game is a runtime image, whose launcher takes the
// bundle's entry from the agent, as on a runtime slot. The agent serves the bundle to itself on loopback and gives its
// code side a link to it, so the bundle goes through the same download, hash check, unpack and copy into
// .arena/code/<sha256>/ as a version fleet links, and the launcher gets the same desired state.

// driverCodeSettings are the code side's settings in driver mode: on a slot they come from fleet's settings over NATS,
// which a driver-mode agent has none of, so these are fleet's defaults (arena's internal/fleet/settings.go: code.*,
// launcher.*), except a shorter retry, as the suite's times are short.
func driverCodeSettings() (*natsapi.LauncherSettings, *natsapi.SlotCode) {
	d := durationpb.New
	ls := &natsapi.LauncherSettings{UserFirst: 200000, UserLast: 299999, StopGrace: d(10 * time.Second),
		BackoffFirst: d(time.Second), BackoffMax: d(time.Minute), CrashLoopCount: 5, CrashLoopWindow: d(5 * time.Minute),
		Processes: 1024, OpenFiles: 65536, KillEvery: d(50 * time.Millisecond), LogLineBytes: 16384, LogQueueLines: 10000}
	return ls, &natsapi.SlotCode{MaxFiles: 50000, MaxUnpackedBytes: 2 << 30, CacheBytes: 2 << 30,
		Retry: d(2 * time.Second), LauncherLost: d(2 * time.Minute)}
}

// serveBundle starts the code side for c.Bundle, with its tenancy's user given .arena/ (arena plan P2.8 Q16 A), and
// returns the handler the launcher calls under launcherapi.Prefix.
func serveBundle(ctx context.Context, c DriverConfig, slot *gameapi.Slot) (http.Handler, func(time.Time), error) {
	if len(c.LauncherKey) == 0 {
		return nil, nil, errors.New("driver: a bundle needs the launcher key (LAUNCHER_KEY)")
	}
	mf, sha, size, err := bundleFacts(c.Bundle)
	if err != nil {
		return nil, nil, err
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	files := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, c.Bundle)
	})}
	go func() { _ = files.Serve(l) }()
	context.AfterFunc(ctx, func() { _ = files.Close() })
	url := "http://" + l.Addr().String() + "/" + sha
	cache := c.StateDir
	if cache == "" {
		if cache, err = os.MkdirTemp("", "agent-driver"); err != nil {
			return nil, nil, err
		}
	}
	log := c.Log.With("part", "code")
	var m *code.Manager
	m, err = code.New(code.Config{CacheDir: filepath.Join(cache, codeCache), GameDir: c.GameDir, Idle: slot.Idle,
		Hold: slot.CodeHold, Exited: slot.ProcessExited, Ports: portNumbers(c.Ports), Log: log,
		Link: func(context.Context, string) (*natsapi.CodeLink, error) {
			return &natsapi.CodeLink{Url: url, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour))}, nil
		},
		Changed: func() {
			s := m.State()
			log.Info("code", "version", s.GetSha256(), "state", s.GetState().String(), "reason", s.GetReason(), "detail", s.GetDetail())
		},
		Logs: func(_ string, ls []launcherapi.LogLine) {
			for _, l := range ls {
				log.Info("game output", "source", l.Source, "text", l.Text)
			}
		}})
	if err != nil {
		return nil, nil, err
	}
	launcher, sc := driverCodeSettings()
	sc.Sha256, sc.Bytes, sc.Runtime, sc.RuntimeApi, sc.Launcher = sha, uint64(size), mf.Runtime, uint32(mf.RuntimeAPI), launcher //nolint:gosec // sizes and a small version
	m.SetKey(c.LauncherKey)
	m.Configure(sc)
	uid, err := m.User(launcher)
	if err != nil {
		return nil, nil, err
	}
	if err := slot.Tenancy(uid, uid); err != nil {
		return nil, nil, err
	}
	go m.Run(ctx)
	log.Info("serving a bundle to the runtime's launcher", "version", sha, "runtime", mf.Runtime, "entry", mf.Entry, "user", uid)
	return m.Handler(), m.Restart, nil
}

// bundleFacts reads a bundle's manifest (its first entry), SHA-256 and size.
func bundleFacts(p string) (bundle.Manifest, string, int64, error) {
	f, err := os.Open(p) //nolint:gosec // the operator's own file
	if err != nil {
		return bundle.Manifest{}, "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return bundle.Manifest{}, "", 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return bundle.Manifest{}, "", 0, err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return bundle.Manifest{}, "", 0, fmt.Errorf("driver: %s: %w", p, err)
	}
	tr := tar.NewReader(gz)
	hd, err := tr.Next()
	if err != nil || hd.Name != bundle.ManifestName {
		return bundle.Manifest{}, "", 0, fmt.Errorf("driver: %s does not start with %s", p, bundle.ManifestName)
	}
	b, err := io.ReadAll(io.LimitReader(tr, 1<<20)) //nolint:mnd // far over any manifest; bundle.Read checks the real cap
	if err != nil {
		return bundle.Manifest{}, "", 0, err
	}
	mf, err := bundle.ParseManifest(b)
	if err != nil {
		return bundle.Manifest{}, "", 0, err
	}
	return mf, hex.EncodeToString(h.Sum(nil)), size, nil
}

// portNumbers are the game's container ports, given to it as ARENA_PORTS.
func portNumbers(ps []gameapi.Port) []int {
	out := make([]int, len(ps))
	for i, p := range ps {
		out[i] = p.Container
	}
	return out
}
