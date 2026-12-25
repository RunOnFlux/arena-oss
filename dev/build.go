package dev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// goEnv is the environment of a go command for a program of this computer, whatever the studio's shell builds for. It is
// without cgo, as a server is on FluxArena (arena build).
func goEnv() []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"GOOS", "GOARCH", "CGO_ENABLED"}, name)
	})
	return append(env, "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
}

func goCmd(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // the studio's own toolchain
	cmd.Dir, cmd.Env = dir, goEnv()
	var out, bad bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &bad
	if err := cmd.Run(); err != nil {
		if said := strings.TrimSpace(bad.String()); said != "" {
			return "", errors.New(said)
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

// needsGo says why the folder is not a server arena dev can build.
func needsGo(ctx context.Context, dir string) error {
	if _, err := exec.LookPath("go"); err != nil {
		return errors.New("the Go toolchain (go) is not on PATH. A server in another language is started with --cmd \"<command>\"")
	}
	name, err := goCmd(ctx, dir, "list", "-e", "-f", "{{.Name}}", ".")
	switch {
	case err != nil:
		return fmt.Errorf("%s is not a Go package: %w. A server in another language is started with --cmd \"<command>\"", dir, err)
	case name != "main" && name != "":
		return fmt.Errorf("%s is the package %s, not a main package: point arena dev at your server's main package", dir, name)
	}
	return nil
}

// goSources are the folders and files a Go server is built from, but for those of the standard library and of modules
// that were downloaded, which do not change.
func goSources(ctx context.Context, dir string) (folders, files []string) {
	out, err := goCmd(ctx, dir, "list", "-deps", "-e", "-json=Dir,Standard,Module,EmbedFiles", ".")
	if err != nil {
		return nil, nil
	}
	type module struct {
		Main    bool
		GoMod   string
		Replace *struct{ Version string }
	}
	for d := json.NewDecoder(strings.NewReader(out)); ; {
		var p struct {
			Dir        string
			Standard   bool
			Module     *module
			EmbedFiles []string
		}
		if err := d.Decode(&p); err != nil {
			if !errors.Is(err, io.EOF) {
				return folders, files
			}
			break
		}
		if m := p.Module; p.Standard || p.Dir == "" || m != nil && !m.Main && (m.Replace == nil || m.Replace.Version != "") {
			continue
		}
		folders = append(folders, p.Dir)
		for _, f := range p.EmbedFiles {
			files = append(files, filepath.Join(p.Dir, f))
		}
		if p.Module != nil && p.Module.GoMod != "" && !slices.Contains(files, p.Module.GoMod) {
			files = append(files, p.Module.GoMod, filepath.Join(filepath.Dir(p.Module.GoMod), "go.sum"))
		}
	}
	if work, err := goCmd(ctx, dir, "env", "GOWORK"); err == nil && work != "" && work != "off" {
		files = append(files, work)
	}
	return folders, files
}

// exe is a program's file name on this system.
func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}
