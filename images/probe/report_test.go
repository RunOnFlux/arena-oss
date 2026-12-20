//go:build linux

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// TestProbeReport checks the report a node's container gets measured into (arena plan P2.8 T02): every field is
// there, the writable search finds what this user may write and only that, and GET /report serves it.
func TestProbeReport(t *testing.T) {
	tmp := t.TempDir()
	for name, mode := range map[string]os.FileMode{"open": 0o755, "closed": 0o555, "vol": 0o777} {
		if err := os.Mkdir(filepath.Join(tmp, name), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(tmp, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	r := measure(tmp, filepath.Join(tmp, "vol"))
	if r.Kernel == "" || r.UID != os.Getuid() || r.GID != os.Getgid() {
		t.Errorf("kernel %q uid %d gid %d", r.Kernel, r.UID, r.GID)
	}
	if r.Seccomp == "" || r.NoNewPrivs == "" || len(r.Capabilities) != 5 {
		t.Errorf("seccomp %q nnp %q caps %v", r.Seccomp, r.NoNewPrivs, r.Capabilities)
	}
	if _, err := strconv.Atoi(r.Landlock); err != nil && r.Landlock[0] != 'E' {
		t.Errorf("landlock %q", r.Landlock)
	}
	if r.UserNamespace == "" || len(r.Calls) != 9 || (r.Cgroup != 1 && r.Cgroup != 2) || r.NProc[0] == 0 || r.NoFile[0] == 0 {
		t.Errorf("%+v", r)
	}
	for _, s := range sysctls {
		if r.Sysctls[replaceSlash(s)] == "" {
			t.Errorf("sysctl %s missing", s)
		}
	}
	if r.Volume.Mode != "drwxrwxrwx" || r.Volume.UID != os.Getuid() {
		t.Errorf("volume %+v", r.Volume)
	}
	if !slices.Contains(r.Writable, filepath.Join(tmp, "open")) || !slices.Contains(r.Writable, filepath.Join(tmp, "vol")) {
		t.Errorf("writable %v", r.Writable)
	}
	if os.Getuid() != 0 && slices.Contains(r.Writable, filepath.Join(tmp, "closed")) {
		t.Errorf("a read-only folder is listed writable: %v", r.Writable)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "*", ".arena-probe-*")); len(left) != 0 {
		t.Errorf("the probe left %v", left)
	}

	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	handler(time.Now(), b).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/report", nil))
	var back Report
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &back) != nil || back.Kernel != r.Kernel {
		t.Errorf("GET /report: %d %s", rr.Code, rr.Body.Bytes())
	}
}

func replaceSlash(s string) string {
	out := []byte(s)
	for i, c := range out {
		if c == '/' {
			out[i] = '.'
		}
	}
	return string(out)
}
