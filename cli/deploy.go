package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runonflux/arena-oss/launcher/bundle"
)

// `arena deploy --upload` (arena plan P2.8 T13, D23, D35): a code bundle, or a Go package built on the spot, is
// uploaded through the public API (createCodeUpload, a PUT per part on its link, completeCodeUpload) and added as a
// code build (addBuild with code). Parts go in parallel; a part that fails is sent again on a fresh link
// (getCodeUpload), so an upload cut off resumes where it stopped. --wait follows the build's check and exits 0 only
// on a pass. --upload-only stops at the code version, for a build added elsewhere, as by an agent's add_build.
//
// The caller is the Bearer token in ARENA_TOKEN: a member's session or an AI agent's token (P2.8 Q6). How a person
// gets a session for the CLI is P2.1 Q15's; this command only sends what it is given. arena.toml and --image are
// P2.2 T14's; the flags below are P2.2 D15's that apply to a code build.

const deployUsage = "usage: arena deploy --upload <bundle or Go package folder> --project <prj_...> [--api <url>]\n" +
	"                    [--port <udp|tcp|both|ws>[:<name>]]... [--size s|m|l] [--players-per-match n] [--matches-per-server n] [--ports-per-match n] [--containers n]\n" +
	"                    [--transport <webtransport|ws>[:<path>]|udp|tcp-tls]...\n" +
	"                    [--max-match <duration>] [--between-matches exit|reset] [--readiness probe|api] [--env KEY=VALUE]...\n" +
	"                    [--settings-from <environment>] [--framework <go/x.y.z|none>] [--parallel n] [--wait [--wait-timeout <duration>]] [--json]\n" +
	"       arena deploy --upload <bundle or Go package folder> --upload-only --project <prj_...> [--api <url>] [--json]\n" +
	"       arena deploy --web <folder or .zip of the browser game> --project <prj_...> [--api <url>] [--web-env staging|production|none]\n" +
	"                    [--client-key <ck_...>] [--queue <name>] [--json]\n" +
	"  ARENA_TOKEN: a member's session or an AI agent's token; ARENA_API: the API's address, as --api"

// The upload's own behaviour, not the platform's tunables (those are artifacts' settings, read on the server).
const (
	partTries = 4                // a part is sent at most this many times, on fresh links
	waitEvery = 2 * time.Second  // how often --wait reads the build
	reqLimit  = 64 << 10         // the most bytes of an API answer read
	putLimit  = 30 * time.Minute // the longest one part's PUT may take
)

// u64 is a 64-bit integer of the public API's JSON: a string (protojson), or a number.
type u64 uint64

func (u *u64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*u = 0
		return nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	*u = u64(n)
	return err
}

// The public API's messages this command reads (api/proto: internal.artifacts.v1, internal.projects.v1).
type (
	uploadPart struct {
		Index    int    `json:"index"`
		Offset   u64    `json:"offset"`
		Bytes    u64    `json:"bytes"`
		Received bool   `json:"received"`
		Path     string `json:"path"`
		URL      string `json:"url"`
	}
	upload struct {
		UploadID      string       `json:"uploadId"`
		State         string       `json:"state"`
		Parts         []uploadPart `json:"parts"`
		CodeVersionID string       `json:"codeVersionId"`
	}
	codeVersion struct {
		CodeVersionID string `json:"codeVersionId"`
		Sha256        string `json:"sha256"`
		Bytes         u64    `json:"bytes"`
	}
	buildCheck struct {
		CheckID  string `json:"checkId"`
		State    string `json:"state"`
		Reason   string `json:"reason"`
		Level    *int   `json:"level"`
		FailedBy string `json:"failedBy"`
	}
	buildDetail struct {
		Build struct {
			ID   string `json:"id"`
			Code *struct {
				CodeVersionID string `json:"codeVersionId"`
				Sha256        string `json:"sha256"`
			} `json:"code"`
			Settings *struct {
				MatchesPerServer int               `json:"matchesPerServer"`
				PortsPerMatch    int               `json:"portsPerMatch"`
				Containers       int               `json:"containers"`
				Ports            []json.RawMessage `json:"ports"`
				Transports       []transport       `json:"transports,omitempty"`
				TransportsFrom   string            `json:"transportsFrom,omitempty"`
			} `json:"settings,omitempty"`
		} `json:"build"`
		Check *buildCheck `json:"check"`
	}
)

// apiError is the public API's Error body with its status.
type apiError struct {
	Status    int    `json:"-"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"requestId"`
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s (%d): %s [request %s]", e.Code, e.Status, e.Message, e.RequestID)
}

// client calls the public API with a Bearer token.
type client struct {
	base, token string
	http        *http.Client
}

// call sends in as JSON (nil: no body) and reads the answer into out (nil: none).
func (c *client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, reqLimit))
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		e := &apiError{Status: resp.StatusCode}
		if json.Unmarshal(b, e) != nil || e.Code == "" {
			e.Code, e.Message = strings.ToLower(strings.ReplaceAll(http.StatusText(resp.StatusCode), " ", "_")), strings.TrimSpace(string(b))
		}
		return e
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// link is where a part's bytes go: its url, or its path on the API's address.
func (c *client) link(p uploadPart) string {
	if p.URL != "" {
		return p.URL
	}
	return c.base + p.Path
}

// put sends one part's bytes on its link; the link is the credential, so no Authorization header goes with it.
func (c *client) put(ctx context.Context, link string, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, putLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, link, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(b))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		e := &apiError{Status: resp.StatusCode}
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, reqLimit))
		if json.Unmarshal(rb, e) != nil || e.Code == "" {
			e.Code = strconv.Itoa(resp.StatusCode)
		}
		return e
	}
	return nil
}

// deployOptions are a parsed `arena deploy --upload`.
type deployOptions struct {
	source, project, api, settingsFrom string
	settings                           map[string]any
	framework                          string // what --framework says; empty: found in a folder, not known of a bundle
	parallel                           int
	uploadOnly, wait                   bool
	waitTimeout                        time.Duration
	asJSON                             bool
}

// portList is the repeatable --port of a code build: a protocol and a name; the runtime numbers them (P2.8 D7).
type portList []map[string]any

func (p *portList) String() string { return fmt.Sprint(*p) }

func (p *portList) Set(v string) error {
	proto, name, _ := strings.Cut(v, ":")
	if _, err := strconv.Atoi(strings.Split(proto, "/")[0]); err == nil {
		return fmt.Errorf("--port %q: a code build's ports are numbered by its runtime (ARENA_PORTS): give <udp|tcp|both|ws>[:<name>]", v)
	}
	switch proto {
	case "udp", "tcp", "both", "ws":
	default:
		return fmt.Errorf("--port %q: the protocol is udp, tcp, both or ws", v)
	}
	port := map[string]any{"protocol": "PROTOCOL_" + strings.ToUpper(proto)}
	if name != "" {
		port["name"] = name
	}
	*p = append(*p, port)
	return nil
}

// transport is one way players connect (arena plan P2.2-transports).
type transport struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}

func (t transport) String() string { return strings.TrimSuffix(t.Type+":"+t.Path, ":") }

// transportList is the repeatable --transport, in the order players try them. The API checks the rest of each.
type transportList []transport

func (l *transportList) String() string { return joined(*l) }

func (l *transportList) Set(v string) error {
	typ, path, _ := strings.Cut(v, ":")
	switch typ {
	case "webtransport", "ws", "udp", "tcp-tls":
	default:
		return fmt.Errorf("--transport %q: write webtransport:/path, ws:/path, udp or tcp-tls", v)
	}
	*l = append(*l, transport{Type: typ, Path: path})
	return nil
}

func joined(l []transport) string {
	parts := make([]string, len(l))
	for i, t := range l {
		parts[i] = t.String()
	}
	return strings.Join(parts, ", ")
}

// transportsFrom is where a build's transports came from.
var transportsFrom = map[string]string{"TRANSPORTS_FROM_GIVEN": " (given for this build)",
	"TRANSPORTS_FROM_CURRENT_BUILD": " (copied from the current build)", "TRANSPORTS_FROM_FRAMEWORK": " (our framework's default)"}

func parseDeploy(args []string, stderr io.Writer) (deployOptions, error) {
	fs := flag.NewFlagSet("arena deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o deployOptions
	var ports portList
	var ways transportList
	var env envList
	fs.StringVar(&o.source, "upload", "", "the code bundle to upload (arena build's .arenabundle), or a Go package folder to build first")
	fs.BoolVar(&o.uploadOnly, "upload-only", false, "upload the code, print its code version's ID and add no build")
	fs.StringVar(&o.project, "project", os.Getenv("ARENA_PROJECT"), "the game (prj_...); ARENA_PROJECT sets it too")
	fs.StringVar(&o.api, "api", os.Getenv("ARENA_API"), "the public API's address, e.g. https://api.example.com; ARENA_API sets it too")
	fs.Var(&ports, "port", "a port the server listens on, <udp|tcp|both|ws>[:<name>], in order (repeatable)")
	fs.Var(&ways, "transport", "a way players connect to each match's first port: webtransport:/path, ws:/path, udp or tcp-tls, in the order they try them (repeatable); on our framework webtransport:/play and ws:/play when left out")
	size := fs.String("size", "", "the server's size: s, m or l")
	players := fs.Uint("players-per-match", 0, "the most players a match takes")
	matches := fs.Uint("matches-per-server", 0, "matches a server runs at once")
	perMatch := fs.Uint("ports-per-match", 0, "ports each match gets: the ports, in their order, in groups of this many")
	containers := fs.Uint("containers", 0, "game containers per server, where your plan allows more than one: each runs the game by itself, with the size, ports and matches given here")
	maxMatch := fs.Duration("max-match", 0, "the longest a match may run")
	between := fs.String("between-matches", "", "what the server does between matches: exit or reset")
	readiness := fs.String("readiness", "", "how the server says it is ready: probe or api (a runtime has no .arena/ready)")
	fs.Var(&env, "env", "an environment variable of the server, KEY=VALUE (repeatable)")
	fs.StringVar(&o.settingsFrom, "settings-from", "", "the environment whose current build's settings fill those not given (e.g. production)")
	fs.StringVar(&o.framework, "framework", "", "the FluxArena framework the server is written with, as arena build prints it (go/0.8.0), or none; a folder's is found by itself")
	fs.IntVar(&o.parallel, "parallel", 4, "parts sent at once")
	fs.BoolVar(&o.wait, "wait", false, "follow the build's check, which starts with its first release, and exit 0 only on a pass")
	fs.DurationVar(&o.waitTimeout, "wait-timeout", 15*time.Minute, "how long --wait follows the check")
	fs.BoolVar(&o.asJSON, "json", false, "print the build as JSON")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected %q", fs.Arg(0))
	}
	switch {
	case o.source == "":
		return o, errors.New("--upload is required (--image and --git come with their milestones)")
	case o.project == "":
		return o, errors.New("--project is required")
	case o.parallel < 1:
		return o, errors.New("--parallel is at least 1")
	}
	if err := o.address(); err != nil {
		return o, err
	}
	s := map[string]any{}
	if len(ports) > 0 {
		s["ports"] = ports
	}
	if len(ways) > 0 {
		s["transports"] = ways
	}
	if *size != "" {
		switch *size {
		case "s", "m", "l":
			s["size"] = "SIZE_" + strings.ToUpper(*size)
		default:
			return o, fmt.Errorf("--size %q: a code build is s, m or l", *size)
		}
	}
	if *players > 0 {
		s["playersPerMatch"] = *players
	}
	if *matches > 0 {
		s["matchesPerServer"] = *matches
	}
	if *perMatch > 0 {
		s["portsPerMatch"] = *perMatch
	}
	if *containers > 0 {
		s["containers"] = *containers
	}
	if *maxMatch > 0 {
		s["maxMatchS"] = uint(maxMatch.Seconds())
	}
	switch *between {
	case "":
	case "exit", "reset":
		s["recycle"] = "RECYCLE_" + strings.ToUpper(*between)
	default:
		return o, fmt.Errorf("--between-matches %q: exit or reset", *between)
	}
	switch *readiness {
	case "":
	case "probe", "api":
		s["readiness"] = "READINESS_" + strings.ToUpper(*readiness)
	default:
		return o, fmt.Errorf("--readiness %q: probe or api", *readiness)
	}
	if len(env) > 0 {
		vars := make([]map[string]string, 0, len(env))
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			vars = append(vars, map[string]string{"name": k, "value": v})
		}
		s["env"] = vars
	}
	if o.uploadOnly && (len(s) > 0 || o.settingsFrom != "" || o.wait) {
		return o, errors.New("--upload-only adds no build: leave out --wait and the build's settings, and give those when you add it")
	}
	o.settings = s
	return o, nil
}

func runDeploy(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if isWeb(args) {
		return runWeb(ctx, args, stdout, stderr)
	}
	o, err := parseDeploy(args, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "arena deploy: %v\n%s\n", err, deployUsage)
		return 2
	}
	token := os.Getenv("ARENA_TOKEN")
	if token == "" {
		_, _ = fmt.Fprintln(stderr, "arena deploy: ARENA_TOKEN is not set: a member's session or an AI agent's token")
		return 2
	}
	c := &client{base: o.api, token: token, http: &http.Client{}}
	if o.uploadOnly {
		if err := uploadOnly(ctx, c, o, stdout, stderr); err != nil {
			_, _ = fmt.Fprintln(stderr, "arena deploy:", err)
			return 1
		}
		return 0
	}
	d, err := deploy(ctx, c, o, stderr)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "arena deploy:", err)
		return 1
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(d)
	} else {
		_, _ = fmt.Fprintf(stdout, "%s\n  code     %s (sha256 %s)\n", d.Build.ID, d.Build.Code.CodeVersionID, d.Build.Code.Sha256)
		if s := d.Build.Settings; s != nil && s.MatchesPerServer > 0 {
			each := ""
			if s.PortsPerMatch > 1 {
				each = fmt.Sprintf(", %d for each match", s.PortsPerMatch)
			}
			of := "server"
			if s.Containers > 1 {
				of = fmt.Sprintf("container, %d containers per server", s.Containers)
			}
			_, _ = fmt.Fprintf(stdout, "  matches  %d per %s, on %s%s\n", s.MatchesPerServer, of, count(len(s.Ports), "port"), each)
		}
		if s := d.Build.Settings; s != nil && len(s.Transports) > 0 {
			_, _ = fmt.Fprintf(stdout, "  players  connect by %s%s\n", joined(s.Transports), transportsFrom[s.TransportsFrom])
		}
		if d.Check != nil {
			_, _ = fmt.Fprintf(stdout, "  check    %s %s\n", strings.ToLower(strings.TrimPrefix(d.Check.State, "STATE_")), d.Check.Reason)
		}
	}
	if o.wait && (d.Check == nil || d.Check.State != "STATE_PASSED") {
		return 1
	}
	return 0
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// uploaded is what --upload-only prints.
type uploaded struct {
	CodeVersionID string `json:"codeVersionId"`
	Sha256        string `json:"sha256"`
	Bytes         int    `json:"bytes"`
	// Framework is what to give add_build, or --framework, with the code.
	Framework string `json:"framework,omitempty"`
}

// uploadOnly uploads the bundle and adds no build.
func uploadOnly(ctx context.Context, c *client, o deployOptions, stdout, log io.Writer) error {
	u, err := sendCode(ctx, c, o, log)
	if err != nil {
		return err
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(u)
	}
	_, _ = fmt.Fprintf(stdout, "%s\n  sha256   %s\n", u.CodeVersionID, u.Sha256)
	if u.Framework != "" {
		_, _ = fmt.Fprintf(stdout, "  on FluxArena's framework, %s: say so when you add the build\n", u.Framework)
	}
	return nil
}

// sendCode builds the source if it is a folder, and uploads it.
func sendCode(ctx context.Context, c *client, o deployOptions, log io.Writer) (uploaded, error) {
	src, err := openSource(ctx, o.source, log)
	if err != nil {
		return uploaded{}, err
	}
	defer src.done()
	sum := sha256.Sum256(src.bytes)
	u := uploaded{Sha256: hex.EncodeToString(sum[:]), Bytes: len(src.bytes), Framework: o.framework}
	switch u.Framework {
	case "":
		u.Framework = src.framework
	case "none":
		u.Framework = ""
	}
	_, _ = fmt.Fprintf(log, "uploading %s (%d bytes, sha256 %s)\n", src.path, u.Bytes, u.Sha256)
	u.CodeVersionID, err = uploadBundle(ctx, c, o, src.bytes, u.Sha256, src.m)
	return u, err
}

// checkStarts says what a wait is for: nothing checks a build before somebody releases it.
const checkStarts = "it starts with the build's first release"

// deploy uploads the bundle, adds the build and, with wait, follows its check.
func deploy(ctx context.Context, c *client, o deployOptions, log io.Writer) (*buildDetail, error) {
	u, err := sendCode(ctx, c, o, log)
	if err != nil {
		return nil, err
	}
	req := map[string]any{"code": map[string]string{"codeVersionId": u.CodeVersionID}}
	if u.Framework != "" {
		o.settings["framework"] = u.Framework
		_, _ = fmt.Fprintf(log, "on FluxArena's framework, %s\n", u.Framework)
	}
	if len(o.settings) > 0 {
		req["settings"] = o.settings
	}
	if o.settingsFrom != "" {
		req["env"] = o.settingsFrom
	}
	var added struct {
		Build buildDetail `json:"build"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(o.project)+"/builds", req, &added); err != nil {
		return nil, fmt.Errorf("add the build: %w", err)
	}
	d := &added.Build
	if !o.wait {
		return d, nil
	}
	if d.Check == nil {
		_, _ = fmt.Fprintf(log, "%s added; waiting for its check: %s\n", d.Build.ID, checkStarts)
	}
	wctx, cancel := context.WithTimeout(ctx, o.waitTimeout)
	defer cancel()
	for d.Check == nil || d.Check.State == "STATE_RUNNING" || d.Check.State == "" {
		select {
		case <-wctx.Done():
			if d.Check == nil {
				return d, fmt.Errorf("the check had not started after %s: %s (the build is %s)", o.waitTimeout, checkStarts, d.Build.ID)
			}
			return d, fmt.Errorf("the check had not ended after %s (the build is %s)", o.waitTimeout, d.Build.ID)
		case <-time.After(waitEvery):
		}
		var got struct {
			Build buildDetail `json:"build"`
		}
		if err := c.call(wctx, http.MethodGet, "/v1/projects/"+url.PathEscape(o.project)+"/builds/"+url.PathEscape(d.Build.ID), nil, &got); err != nil {
			return d, fmt.Errorf("read the build: %w", err)
		}
		d = &got.Build
	}
	return d, nil
}

// uploadBundle uploads b and answers its code version's ID: the one already stored with that SHA-256, or a new one.
func uploadBundle(ctx context.Context, c *client, o deployOptions, b []byte, sha string, m bundle.Manifest) (string, error) {
	base := "/v1/projects/" + url.PathEscape(o.project) + "/code-uploads"
	var created struct {
		Upload      upload       `json:"upload"`
		CodeVersion *codeVersion `json:"codeVersion"`
	}
	if err := c.call(ctx, http.MethodPost, base, map[string]any{"bytes": strconv.Itoa(len(b)), "sha256": sha, "manifest": m}, &created); err != nil {
		return "", fmt.Errorf("start the upload: %w", err)
	}
	if created.CodeVersion != nil && created.CodeVersion.CodeVersionID != "" {
		return created.CodeVersion.CodeVersionID, nil
	}
	up := created.Upload
	for try := 1; ; try++ {
		failed := sendParts(ctx, c, o.parallel, b, up.Parts)
		if len(failed) == 0 {
			break
		}
		if try >= partTries {
			return "", fmt.Errorf("parts not sent after %d tries: %w", try, errors.Join(failed...))
		}
		// Fresh links for what is left: the upload resumes (U4).
		var got struct {
			Upload upload `json:"upload"`
		}
		if err := c.call(ctx, http.MethodGet, base+"/"+url.PathEscape(up.UploadID), nil, &got); err != nil {
			return "", fmt.Errorf("resume the upload: %w", err)
		}
		up = got.Upload
	}
	var done struct {
		CodeVersion codeVersion `json:"codeVersion"`
	}
	if err := c.call(ctx, http.MethodPost, base+"/"+url.PathEscape(up.UploadID)+"/complete", map[string]any{}, &done); err != nil {
		return "", fmt.Errorf("complete the upload: %w", err)
	}
	return done.CodeVersion.CodeVersionID, nil
}

// sendParts sends every part not yet received, parallel at a time, marks those that arrived as received, and answers the
// errors of the others.
func sendParts(ctx context.Context, c *client, parallel int, b []byte, parts []uploadPart) []error {
	var mu sync.Mutex
	var failed []error
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, p := range parts {
		if p.Received {
			continue
		}
		end := uint64(p.Offset) + uint64(p.Bytes)
		if p.Path == "" && p.URL == "" || end > uint64(len(b)) {
			mu.Lock()
			failed = append(failed, fmt.Errorf("part %d has no link, or lies outside the bundle", p.Index))
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := c.put(ctx, c.link(p), b[p.Offset:end]); err != nil {
				mu.Lock()
				failed = append(failed, fmt.Errorf("part %d: %w", p.Index, err))
				mu.Unlock()
				return
			}
			parts[i].Received = true
		}()
	}
	wg.Wait()
	return failed
}
