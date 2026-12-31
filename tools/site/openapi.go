package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// spec is one of the contract's specifications, and the page it makes.
type spec struct{ slug, file, title, lead string }

var specs = []spec{
	{"contract-agent-api", "contract/openapi/agent.yaml", "The Arena Contract: agent API", "The calls your game server makes to FluxArena's agent beside it. " +
		"On our [Go framework](../../docs/framework.md) you make none of them yourself. [Any language or image](../../docs/game-server.md#the-arena-contract) tells in which order they come."},
	{"contract-control-api", "contract/openapi/control.yaml", "The Arena Contract: control API", "The calls a game server of level 2 or more answers, so that the agent can ask it to drain, end a match or kick a player. " +
		"A game of level 0 or 1 needs none of them."},
}

// api reads a specification in the order it is written in, which is the order it is best read in.
type api struct{ doc *yaml.Node }

func get(n *yaml.Node, keys ...string) *yaml.Node {
	for _, k := range keys {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == k {
				next = n.Content[i+1]
			}
		}
		n = next
	}
	return n
}

func value(n *yaml.Node, keys ...string) string {
	if n = get(n, keys...); n != nil {
		return n.Value
	}
	return ""
}

// each calls f with a mapping's keys and values, in their order.
func each(n *yaml.Node, f func(key string, v *yaml.Node)) {
	if n == nil || n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		f(n.Content[i].Value, n.Content[i+1])
	}
}

func list(n *yaml.Node) []*yaml.Node {
	if n == nil {
		return nil
	}
	return n.Content
}

// follow is what a $ref leads to, with the name of the schema it is, if any.
func (a api) follow(n *yaml.Node) (*yaml.Node, string) {
	ref := value(n, "$ref")
	if ref == "" {
		return n, ""
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	name := ""
	if len(parts) == 3 && parts[1] == "schemas" {
		name = parts[2]
	}
	return get(a.doc, parts...), name
}

// inner is what the specifications say to FluxArena's own people: where a decision or a design stands.
var inner = regexp.MustCompile(`\s*\((?:arena plan|FluxArena Architecture|milestone)[^)]*\)`)

func prose(s string) string { return strings.TrimSpace(inner.ReplaceAllString(s, "")) }

// reference is a specification as a page of Markdown: its calls by group, each with its fields and a sample, then its types.
func reference(root string, sp spec) (string, error) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(sp.file))) //nolint:gosec // this repository's
	if err != nil {
		return "", err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	a := api{doc.Content[0]}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n\nVersion %s, made from the specification, [`%s`](%s): give that file to a tool that writes a client for your language. "+
		"Clients in Go, TypeScript and C# stand [beside it](..).\n", sp.title, sp.lead, value(a.doc, "info", "version"), sp.file, filepath.Base(sp.file))

	b.WriteString("\n| Call | What |\n| --- | --- |\n")
	each(get(a.doc, "paths"), func(path string, item *yaml.Node) {
		each(item, func(verb string, op *yaml.Node) {
			call := strings.ToUpper(verb) + " /v1" + path
			fmt.Fprintf(&b, "| [`%s`](#%s) | %s |\n", call, slugs{}.of(call), cell(prose(value(op, "summary"))))
		})
	})

	for _, tag := range list(get(a.doc, "tags")) {
		name := value(tag, "name")
		fmt.Fprintf(&b, "\n## %s\n", strings.ToUpper(name[:1])+name[1:])
		if d := value(tag, "description"); d != "" {
			fmt.Fprintf(&b, "\n%s\n", prose(d))
		}
		var failed error
		each(get(a.doc, "paths"), func(path string, item *yaml.Node) {
			each(item, func(verb string, op *yaml.Node) {
				if tags := list(get(op, "tags")); len(tags) > 0 && tags[0].Value == name && failed == nil {
					failed = a.operation(&b, strings.ToUpper(verb), "/v1"+path, op)
				}
			})
		})
		if failed != nil {
			return "", failed
		}
	}

	b.WriteString("\n## Types\n")
	each(get(a.doc, "components", "schemas"), func(name string, s *yaml.Node) {
		fmt.Fprintf(&b, "\n### %s\n\n%s\n", name, prose(value(s, "description")))
		a.fields(&b, s)
		if get(s, "properties") == nil {
			if notes := a.notes(s); notes != "" {
				fmt.Fprintf(&b, "\n%s: %s.\n", a.kind(s), notes)
			}
		}
	})
	b.WriteString("\n## About this version\n\n" + prose(value(a.doc, "info", "description")) + "\n")
	return b.String(), nil
}

func (a api) operation(b *strings.Builder, verb, path string, op *yaml.Node) error {
	fmt.Fprintf(b, "\n### %s %s\n\n**%s**\n", verb, path, prose(value(op, "summary")))
	if c := value(op, "x-capability"); c != "" {
		if c == "level 2" {
			b.WriteString("\nEvery game of level 2 answers it.\n")
		} else {
			fmt.Fprintf(b, "\nFor a game that declares the capability `%s`.\n", c)
		}
	}
	if d := prose(value(op, "description")); d != "" {
		fmt.Fprintf(b, "\n%s\n", d)
	}

	query := []string{}
	if params := list(get(op, "parameters")); len(params) > 0 {
		b.WriteString("\n| Parameter | Type | What |\n| --- | --- | --- |\n")
		for _, p := range params {
			p, _ = a.follow(p)
			schema := get(p, "schema")
			needed := ""
			if value(p, "required") == "true" {
				needed = ", required"
			}
			fmt.Fprintf(b, "| `%s` | %s, in the %s%s | %s |\n", value(p, "name"), a.kind(schema), value(p, "in"), needed, cell(prose(value(p, "description"))))
			switch value(p, "in") {
			case "query":
				query = append(query, fmt.Sprintf("%s=%v", value(p, "name"), a.sample(value(p, "name"), schema)))
			case "path":
				path = strings.ReplaceAll(path, "{"+value(p, "name")+"}", fmt.Sprint(a.sample(value(p, "name"), schema)))
			}
		}
	}

	kind, body := "", (*yaml.Node)(nil)
	each(get(op, "requestBody", "content"), func(k string, v *yaml.Node) { kind, body = k, get(v, "schema") })
	if body != nil {
		s, name := a.follow(body)
		of := a.kind(body)
		if name == "" && get(s, "properties") != nil {
			of = "`" + kind + "`"
		}
		fmt.Fprintf(b, "\n**Request body:** %s. %s\n", of, prose(value(op, "requestBody", "description")))
		a.fields(b, s)
	}
	if len(query) > 0 {
		path += "?" + strings.Join(query, "&")
	}
	switch kind {
	case "application/json":
		sample, err := a.json("", body)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "\n```http\n%s %s\nContent-Type: application/json\n\n%s\n```\n", verb, path, sample)
	case "application/x-ndjson":
		line, err := json.Marshal(a.sample("", get(body, "contentSchema")))
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "\n```http\n%s %s\nContent-Type: %s\n\n%s\n```\n", verb, path, kind, line)
	default:
		fmt.Fprintf(b, "\n```http\n%s %s\n```\n", verb, path)
	}

	b.WriteString("\n| Answer | What | Body |\n| --- | --- | --- |\n")
	var answer *yaml.Node
	each(get(op, "responses"), func(status string, r *yaml.Node) {
		r, _ = a.follow(r)
		of := "none"
		each(get(r, "content"), func(k string, v *yaml.Node) {
			if of = "`" + k + "`"; k == "application/json" {
				if of = a.kind(get(v, "schema")); status[0] == '2' {
					answer = get(v, "schema")
				}
			}
		})
		if status = "`" + status + "`"; status == "`default`" {
			status = "Any other"
		}
		fmt.Fprintf(b, "| %s | %s | %s |\n", status, cell(prose(value(r, "description"))), of)
	})
	if answer == nil {
		return nil
	}
	if get(answer, "$ref") == nil {
		a.fields(b, answer)
	}
	sample, err := a.json("", answer)
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "\n```json\n%s\n```\n", sample)
	return nil
}

// fields is the table of an object's fields; those of an object without a name follow it, as error.code.
func (a api) fields(b *strings.Builder, s *yaml.Node) {
	if get(s, "properties") == nil {
		return
	}
	b.WriteString("\n| Field | Type | What |\n| --- | --- | --- |\n")
	a.rows(b, "", s)
}

func (a api) rows(b *strings.Builder, prefix string, s *yaml.Node) {
	var needed []string
	for _, r := range list(get(s, "required")) {
		needed = append(needed, r.Value)
	}
	each(get(s, "properties"), func(name string, f *yaml.Node) {
		must := ""
		if slices.Contains(needed, name) {
			must = ", required"
		}
		to, ref := a.follow(f)
		what := prose(value(f, "description"))
		if value(f, "type") == "array" && what == "" {
			to, _ = a.follow(get(f, "items"))
			what = prose(value(to, "description"))
		}
		if ref != "" && what == "" && value(to, "type") != "object" {
			what = prose(value(to, "description"))
		}
		if what == "" {
			what = plainly[name]
		}
		if notes := a.notes(f); notes != "" {
			what = strings.TrimSpace(what + " " + strings.ToUpper(notes[:1]) + notes[1:] + ".")
		}
		if what == "" {
			what = "—"
		}
		fmt.Fprintf(b, "| `%s%s` | %s%s | %s |\n", prefix, name, a.kind(f), must, cell(what))
		if ref == "" {
			a.rows(b, prefix+name+".", f)
		}
	})
}

// plainly says what a field is where the specification leaves it to its name.
var plainly = map[string]string{"matchId": "The match's ID.", "playerId": "The player's ID.", "viewerId": "The spectator's ID.", "partyId": "The party the player queued with.",
	"team": "The player's team, in a match with teams.", "slotId": "The server's ID.", "roomId": "The room's ID.", "region": "The region the server is in.",
	"mode": "The match's mode.", "map": "The match's map.", "allocatedAt": "When the server got the match.", "startedAt": "When the match started.", "ok": "Whether the player may join.",
	"durationS": "How long the match ran, in seconds.", "ts": "When it happened.", "msg": "The line's text.", "name": "The event's name.", "draining": "Whether the server takes no more matches.",
	"schema": "The shape of the body.", "rooms": "Rooms in the process now.", "players": "Players in it now.", "roomsFree": "Rooms free now.", "roomsMax": "The most rooms the process hosts.",
	"status": "How the process is.", "reason": "Why.", "message": "The notice's text.", "severity": "How urgent it is.", "port": "The port to connect to.", "token": "What the spectator shows.",
	"delayS": "How far behind the match they watch, in seconds.", "version": "The configuration's version.", "certPath": "The certificate's file.", "keyPath": "The key's file.",
	"applied": "Whether the game took it over.", "match": "The match it belongs to.", "end": "The match is to end now."}

// kind is a schema's type in words, with a link to one that has a name.
func (a api) kind(s *yaml.Node) string {
	if _, name := a.follow(s); name != "" {
		return fmt.Sprintf("[%s](#%s)", name, strings.ToLower(name))
	}
	switch t := value(s, "type"); t {
	case "":
		return "any JSON"
	case "array":
		return "list of " + a.kind(get(s, "items"))
	case "string":
		if value(s, "format") == "date-time" {
			return "time (RFC 3339)"
		}
		if value(s, "contentMediaType") == "application/octet-stream" {
			return "bytes"
		}
		return t
	case "object":
		if value(s, "additionalProperties", "type") == "string" {
			return "object of strings"
		}
		return t
	default:
		return t
	}
}

// notes are a schema's limits, in words.
func (a api) notes(s *yaml.Node) string {
	var out []string
	if e := list(get(s, "enum")); len(e) > 0 {
		var names []string
		for _, v := range e {
			names = append(names, "`"+v.Value+"`")
		}
		out = append(out, "one of "+strings.Join(names, ", "))
	}
	low, high := value(s, "minimum"), value(s, "maximum")
	switch {
	case low != "" && high != "":
		out = append(out, low+" to "+high)
	case low != "" && low != "0":
		out = append(out, "at least "+low)
	}
	if d := value(s, "default"); d != "" {
		out = append(out, "`"+d+"` when left out")
	}
	if p := value(s, "pattern"); p != "" {
		out = append(out, "matches `"+p+"`")
	}
	return strings.Join(out, "; ")
}

// samples are values for fields whose schema says nothing a sample could be made of. The contract gives IDs these forms.
var samples = map[string]any{"matchId": "m_01JD8Z6Q4K", "playerId": "p_9c1", "viewerId": "p_9c1", "partyId": "pa_17", "slotId": "slot_7f3", "roomId": "room_1",
	"seat": "<seat token>", "matchToken": "<signed, expires with the match>", "token": "<token>", "team": 1, "region": "eu-central", "mode": "ranked-3v3", "map": "harbor",
	"build": "arena-server:1.8.2", "port": 23411, "containerPort": 7001, "level": 1, "contract": "1.7", "sdk": "go/1.4.0", "maxDurationS": 1800, "durationS": 462, "players": 2,
	"heartbeatMs": 5000, "seq": 7, "next": 1, "after": 0, "wait": 30, "msg": "round 2 started", "message": "The server restarts in 5 minutes", "name": "boss-defeated", "version": "12",
	"tickMs": 4.2, "tickMsP99": 7.5, "cpu": 0.35, "roomsFree": 2, "roomsMax": 5, "rooms": 1, "deadlineS": 600, "delayS": 30, "banS": 0, "ttlS": 600, "expiresAtHeight": 2140000,
	"certPath": "/data/.arena/tls/cert.pem", "keyPath": "/data/.arena/tls/key.pem", "matches": 5, "max": 5, "controlPort": 7071, "s": 30, "since": "11", "accepted": []any{}, "capabilities": []any{"match.end"},
	"commands": []any{}, "reason": "completed", "secretPath": "/data/.arena/secret"}

// objects are samples of objects whose fields are the game's own.
var objects = map[string]any{"attrs": ordered{{"skill", 1840}}, "config": ordered{{"rounds", 5}}, "settings": ordered{{"rounds", 5}}, "props": ordered{{"level", 3}},
	"fields": ordered{{"round", 2}}, "secrets": ordered{{"API_KEY", "<secret>"}},
	"results": ordered{{"players", []any{ordered{{"playerId", "p_9c1"}, {"place", 1}, {"score", 12}}}}}}

// notHere is what the specifications say of a field that is only there in some cases: a sample of the usual one has it not.
var notHere = regexp.MustCompile(`Absent (?:otherwise|for)|, when `)

var suchAs = regexp.MustCompile("[Ss]uch as `([^`]+)`")

// sample is a value the schema allows. TestSamples holds each to its schema.
func (a api) sample(name string, s *yaml.Node) any {
	description := value(s, "description")
	s, _ = a.follow(s)
	if ex := list(get(s, "examples")); len(ex) > 0 && samples[name] == nil {
		return ex[0].Value
	}
	if e := list(get(s, "enum")); len(e) > 0 {
		if len(e) > 1 && e[0].Value == "off" {
			return e[1].Value
		}
		return e[0].Value
	}
	kind := value(s, "type")
	if m := suchAs.FindStringSubmatch(description); m != nil && kind == "string" {
		return m[1]
	}
	switch kind {
	case "object", "":
		if v := objects[name]; v != nil && get(s, "properties") == nil {
			return v
		}
		out := ordered{}
		each(get(s, "properties"), func(k string, f *yaml.Node) {
			to, _ := a.follow(f)
			if !notHere.MatchString(strings.Join(strings.Fields(value(f, "description")+" "+value(to, "description")), " ")) {
				out = append(out, field{k, a.sample(k, f)})
			}
		})
		return out
	case "array":
		if v, ok := samples[name].([]any); ok {
			return v
		}
		return []any{a.sample("", get(s, "items"))}
	case "boolean":
		return name == "ok" || name == "applied"
	}
	if value(s, "format") == "date-time" {
		return "2026-12-31T18:04:05Z"
	}
	if v, ok := samples[name]; ok {
		if _, isText := v.(string); isText == (kind == "string") {
			return v
		}
	}
	if kind == "string" {
		return "..."
	}
	for _, k := range []string{"default", "minimum"} {
		if v, err := strconv.Atoi(value(s, k)); err == nil {
			return v
		}
	}
	return 1
}

func (a api) json(name string, s *yaml.Node) (string, error) {
	b, err := json.MarshalIndent(a.sample(name, s), "", "  ")
	return unescape.Replace(string(b)), err
}

// unescape undoes what encoding/json does for HTML: this is a sample, escaped where it is shown.
var unescape = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&")

// ordered is an object whose fields stay in the specification's order.
type ordered []field

type field struct {
	name  string
	value any
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteByte('{')
	for i, f := range o {
		k, err := json.Marshal(f.name)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(f.value)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}
