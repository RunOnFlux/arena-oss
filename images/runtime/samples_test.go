package runtime

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The native samples: small servers built here for the image. Each returns a folder whose server is `server`.

// run runs a command in dir.
func run(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func needs(t *testing.T, tool string) {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("%s is not on this machine", tool)
	}
}

// c is testdata/c, with a library of its own it finds beside it by the launcher's LD_LIBRARY_PATH only.
func (r *rig) c(t *testing.T) string {
	t.Helper()
	needs(t, "gcc")
	out := t.TempDir()
	run(t, "testdata/c", nil, "gcc", "-Wall", "-Werror", "-O2", "-fPIC", "-shared", "-Wl,-soname,libbeside.so", "-o", filepath.Join(out, "libbeside.so"), "beside.c")
	run(t, "testdata/c", nil, "gcc", "-Wall", "-Werror", "-O2", "-o", filepath.Join(out, "server"), "server.c", "-L"+out, "-lbeside", "-ldl", "-lpthread")
	return out
}

// cpp is testdata/cpp.
func (r *rig) cpp(t *testing.T) string {
	t.Helper()
	needs(t, "g++")
	out := t.TempDir()
	run(t, "testdata/cpp", nil, "g++", "-Wall", "-Werror", "-std=c++20", "-O2", "-o", filepath.Join(out, "server"), "server.cpp", "-lpthread")
	return out
}

// dotnet is examples/dotnet-server, published with its .NET. The pinned SDK fetches that .NET from nuget.org the first time.
func (r *rig) dotnet(t *testing.T) string {
	t.Helper()
	needs(t, "dotnet")
	out := t.TempDir()
	run(t, filepath.Join(r.root, "examples", "dotnet-server"), []string{"DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1"},
		"dotnet", "publish", "-c", "Release", "-p:PublishDir="+out+"/", "-v", "quiet", "--disable-build-servers")
	return out
}

// Godot's release the sample is exported with, from its official builds. The editor is pinned by the checksum of its
// release; the export templates are one file of 1.3 GB, so only the template a Linux server needs is read from it, pinned
// by the checksum it had in the file whose SHA-512 the release publishes.
const (
	godotVersion        = "4.8"
	godotURL            = "https://github.com/godotengine/godot-builds/releases/download/" + godotVersion + "-stable/Godot_v" + godotVersion + "-stable_"
	godotEditor         = "Godot_v" + godotVersion + "-stable_linux.x86_64"
	godotTemplate       = "linux_release.x86_64"
	godotEditorSHA256   = "282e94c68452b889e85f8ce42bc08ddc3bab8fce0633c567ddd4856c02e1942a"
	godotTemplateSHA256 = "b82e14a8372e07ac58abf333459175bbe2c156e2c66258390dcc7adb4900a535"
	// fetchGodot asks TestNativeCalls to download them, about 100 MB; they are kept in the user's cache folder.
	fetchGodot = "ARENA_GODOT"
)

// godot exports testdata/godot as a dedicated server: the template and the project's data beside it.
func (r *rig) godot(t *testing.T) string {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	cache = filepath.Join(cache, "fluxarena-godot-"+godotVersion)
	for _, f := range []struct{ url, member, sha256 string }{
		{godotURL + "linux.x86_64.zip", godotEditor, godotEditorSHA256},
		{godotURL + "export_templates.tpz", "templates/" + godotTemplate, godotTemplateSHA256},
	} {
		at := filepath.Join(cache, filepath.Base(f.member))
		if sum(at) == f.sha256 {
			continue
		}
		if os.Getenv(fetchGodot) != "1" {
			t.Skipf("Godot %s is not on this machine: %s=1 downloads it", godotVersion, fetchGodot)
		}
		if err := os.MkdirAll(cache, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := fetchMember(f.url, f.member, at); err != nil {
			t.Fatal(err)
		}
		if got := sum(at); got != f.sha256 {
			_ = os.Remove(at)
			t.Fatalf("%s of %s has the SHA-256 %s, not %s", f.member, f.url, got, f.sha256)
		}
	}
	home, project, out := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.CopyFS(project, os.DirFS("testdata/godot")); err != nil {
		t.Fatal(err)
	}
	templates := filepath.Join(home, ".local", "share", "godot", "export_templates", godotVersion+".stable")
	if err := os.MkdirAll(templates, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(cache, godotTemplate), filepath.Join(templates, godotTemplate)); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=" + home, "XDG_DATA_HOME=", "XDG_CONFIG_HOME=", "XDG_CACHE_HOME="}
	run(t, project, env, filepath.Join(cache, godotEditor), "--headless", "--export-release", "server", filepath.Join(out, "server"))
	return out
}

func sum(file string) string {
	f, err := os.Open(file) //nolint:gosec // the test's own cache
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fetchMember downloads one file of a zip on the web, reading only its part of it.
func fetchMember(url, member, to string) error {
	resp, err := http.Head(url) //nolint:gosec // Godot's releases
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	z, err := zip.NewReader(io.NewSectionReader(&ranged{url: resp.Request.URL.String()}, 0, resp.ContentLength), resp.ContentLength)
	if err != nil {
		return err
	}
	in, err := z.Open(member)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o700) //nolint:gosec // the editor is run
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// ranged reads a file on the web at an offset, in blocks.
type ranged struct {
	url   string
	at    int64
	block []byte
}

const blockBytes = 8 << 20

func (r *ranged) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		if i := off + int64(n) - r.at; r.block != nil && i >= 0 && i < int64(len(r.block)) {
			n += copy(p[n:], r.block[i:])
			continue
		}
		if err := r.read(off + int64(n)); err != nil {
			return n, err
		}
	}
	return n, nil
}

func (r *ranged) read(at int64) error {
	req, err := http.NewRequest(http.MethodGet, r.url, nil) //nolint:noctx // a test's download
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", at, at+blockBytes-1))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("%s: %s", r.url, resp.Status)
	}
	b, err := io.ReadAll(resp.Body)
	if err == nil && len(b) == 0 {
		err = io.ErrUnexpectedEOF
	}
	r.at, r.block = at, b
	return err
}
