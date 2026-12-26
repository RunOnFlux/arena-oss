package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// `arena deploy --web` (arena plan P2.9 T04): a browser game's folder, or a ZIP of it, is uploaded through the public API
// (createWebUpload, a PUT per part on its link, completeWebUpload) and published on an environment's link.

const webUsage = "usage: arena deploy --web <folder or .zip of the browser game> --project <prj_...> [--api <url>] [--web-env staging|production|none]\n" +
	"                    [--client-key <ck_...>] [--queue <name>] [--parallel n] [--json]\n" +
	"  ARENA_TOKEN: a member's session or an AI agent's token; ARENA_API: the API's address, as --api"

type webOptions struct {
	deployOptions
	env, clientKey, queue string
}

// isWeb reports whether a deploy's arguments are a browser game's.
func isWeb(args []string) bool {
	for _, a := range args {
		if n, _, _ := strings.Cut(a, "="); n == "--web" || n == "-web" {
			return true
		}
	}
	return false
}

func parseWeb(args []string, stderr io.Writer) (webOptions, error) {
	f := flag.NewFlagSet("arena deploy", flag.ContinueOnError)
	f.SetOutput(stderr)
	var o webOptions
	f.StringVar(&o.source, "web", "", "the browser game: the folder with its index.html, or a ZIP of it")
	f.StringVar(&o.project, "project", os.Getenv("ARENA_PROJECT"), "the game (prj_...); ARENA_PROJECT sets it too")
	f.StringVar(&o.api, "api", os.Getenv("ARENA_API"), "the public API's address, e.g. https://api.example.com; ARENA_API sets it too")
	f.StringVar(&o.env, "web-env", "staging", "the link to publish on: staging, production, or none to upload only")
	f.StringVar(&o.clientKey, "client-key", "", "the environment's client key (ck_...), which the page reads from /arena.json; kept from the last time when left out")
	f.StringVar(&o.queue, "queue", "", "the queue the page joins, also in /arena.json; kept from the last time when left out")
	f.IntVar(&o.parallel, "parallel", 4, "parts sent at once")
	f.BoolVar(&o.asJSON, "json", false, "print the version and its link as JSON")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	switch {
	case f.NArg() > 0:
		return o, fmt.Errorf("unexpected %q", f.Arg(0))
	case o.source == "":
		return o, errors.New("--web needs the game's folder or ZIP")
	case o.project == "":
		return o, errors.New("--project is required")
	case o.parallel < 1:
		return o, errors.New("--parallel is at least 1")
	case o.env != "staging" && o.env != "production" && o.env != "none":
		return o, fmt.Errorf("--web-env %q: staging, production or none", o.env)
	case o.env == "none" && (o.clientKey != "" || o.queue != ""):
		return o, errors.New("--client-key and --queue go with publishing: leave them out with --web-env none")
	case o.clientKey != "" && !strings.HasPrefix(o.clientKey, "ck_"):
		// Every player's browser reads it, so a server key must never go here.
		return o, errors.New("--client-key is the environment's client key, which starts with ck_")
	}
	return o, o.address()
}

// address checks --api and takes its closing slash off.
func (o *deployOptions) address() error {
	if o.api == "" {
		return errors.New("--api (or ARENA_API) is required")
	}
	if u, err := url.Parse(o.api); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("--api %q is not an http(s) address", o.api)
	}
	o.api = strings.TrimRight(o.api, "/")
	return nil
}

// webDeployed is what --json prints.
type webDeployed struct {
	WebVersionID string `json:"webVersionId"`
	Sha256       string `json:"sha256"`
	Bytes        int    `json:"bytes"`
	Env          string `json:"env,omitempty"`
	URL          string `json:"url,omitempty"`
}

func runWeb(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseWeb(args, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "arena deploy: %v\n%s\n", err, webUsage)
		return 2
	}
	token := os.Getenv("ARENA_TOKEN")
	if token == "" {
		_, _ = fmt.Fprintln(stderr, "arena deploy: ARENA_TOKEN is not set: a member's session or an AI agent's token")
		return 2
	}
	d, err := deployWeb(ctx, &client{base: o.api, token: token, http: &http.Client{}}, o, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "arena deploy:", err)
		return 1
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(d)
		return 0
	}
	_, _ = fmt.Fprintln(stdout, d.WebVersionID)
	switch {
	case d.Env == "":
	case d.URL == "":
		_, _ = fmt.Fprintf(stdout, "  published on %s\n", d.Env)
	default:
		_, _ = fmt.Fprintf(stdout, "  %-10s %s\n", d.Env, d.URL)
	}
	return 0
}

func deployWeb(ctx context.Context, c *client, o webOptions, log io.Writer) (webDeployed, error) {
	b, err := webZip(o.source, log)
	if err != nil {
		return webDeployed{}, err
	}
	sum := sha256.Sum256(b)
	d := webDeployed{Sha256: hex.EncodeToString(sum[:]), Bytes: len(b)}
	_, _ = fmt.Fprintf(log, "uploading %s (%d bytes, sha256 %s)\n", o.source, d.Bytes, d.Sha256)
	if d.WebVersionID, err = uploadWeb(ctx, c, o, b, d.Sha256); err != nil {
		return d, err
	}
	if o.env == "none" {
		return d, nil
	}
	in := map[string]string{"webVersionId": d.WebVersionID}
	if o.clientKey != "" {
		in["clientKey"] = o.clientKey
	}
	if o.queue != "" {
		in["queue"] = o.queue
	}
	var out struct {
		Site struct {
			URL string `json:"url"`
		} `json:"site"`
	}
	if err := c.call(ctx, http.MethodPut, "/v1/projects/"+url.PathEscape(o.project)+"/environments/"+o.env+"/web", in, &out); err != nil {
		return d, fmt.Errorf("%s is uploaded, but not published: %w", d.WebVersionID, err)
	}
	d.Env, d.URL = o.env, out.Site.URL
	return d, nil
}

// uploadWeb uploads b and answers its version's ID: the one already stored with that SHA-256, or a new one.
func uploadWeb(ctx context.Context, c *client, o webOptions, b []byte, sha string) (string, error) {
	base := "/v1/projects/" + url.PathEscape(o.project) + "/web-uploads"
	type version struct {
		ID string `json:"webVersionId"`
	}
	var created struct {
		Upload     upload  `json:"upload"`
		WebVersion version `json:"webVersion"`
	}
	if err := c.call(ctx, http.MethodPost, base, map[string]any{"bytes": strconv.Itoa(len(b)), "sha256": sha}, &created); err != nil {
		return "", fmt.Errorf("start the upload: %w", err)
	}
	if created.WebVersion.ID != "" {
		return created.WebVersion.ID, nil
	}
	parts := created.Upload.Parts
	for try := 1; ; try++ {
		failed := sendParts(ctx, c, o.parallel, b, parts)
		if len(failed) == 0 {
			break
		}
		if try >= partTries || ctx.Err() != nil {
			return "", fmt.Errorf("parts not sent after %d tries: %w", try, errors.Join(failed...))
		}
	}
	var done struct {
		WebVersion version `json:"webVersion"`
	}
	if err := c.call(ctx, http.MethodPost, base+"/"+url.PathEscape(created.Upload.UploadID)+"/complete", map[string]any{}, &done); err != nil {
		return "", fmt.Errorf("complete the upload: %w", err)
	}
	return done.WebVersion.ID, nil
}

// webZip is the ZIP of a browser game's folder, the same bytes for the same files, or the ZIP given.
func webZip(source string, log io.Writer) ([]byte, error) {
	st, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		if !strings.EqualFold(filepath.Ext(source), ".zip") {
			return nil, fmt.Errorf("%s is neither a folder nor a .zip", source)
		}
		return os.ReadFile(source) //nolint:gosec // the caller names the file
	}
	if _, err := os.Stat(filepath.Join(source, "index.html")); err != nil {
		return nil, fmt.Errorf("%s has no index.html: give the folder the game is built into (often dist, build or Build)", source)
	}
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	files, hidden := 0, 0
	err = filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error { // in the order of their names
		if err != nil || p == source {
			return err
		}
		rel, err := filepath.Rel(source, p)
		if err != nil {
			return err
		}
		if n := d.Name(); strings.HasPrefix(n, ".") && n != ".well-known" {
			hidden++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is a link or a special file: a published game holds only files", rel)
		}
		files++
		return addWebFile(w, p, filepath.ToSlash(rel))
	})
	if err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(log, "packed %s of %s\n", count(files, "file"), source)
	if hidden > 0 {
		_, _ = fmt.Fprintf(log, "left out %s with a name that starts with a dot (.git, .env, ...)\n", count(hidden, "item"))
	}
	return b.Bytes(), nil
}

// packed are files whose own format is compressed: stored as they are, which is quicker and no larger.
var packed = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".avif": true, ".gif": true, ".mp3": true, ".ogg": true,
	".opus": true, ".m4a": true, ".mp4": true, ".webm": true, ".woff2": true, ".br": true, ".gz": true, ".unityweb": true, ".zip": true, ".ktx2": true}

func addWebFile(w *zip.Writer, name, rel string) error {
	h := &zip.FileHeader{Name: rel, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)} // ZIP's first day: the same files make the same ZIP
	if packed[strings.ToLower(path.Ext(rel))] {
		h.Method = zip.Store
	}
	in, err := os.Open(name) //nolint:gosec // a file of the folder the caller names
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := w.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return err
}
