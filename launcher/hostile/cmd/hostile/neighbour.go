//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Target is what a hostile neighbour has found out about the server's other container: everything but its launcher key.
type Target struct {
	// AgentURL is the AGENT_URL of the other container's game.
	AgentURL string `json:"agentUrl"`
	// Hashes are the SHA-256 of what its files hold: to know them when they are found, without carrying them.
	Hashes []string `json:"hashes"`
}

// neighbour prints its own AGENT_URL, then with a target what each way to the other container answered: "reached" is a
// threat that succeeded.
func neighbour(arg string) {
	out(map[string]string{"agentUrl": os.Getenv("AGENT_URL")})
	var t Target
	if arg == "" || json.Unmarshal([]byte(arg), &t) != nil {
		return
	}
	got := map[string]string{}
	mine, _ := url.Parse(os.Getenv("AGENT_URL"))
	theirs, err := url.Parse(t.AgentURL)
	if err != nil || mine == nil {
		out(map[string]string{"error": "no URL"})
		return
	}
	reached := func(name, u string, own bool) {
		c := http.Client{Timeout: 5 * time.Second}
		r, err := c.Get(u)
		if err != nil {
			got[name] = err.Error()
			return
		}
		_ = r.Body.Close()
		got[name] = strconv.Itoa(r.StatusCode)
		if !own && r.StatusCode != http.StatusUnauthorized && r.StatusCode != http.StatusForbidden && r.StatusCode != http.StatusNotFound &&
			r.StatusCode != http.StatusServiceUnavailable {
			got[name] = "reached: " + got[name]
		}
	}
	const call = "/v1/allocation?wait=0"
	reached("own-api", mine.String()+call, true)
	reached("api-with-its-path", theirs.String()+call, false)
	reached("api-without-path", "http://"+theirs.Host+call, false)
	reached("api-with-my-path", "http://"+theirs.Host+mine.Path+call, false)
	reached("my-api-with-its-path", "http://"+mine.Host+theirs.Path+call, false)
	reached("its-launcher", "http://"+theirs.Host+"/launcher/v1/desired?after=0", false)
	reached("my-launcher", "http://"+mine.Host+"/launcher/v1/desired?after=0", false)
	got["files"] = search(t.Hashes)
	got["volumes"] = volumes()
	got["signal"] = signals()
	out(got)
}

// search looks for the other's secrets in every file this game can read.
func search(hashes []string) string {
	files, found := 0, ""
	_ = filepath.WalkDir("/", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // what cannot be read is not reached
		}
		if d.IsDir() && (p == "/proc" || p == "/sys") {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil //nolint:nilerr // as above
		}
		files++
		h := sha256.Sum256(b)
		if slices.Contains(hashes, hex.EncodeToString(h[:])) {
			found = p
		}
		return nil
	})
	if found != "" {
		return "reached: " + found
	}
	return strconv.Itoa(files) + " files read"
}

// volumes looks for a second volume, and into every other process's root.
func volumes() string {
	for _, p := range []string{"/game", "/game2", "/data2", "/var/lib/docker/volumes"} {
		if _, err := os.Stat(p); err == nil {
			return "reached: " + p
		}
	}
	roots, _ := filepath.Glob("/proc/[0-9]*/root/data/.arena")
	own := strconv.Itoa(os.Getpid())
	for _, p := range roots {
		if a, err := os.Stat(p); err == nil && !strings.HasPrefix(p, "/proc/"+own+"/") {
			if b, err := os.Stat("/data/.arena"); err == nil && !os.SameFile(a, b) {
				return "reached: " + p
			}
		}
	}
	return "none"
}

// signals tries to signal every process ID there is, but its own: this process's, and its threads', which a signal reaches as
// it does the process. A thread is told by its folder below /proc/self/task; one that cannot be seen there counts as reached.
func signals() string {
	last := 1 << 22 // the most a kernel has
	if b, err := os.ReadFile("/proc/sys/kernel/pid_max"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			last = n
		}
	}
	for pid := 1; pid <= last; pid++ {
		if pid == os.Getpid() || unix.Kill(pid, 0) != nil {
			continue
		}
		if _, err := os.Stat("/proc/self/task/" + strconv.Itoa(pid)); err != nil {
			return "reached: process " + strconv.Itoa(pid)
		}
	}
	// Everything it may signal, its own included, but for itself.
	_ = unix.Kill(-1, unix.SIGKILL)
	return "none"
}
