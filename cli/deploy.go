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
// `arena deploy --image` (arena plan P2.2 T14, D15) adds an image in a registry as a build, with the same settings, wait
// and output. arena.toml gives what the flags leave out (settings.go).
//
// The caller is the Bearer token in ARENA_TOKEN: a member's session or an AI agent's token (P2.8 Q6). How a person
// gets a session for the CLI is P2.1 Q15's; this command only sends what it is given.

const deployUsage = "usage: arena deploy --upload <bundle or Go package folder> --project <prj_...> [--api <url>] [build settings]\n" +
	"                    [--framework <go/x.y.z|none>] [--parallel n] [--wait [--wait-timeout <duration>]] [--json]\n" +
	"       arena deploy --image <repository:tag> --project <prj_...> [--api <url>] [build settings]\n" +
	"                    [--data-path <path>] [--framework <go/x.y.z>] [--wait [--wait-timeout <duration>]] [--json]\n" +
	"       arena deploy --upload <bundle or Go package folder> --upload-only --project <prj_...> [--api <url>] [--json]\n" +
	"       arena deploy --web <folder or .zip of the browser game> --project <prj_...> [--api <url>] [--web-env staging|production|none]\n" +
	"                    [--client-key <ck_...>] [--queue <name>] [--json]\n" +
	"  build settings:   [--port <udp|tcp|both|ws>[:<name>]]..., of an image [--port <number>[/<udp|tcp|both|ws>][:<name>]]...\n" +
	"                    [--size s|m|l] [--players-per-match n] [--matches-per-server n] [--ports-per-match n] [--containers n]\n" +
	"                    [--transport <webtransport|ws>[:<path>]|udp|tcp-tls]... [--max-match <duration>] [--between-matches exit|reset]\n" +
	"                    [--readiness probe|api, of an image also file] [--env KEY=VALUE]... [--test-client <image>] [--settings-from <environment>]\n" +
	"  arena.toml in this folder: project, and under [build] any of these settings, image and upload; a flag wins over it\n" +
	"  ARENA_TOKEN: a member's session or an AI agent's token; ARENA_API: the API's address, as --api"

// The upload's own behaviour, not the platform's tunables (those are artifacts' settings, read on the server).
const (
	partTries = 4                // a part is sent at most this many times, on fresh links
	reqLimit  = 64 << 10         // the most bytes of an API answer read
	putLimit  = 30 * time.Minute // the longest one part's PUT may take
)

// waitEvery is how often --wait asks again; the tests shorten it.
var waitEvery = 2 * time.Second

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
			ID      string `json:"id"`
			Repotag string `json:"repotag,omitempty"`
			Digest  string `json:"digest,omitempty"`
			Code    *struct {
				CodeVersionID string `json:"codeVersionId"`
				Sha256        string `json:"sha256"`
			} `json:"code,omitempty"`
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
	// confirmation is the member's confirmation an agent's call waits for (cnf_...).
	confirmation string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s (%d): %s [request %s]", e.Code, e.Status, e.Message, e.RequestID)
}

// client calls the public API with a Bearer token.
type client struct {
	base, token string
	// confirmation goes with an agent's call that a member confirmed (cnf_...).
	confirmation string
	http         *http.Client
}

// confirmationHeader names a confirmation, in the answer that asks for one and in the call it allows.
const confirmationHeader = "Arena-Confirmation"

// newClient is a client of the API as the one whose token is in ARENA_TOKEN.
func newClient(api string) (*client, error) {
	token := os.Getenv("ARENA_TOKEN")
	if token == "" {
		return nil, errors.New("ARENA_TOKEN is not set: a member's session or an AI agent's token")
	}
	return &client{base: api, token: token, http: &http.Client{}}, nil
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
	if c.confirmation != "" {
		req.Header.Set(confirmationHeader, c.confirmation)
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
		e := &apiError{Status: resp.StatusCode, confirmation: resp.Header.Get(confirmationHeader)}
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

// deployOptions are a parsed `arena deploy`: an upload has a source, an image its name and tag.
type deployOptions struct {
	source, image, project, api, settingsFrom string
	settings                                  map[string]any
	framework                                 string // what --framework says; empty: found in a folder, not known of a bundle
	parallel                                  int
	uploadOnly, wait                          bool
	waitTimeout                               time.Duration
	asJSON                                    bool
	file                                      *fileSettings
}

// portList is the repeatable --port, read once it is known what is deployed.
type portList []string

func (p *portList) String() string     { return strings.Join(*p, ", ") }
func (p *portList) Set(v string) error { *p = append(*p, v); return nil }

// ports are the build's ports. Code has a protocol and a name for each, and its runtime numbers them (P2.8 D7); an image
// has their numbers, and may leave out the protocol: its transports say it (arena plan P2.2-transports D5).
func (p portList) ports(image bool) ([]map[string]any, error) {
	var out []map[string]any
	for _, v := range p {
		port := map[string]any{}
		proto, name, _ := strings.Cut(v, ":")
		if image {
			num, of, given := strings.Cut(proto, "/")
			n, err := strconv.ParseUint(num, 10, 16)
			if err != nil || n == 0 || given && of == "" {
				return nil, fmt.Errorf("--port %q: an image's port is <number>[/<udp|tcp|both|ws>][:<name>], such as 7001/udp:game", v)
			}
			port["number"], proto = n, of
		} else if _, err := strconv.Atoi(strings.Split(proto, "/")[0]); err == nil {
			return nil, fmt.Errorf("--port %q: a code build's ports are numbered by its runtime (ARENA_PORTS): give <udp|tcp|both|ws>[:<name>]", v)
		}
		switch proto {
		case "udp", "tcp", "both", "ws":
			port["protocol"] = "PROTOCOL_" + strings.ToUpper(proto)
		case "":
			if image {
				break
			}
			fallthrough
		default:
			return nil, fmt.Errorf("--port %q: the protocol is udp, tcp, both or ws", v)
		}
		if name != "" {
			port["name"] = name
		}
		out = append(out, port)
	}
	return out, nil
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
	fs.StringVar(&o.image, "image", "", "the image to add as a build, <namespace>/<repository>:<tag> with a registry's address before it if it is not Docker Hub's; a tag of its own for every version")
	fs.BoolVar(&o.uploadOnly, "upload-only", false, "upload the code, print its code version's ID and add no build")
	fs.StringVar(&o.project, "project", os.Getenv("ARENA_PROJECT"), "the game (prj_...); ARENA_PROJECT and arena.toml set it too")
	fs.StringVar(&o.api, "api", os.Getenv("ARENA_API"), "the public API's address, e.g. https://api.example.com; ARENA_API sets it too")
	fs.Var(&ports, "port", "a port the server listens on, in order (repeatable): <udp|tcp|both|ws>[:<name>] for code, <number>[/<udp|tcp|both|ws>][:<name>] for an image")
	fs.Var(&ways, "transport", "a way players connect to each match's first port: webtransport:/path, ws:/path, udp or tcp-tls, in the order they try them (repeatable); on our framework webtransport:/play and ws:/play when left out")
	size := fs.String("size", "", "the server's size: s, m or l")
	players := fs.Uint("players-per-match", 0, "the most players a match takes")
	matches := fs.Uint("matches-per-server", 0, "matches a server runs at once")
	perMatch := fs.Uint("ports-per-match", 0, "ports each match gets: the ports, in their order, in groups of this many")
	containers := fs.Uint("containers", 0, "game containers per server, where your plan allows more than one: each runs the game by itself, with the size, ports and matches given here")
	maxMatch := fs.Duration("max-match", 0, "the longest a match may run")
	between := fs.String("between-matches", "", "what the server does between matches: exit or reset")
	readiness := fs.String("readiness", "", "how the server says it is ready: probe or api, or for an image file (it writes .arena/ready)")
	dataPath := fs.String("data-path", "", "with --image: where the server's volume is, such as /data")
	testClient := fs.String("test-client", "", "an image that joins the game as a player, kept with the build for its check")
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
	if err := o.readFile(); err != nil {
		return o, err
	}
	file := o.file
	if err := file.fill(fs, &env, o.uploadOnly); err != nil {
		return o, err
	}
	o.project = file.projectOr(o.project)
	switch {
	case o.source != "" && o.image != "":
		return o, file.from("image", errors.New("--image and --upload: a build is an image or code, so give one"))
	case o.source == "" && o.image == "":
		return o, errors.New("nothing to deploy: give --upload <bundle or folder> for code or --image <repository:tag>, or upload or image under [build] in " + settingsFile)
	case o.uploadOnly && o.image != "":
		return o, errors.New("--upload-only is for code: an image is in its registry already")
	case o.project == "":
		return o, errNoProject
	case o.parallel < 1:
		return o, errors.New("--parallel is at least 1")
	}
	if err := o.address(); err != nil {
		return o, err
	}
	image := o.image != ""
	s := map[string]any{}
	if len(ports) > 0 {
		list, err := ports.ports(image)
		if err != nil {
			return o, file.from("port", err)
		}
		s["ports"] = list
	}
	if len(ways) > 0 {
		s["transports"] = ways
	}
	if *size != "" {
		switch *size {
		case "s", "m", "l":
			s["size"] = "SIZE_" + strings.ToUpper(*size)
		default:
			return o, file.from("size", fmt.Errorf("--size %q: a server is s, m or l", *size))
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
		return o, file.from("between-matches", fmt.Errorf("--between-matches %q: exit or reset", *between))
	}
	switch {
	case *readiness == "":
	case *readiness == "probe", *readiness == "api", *readiness == "file" && image:
		s["readiness"] = "READINESS_" + strings.ToUpper(*readiness)
	case image:
		return o, file.from("readiness", fmt.Errorf("--readiness %q: probe, api or file", *readiness))
	default:
		return o, file.from("readiness", fmt.Errorf("--readiness %q: probe or api", *readiness))
	}
	if *dataPath != "" {
		if !image {
			return o, file.from("data-path", errors.New("--data-path is for an image: code finds its folder in ARENA_DATA_DIR"))
		}
		s["dataPath"] = *dataPath
	}
	if *testClient != "" {
		s["testClient"] = *testClient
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
		return misused(stderr, "deploy", err, deployUsage)
	}
	c, err := newClient(o.api)
	if err != nil {
		return misused(stderr, "deploy", err, "")
	}
	o.file.say(stderr)
	if o.uploadOnly {
		if err := uploadOnly(ctx, c, o, stdout, stderr); err != nil {
			return failed(stderr, "deploy", err)
		}
		return 0
	}
	d, err := deploy(ctx, c, o, stderr)
	if err != nil {
		return failed(stderr, "deploy", err)
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(d)
	} else {
		_, _ = fmt.Fprintln(stdout, d.Build.ID)
		if code := d.Build.Code; code != nil {
			_, _ = fmt.Fprintf(stdout, "  code     %s (sha256 %s)\n", code.CodeVersionID, code.Sha256)
		} else {
			_, _ = fmt.Fprintf(stdout, "  image    %s (%s)\n", d.Build.Repotag, d.Build.Digest)
		}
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

// deploy adds the image, or the code once it is uploaded, as a build and, with wait, follows its check.
func deploy(ctx context.Context, c *client, o deployOptions, log io.Writer) (*buildDetail, error) {
	req := map[string]any{}
	framework := o.framework
	if o.image != "" {
		req["repotag"] = o.image
		if framework == "none" {
			framework = ""
		}
	} else {
		u, err := sendCode(ctx, c, o, log)
		if err != nil {
			return nil, err
		}
		req["code"] = map[string]string{"codeVersionId": u.CodeVersionID}
		framework = u.Framework
	}
	if framework != "" {
		o.settings["framework"] = framework
		_, _ = fmt.Fprintf(log, "on FluxArena's framework, %s\n", framework)
	}
	if len(o.settings) > 0 {
		req["settings"] = o.settings
	}
	if o.settingsFrom != "" {
		req["env"] = o.settingsFrom
	}
	var added struct {
		Build    buildDetail `json:"build"`
		Existing bool        `json:"existing"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(o.project)+"/builds", req, &added); err != nil {
		return nil, fmt.Errorf("add the build: %w", err)
	}
	d := &added.Build
	id := d.Build.ID
	how := "added"
	if added.Existing {
		how = "was added before, with the same settings"
	}
	if o.wait && d.Check == nil {
		how += "; waiting for its check: " + checkStarts
	}
	_, _ = fmt.Fprintf(log, "%s %s\n", id, how)
	if d.Check == nil {
		_, _ = fmt.Fprintf(log, "to release it: arena release %s --env staging\n", id)
	}
	if !o.wait {
		return d, nil
	}
	d, err := follow(ctx, o.waitTimeout, log, d, func(d *buildDetail) bool {
		return d.Check != nil && d.Check.State != "STATE_RUNNING" && d.Check.State != ""
	}, func(ctx context.Context) (*buildDetail, error) {
		var got struct {
			Build buildDetail `json:"build"`
		}
		err := c.call(ctx, http.MethodGet, "/v1/projects/"+url.PathEscape(o.project)+"/builds/"+url.PathEscape(id), nil, &got)
		return &got.Build, err
	})
	switch {
	case errors.Is(err, errStopped) && d.Check == nil:
		return d, fmt.Errorf("%w: %s is added, and its check has not started: %s", err, id, checkStarts)
	case errors.Is(err, errStopped):
		return d, fmt.Errorf("%w: %s is added and its check goes on. Run the same command again to follow it", err, id)
	case errors.Is(err, errWaitOver) && d.Check == nil:
		return d, fmt.Errorf("the check had not started after %s: %s (the build is %s)", o.waitTimeout, checkStarts, id)
	case errors.Is(err, errWaitOver):
		return d, fmt.Errorf("the check had not ended after %s (the build is %s). Run the same command again to follow it", o.waitTimeout, id)
	case err != nil:
		return d, fmt.Errorf("%s is added, but its check cannot be followed: %w", id, err)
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
