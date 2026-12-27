package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/runonflux/arena-oss/launcher/bundle"
)

// `arena build` for Go (arena plan P2.8 T12, D23, D26): the studio's server package is cross-compiled for Flux
// (linux/amd64, no cgo) with the Go toolchain on this machine, with no Docker, and packed into a bundle whose
// SHA-256 names the version `artifacts` stores. A native server (C, C++, .NET, Godot and other engines) is built by the
// studio's own tools: `arena build --runtime native` checks its folder and packs it (native.go). TypeScript is 2.5's (P2.8 Q7).

const buildUsage = "usage: arena build [dir] [--runtime go] [-o file]\n" +
	"       arena build <dir> --runtime native --entry <file> [--arg <argument>]... [-o file]"

// What a Go bundle is built for. These are the runtime's terms, not tunables: Flux runs linux/amd64 (P1.1 F46),
// The Go runtime's API is version 1 (D8), and its launcher starts the entry named here (D26).
const (
	goEntry      = "server"
	goRuntimeAPI = 1
	toolName     = "arena build"
)

// version is the CLI's version, set at release with -ldflags "-X main.version=…"; it is written into the manifest.
var version = "0.0.0-dev"

func runBuild(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("arena build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	runtime := fs.String("runtime", bundle.RuntimeGo, "what the server is: go, a Go package to compile, or native, a folder with a Linux server already built")
	entry := fs.String("entry", "", "with --runtime native: the server's program, as a path inside the folder")
	var entryArgs argList
	fs.Var(&entryArgs, "arg", "with --runtime native: an argument the server is started with, such as --arg=--headless (repeatable, in order)")
	out := fs.String("o", "", "the bundle to write (default <package>"+bundle.Extension+" in the current folder)")
	// Flags may come before or after the folder.
	var dirs []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		dirs, rest = append(dirs, fs.Arg(0)), fs.Args()[1:]
	}
	if len(dirs) > 1 {
		_, _ = fmt.Fprintf(stderr, "arena build: one folder, not %d\n%s\n", len(dirs), buildUsage)
		return 2
	}
	dir := "."
	if len(dirs) == 1 {
		dir = dirs[0]
	}
	var res buildResult
	var err error
	switch {
	case *runtime == bundle.RuntimeNative && *entry != "" && len(dirs) == 1:
		res, err = buildNative(dir, *entry, entryArgs, *out, stderr)
	case *runtime == bundle.RuntimeNative:
		_, _ = fmt.Fprintf(stderr, "arena build: a native server needs its folder and, with --entry, its program in it\n%s\n", buildUsage)
		return 2
	case *runtime != bundle.RuntimeGo:
		_, _ = fmt.Fprintf(stderr, "arena build: the runtime %q cannot be built yet; go and native can (TypeScript comes later)\n", *runtime)
		return 2
	case *entry != "" || len(entryArgs) > 0:
		_, _ = fmt.Fprintf(stderr, "arena build: --entry and --arg are for --runtime native: a Go package has one program\n%s\n", buildUsage)
		return 2
	default:
		res, err = buildGo(ctx, dir, *out, stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "arena build:", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "%s\n  runtime  %s (runtimeApi %d)\n  size     %d bytes (%d unpacked)\n  sha256   %s\n",
		res.path, res.manifest.Runtime, res.manifest.RuntimeAPI, res.size, res.manifest.UnpackedBytes, res.sha256)
	if res.framework != "" {
		_, _ = fmt.Fprintf(stdout, "  on FluxArena's framework, %s: deploy this file with --framework %s\n", res.framework, res.framework)
	}
	return 0
}

type buildResult struct {
	path     string
	size     int64
	sha256   string
	manifest bundle.Manifest
	// framework is the FluxArena framework the server is written with, or empty.
	framework string
}

// goEnv is the environment of every go command arena build runs: the studio's, with the target fixed.
func goEnv(cgo string) []string {
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOOS=") && !strings.HasPrefix(kv, "GOARCH=") && !strings.HasPrefix(kv, "CGO_ENABLED=") {
			env = append(env, kv)
		}
	}
	return append(env, "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED="+cgo)
}

func goCmd(ctx context.Context, dir, cgo string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir, cmd.Env = dir, goEnv(cgo)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	return so.Bytes(), se.Bytes(), err
}

func buildGo(ctx context.Context, dir, out string, stderr io.Writer) (buildResult, error) {
	var res buildResult
	if _, err := exec.LookPath("go"); err != nil {
		return res, errors.New("the Go toolchain (go) is not on PATH")
	}
	so, se, err := goCmd(ctx, dir, "0", "list", "-f", "{{.Name}} {{.ImportPath}}", ".")
	if err != nil {
		return res, fmt.Errorf("%s is not a Go package: %s", dir, strings.TrimSpace(string(se)))
	}
	name, importPath, _ := strings.Cut(strings.TrimSpace(string(so)), " ")
	if name != "main" {
		return res, fmt.Errorf("%s is the package %s, not a main package: point arena build at your server's main package", importPath, name)
	}
	framework, err := frameworkOf(ctx, dir)
	if err != nil {
		return res, err
	}
	work, err := os.MkdirTemp("", "arena-build-")
	if err != nil {
		return res, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	bin := filepath.Join(work, goEntry)
	if _, se, err := goCmd(ctx, dir, "0", "build", "-trimpath", "-o", bin, "."); err != nil {
		if pkgs := cgoPackages(ctx, dir); len(pkgs) > 0 {
			return res, fmt.Errorf("it needs cgo, which a Go bundle cannot carry: servers run on runtime-go as one static linux/amd64 binary.\n"+
				"These packages use cgo: %s\nUse pure-Go packages, or ship your own image instead of code", strings.Join(pkgs, ", "))
		}
		_, _ = stderr.Write(se)
		return res, fmt.Errorf("go build for linux/amd64 failed: %w", err)
	}
	base := filepath.Base(importPath)
	if out == "" {
		out = base + bundle.Extension
	}
	res, err = pack(work, out, bundle.Manifest{Runtime: bundle.RuntimeGo, RuntimeAPI: goRuntimeAPI, Entry: goEntry})
	res.framework = framework
	return res, err
}

// pack writes the bundle of a folder to out, whole or not at all.
func pack(dir, out string, m bundle.Manifest) (buildResult, error) {
	var res buildResult
	tmp, err := os.CreateTemp(filepath.Dir(out), "."+filepath.Base(out)+".*")
	if err != nil {
		return res, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	cw := &counter{}
	m.Tool = bundle.Tool{Name: toolName, Version: version}
	m, err = bundle.Write(io.MultiWriter(tmp, h, cw), m, os.DirFS(dir))
	if err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err != nil {
		return res, err
	}
	if err := os.Rename(tmp.Name(), out); err != nil {
		return res, err
	}
	return buildResult{path: out, size: cw.n, sha256: hex.EncodeToString(h.Sum(nil)), manifest: m}, nil
}

// cgoPackages names the packages outside the standard library that the server imports and that use cgo.
func cgoPackages(ctx context.Context, dir string) []string {
	so, _, err := goCmd(ctx, dir, "1", "list", "-deps", "-e", "-f", "{{if and (not .Standard) .CgoFiles}}{{.ImportPath}}{{end}}", ".")
	if err != nil {
		return nil
	}
	return strings.Fields(string(so))
}

type counter struct{ n int64 }

func (c *counter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }
