package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/runonflux/arena-oss/agent/comms"
	"github.com/runonflux/arena-oss/dev"
	"github.com/runonflux/arena-oss/dev/platform"
)

// `arena dev` (arena plan P2.5-arena-dev; package dev): a game on the studio's own computer, with no account and no Docker.

const devUsage = "usage: arena dev [folder] [--cmd \"<command>\"] [--page <folder>] [--port <n>] [--players <n>] [--min-players <n> [--start-after <time>]]\n" +
	"                 [--late-join [--max-players <n>]] [--transport <type>[:/path]]... [--match-port <protocol>[:<name>]]... [--matches <n>]\n" +
	"                 [--max-match <time>] [--leaderboard <name>:<order>:<source>:<reset>]... [--live-config <file>] [--env KEY=VALUE]... [--bots <n> --bot-cmd \"<command>\"] [--no-watch] [--json] [--exit-after <n>] [--timeout <time>]"

// devRun is dev.Run, but in tests.
var devRun = dev.Run

// wayList is the repeatable --transport of arena dev, and matchPortList its --match-port.
// boardList is its --leaderboard.
type (
	wayList       []platform.Way
	matchPortList []platform.Port
	boardList     []platform.Board
)

func (l *boardList) String() string { return fmt.Sprint([]platform.Board(*l)) }

func (l *boardList) Set(v string) error {
	b, err := platform.ParseBoard(v)
	if err == nil && slices.ContainsFunc(*l, func(x platform.Board) bool { return x.Name == b.Name }) {
		err = fmt.Errorf("two leaderboards named %s", b.Name)
	}
	if err == nil {
		*l = append(*l, b)
	}
	return err
}

// reach is --voice's and --text's value.
type reach comms.Mode

func (r *reach) String() string { return string(*r) }

func (r *reach) Set(v string) error {
	if m := comms.Mode(v); m != comms.Off && m != comms.Team && m != comms.All {
		return fmt.Errorf("%q: write off, team or all", v)
	}
	*r = reach(v)
	return nil
}

func (l *wayList) String() string { return fmt.Sprint([]platform.Way(*l)) }

func (l *wayList) Set(v string) error {
	w, err := platform.ParseWay(v)
	if err == nil {
		*l = append(*l, w)
	}
	return err
}

func (l *matchPortList) String() string { return fmt.Sprint([]platform.Port(*l)) }

func (l *matchPortList) Set(v string) error {
	protocol, name, _ := strings.Cut(v, ":")
	if !slices.Contains([]string{"udp", "tcp", "both", "ws"}, protocol) {
		return fmt.Errorf("%q: write udp, tcp, both or ws, and :<name>", v)
	}
	if name == "" {
		name = "game"
		if len(*l) > 0 {
			name = fmt.Sprintf("port%d", len(*l)+1)
		}
	}
	*l = append(*l, platform.Port{Name: name, Protocol: protocol})
	return nil
}

func parseDev(args []string, stdout, stderr io.Writer) (dev.Options, error) {
	fs := flag.NewFlagSet("arena dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := dev.Options{Dir: ".", Out: stdout, Log: stderr}
	var env envList
	var ways wayList
	var ports matchPortList
	var boards boardList
	m := &o.Matchmaking
	fs.StringVar(&o.Cmd, "cmd", "", "the command that starts the server, for one that is no Go main package; run in the folder")
	fs.StringVar(&o.Page, "page", "", "the folder of the game's own page (index.html), which each player opens")
	fs.IntVar(&o.Port, "port", dev.DefaultPort, "the port of arena dev's page and API")
	fs.IntVar(&m.Players, "players", platform.DefaultPlayers, "a full match, which starts at once")
	fs.IntVar(&m.MinPlayers, "min-players", 0, "enough players once the first has waited --start-after")
	fs.DurationVar(&m.StartAfter, "start-after", 0, "how long the first player waits for more than --min-players")
	fs.BoolVar(&m.LateJoin, "late-join", false, "let later players into a match that runs")
	fs.IntVar(&m.MaxPlayers, "max-players", 0, "the most players of a match with --late-join (default: any number)")
	fs.Var(&boards, "leaderboard", "a leaderboard of the game, <name>[:<highest|lowest|sum>[:<match_score|match_wins|player>[:<never|weekly|monthly>]]] (repeatable)")
	fs.StringVar(&m.LiveConfig, "live-config", "", "a file with a JSON object, the game's live config; change it while the game runs")
	fs.Var((*reach)(&m.Voice), "voice", "whom a match's voice reaches: off, team or all; a match has no teams here, so team is everyone")
	fs.Var((*reach)(&m.Text), "text", "whom a match's text reaches, as --voice")
	fs.Var(&ways, "transport", "a way players connect: webtransport:/path, ws:/path, udp or tcp-tls, in the order they try them (repeatable); on our framework webtransport:/play and ws:/play when left out, else udp")
	fs.Var(&ports, "match-port", "a port each match has, <udp|tcp|both|ws>[:<name>], in order (repeatable; default one, both:game)")
	fs.IntVar(&o.Matches, "matches", 0, "matches the server runs at once (default: what the server says, up to 5)")
	fs.DurationVar(&o.MaxMatch, "max-match", platform.DefaultMaxMatch, "the longest a match may run")
	fs.Var(&env, "env", "an environment variable of the server, KEY=VALUE (repeatable)")
	fs.IntVar(&o.Bots, "bots", 0, "how many copies of --bot-cmd play")
	fs.StringVar(&o.BotCmd, "bot-cmd", "", "the command that plays as one player; run in the folder with ARENA_API, ARENA_CLIENT_KEY, ARENA_QUEUE and ARENA_BOT")
	fs.BoolVar(&o.NoWatch, "no-watch", false, "do not build again when a file changes")
	fs.BoolVar(&o.JSON, "json", false, "print one event a line as JSON, and the server's log on the error output")
	fs.IntVar(&o.ExitAfter, "exit-after", 0, "stop after this many matches: exit code 0 when all ended by themselves, 1 at the first thing that goes wrong")
	fs.DurationVar(&o.Timeout, "timeout", 0, "give up after this long, with exit code 1")
	var folders []string // before or after the flags
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return o, err
		}
		if fs.NArg() == 0 {
			break
		}
		folders, rest = append(folders, fs.Arg(0)), fs.Args()[1:]
	}
	if len(folders) > 1 {
		return o, fmt.Errorf("one folder, not %d: %s", len(folders), strings.Join(folders, " "))
	}
	if len(folders) == 1 {
		o.Dir = folders[0]
	}
	o.Env, o.Ways, o.MatchPorts, m.Boards = env, ways, ports, boards
	switch {
	case m.Players < 1:
		return o, errors.New("--players is 1 or more")
	case m.MinPlayers < 0 || m.MinPlayers > m.Players:
		return o, errors.New("--min-players is 1 to --players")
	case m.StartAfter > 0 && m.MinPlayers == 0:
		return o, errors.New("--start-after goes with --min-players")
	case m.StartAfter < 0 || o.Timeout < 0 || o.ExitAfter < 0:
		return o, errors.New("--start-after, --timeout and --exit-after are not below 0")
	case m.MaxPlayers != 0 && !m.LateJoin:
		return o, errors.New("--max-players goes with --late-join: without it a match has --players at most")
	case m.MaxPlayers != 0 && m.MaxPlayers < m.Players:
		return o, errors.New("--max-players is --players or more")
	case o.Matches < 0:
		return o, errors.New("--matches is 1 or more")
	case o.MaxMatch <= 0:
		return o, errors.New("--max-match is above 0")
	case o.Bots < 0 || o.Bots > 0 != (o.BotCmd != ""):
		return o, errors.New("--bots <n> and --bot-cmd \"<command>\" go together")
	}
	if o.Cmd == "" {
		o.Framework = func(ctx context.Context) bool {
			f, err := frameworkOf(ctx, o.Dir)
			return err == nil && f != ""
		}
	}
	return o, nil
}

func runDev(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseDev(args, stdout, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "arena dev: %v\n%s\n", err, devUsage)
		return 2
	}
	ok, err := devRun(ctx, o)
	switch {
	case err != nil:
		_, _ = fmt.Fprintln(stderr, "arena dev:", err)
		return 2
	case !ok:
		return 1
	}
	return 0
}
