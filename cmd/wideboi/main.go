// Command wideboi is a scrolling tiling terminal multiplexer for CLI agents.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/lmorchard/wideboi/internal/client"
	"github.com/lmorchard/wideboi/internal/commands"
	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/hostterm"
	"github.com/lmorchard/wideboi/internal/keys"
	"github.com/lmorchard/wideboi/internal/logger"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server"
	"github.com/lmorchard/wideboi/internal/transport"
	"github.com/lmorchard/wideboi/web"
)

const signalExitMargin = 500 * time.Millisecond

// exitSessionTaken is `wideboi server`'s status when another server
// already holds the session. A spawning plain wideboi reads it to
// attach instead of reporting a failure (#86). 1 is any other error;
// 128+n is a signal.
const exitSessionTaken = 3

// Stamped by the linker at build time; see LDFLAGS in the Makefile.
// The defaults are what an unstamped `go build` produces, and saying
// so is more useful than an empty string.
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

type cliOptions struct {
	subcommand     string
	subcommandArgs []string
	// globalArgs are the flags before split/send/capture/close/wait: what
	// split passes to a server it auto-spawns.
	globalArgs  []string
	flags       config.ConfigFlags
	showVer     bool
	showHelp    bool
	jsonOut     bool
	trafficOut  bool
	classifyOut bool
	tailLines   int
	// ownerFD is the inherited connection a spawning plain wideboi owns
	// this server through, or -1. Internal: see spawnServer.
	ownerFD int
	// resumeCheckpoint makes a server rebuild its session from the
	// checkpoint on disk instead of launching a fresh layout. Internal:
	// see runServerWith and resumeArgs.
	resumeCheckpoint bool
	// follow is attach --follow[=ID]; followReadOnly is --read-only,
	// which needs --follow. Both are client-local (#329).
	follow         followFlag
	followReadOnly bool
}

// followFlag parses --follow and --follow=ID. Bare --follow asks the
// server for the first other attached client; =ID names one, from
// `wideboi status`. It is a boolean flag so --follow does not swallow
// the following subcommand.
type followFlag struct {
	set bool
	id  int
}

func (f *followFlag) String() string {
	if !f.set {
		return ""
	}
	if f.id == 0 {
		return "first"
	}
	return strconv.Itoa(f.id)
}

func (f *followFlag) IsBoolFlag() bool { return true }

func (f *followFlag) Set(s string) error {
	switch s {
	case "", "true":
		f.set, f.id = true, 0
		return nil
	}
	id, err := strconv.Atoi(s)
	if err != nil || id <= 0 {
		return fmt.Errorf("want a positive client id from `wideboi status`, got %q", s)
	}
	f.set, f.id = true, id
	return nil
}

func newFlagSet(opts *cliOptions) *flag.FlagSet {
	fs := flag.NewFlagSet("wideboi", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&opts.flags.ConfigFile, "c", "", "path to TOML configuration file")
	fs.StringVar(&opts.flags.ConfigFile, "config", "", "path to TOML configuration file")
	fs.StringVar(&opts.flags.Layout, "l", "", "layout strategy: cards or scroll")
	fs.StringVar(&opts.flags.Layout, "layout", "", "layout strategy: cards or scroll")
	fs.StringVar(&opts.flags.Prefix, "p", "", "prefix key, e.g. ctrl+b, ctrl+space")
	fs.StringVar(&opts.flags.Prefix, "prefix", "", "prefix key, e.g. ctrl+b, ctrl+space")
	fs.StringVar(&opts.flags.Socket, "s", "", "unix domain socket path")
	fs.StringVar(&opts.flags.Socket, "socket", "", "unix domain socket path")
	fs.StringVar(&opts.flags.Session, "L", "", "session name")
	fs.StringVar(&opts.flags.Session, "session", "", "session name")
	fs.StringVar(&opts.flags.Websocket, "websocket", "", "address for websocket server (e.g. \"127.0.0.1:8080\")")
	fs.StringVar(&opts.flags.WebsocketToken, "websocket-token", "", "token required for websocket connections")
	fs.BoolVar(&opts.flags.DisableTLS, "disable-tls", false, "disable TLS/HTTPS for web server (use unencrypted HTTP/WS)")
	fs.BoolVar(&opts.flags.TLS, "tls", false, "enable TLS/HTTPS for web server (enabled by default)")
	fs.StringVar(&opts.flags.TLSCert, "tls-cert", "", "path to TLS certificate PEM file")
	fs.StringVar(&opts.flags.TLSKey, "tls-key", "", "path to TLS private key PEM file")
	fs.StringVar(&opts.flags.Shell, "shell", "", "shell executable path")
	fs.BoolVar(&opts.flags.DisableAutoCleanup, "disable-auto-cleanup", false, "disable automatic cleanup of logs and session artifacts on clean exit")
	fs.BoolVar(&opts.flags.DisableClipboard, "disable-clipboard", false, "ignore clipboard writes (OSC 52) from programs in panes")
	fs.BoolVar(&opts.flags.EndSessionOnOwnerLoss, "end-session-on-owner-loss", false, "end the session when its owning terminal hangs up or the owner dies without detaching")
	fs.BoolVar(&opts.flags.AllowNested, "allow-nested", false, "allow running nested wideboi sessions inside an existing session")
	fs.StringVar(&opts.flags.Notifications, "notifications", "", "desktop notifications: auto (default), osc9, osc99, bell, off")
	fs.StringVar(&opts.flags.HostStatus, "host-status", "", "host terminal status via OSC 7501: auto (default), off")
	fs.BoolVar(&opts.flags.TrustProject, "trust-project", false, "trust project configuration (.wideboi.toml) to execute commands and security settings")
	fs.IntVar(&opts.ownerFD, "owner-fd", -1, "internal: inherited owner connection")
	fs.BoolVar(&opts.resumeCheckpoint, "resume-checkpoint", false, "internal: rebuild the session from its checkpoint")
	fs.Var(&opts.follow, "follow", "attach and mirror another client's focus and scroll: --follow for the first other client, --follow=ID for one")
	fs.BoolVar(&opts.followReadOnly, "read-only", false, "with --follow: observe without sending input")
	fs.BoolVar(&opts.showVer, "v", false, "display version and build information")
	fs.BoolVar(&opts.showVer, "version", false, "display version and build information")
	fs.BoolVar(&opts.showHelp, "h", false, "show help and usage information")
	fs.BoolVar(&opts.showHelp, "help", false, "show help and usage information")
	fs.BoolVar(&opts.jsonOut, "json", false, "output JSON instead of a table (status only)")
	fs.BoolVar(&opts.trafficOut, "traffic", false, "show per-client pane traffic (status only)")
	fs.IntVar(&opts.tailLines, "tail", 0, "show each pane's last N lines (status only)")
	fs.BoolVar(&opts.classifyOut, "classify", false, "classify each pane as idle, busy, waiting, done, or error (status only)")
	return fs
}

func parseCLI(args []string) (cliOptions, error) {
	var opts cliOptions
	fs := newFlagSet(&opts)

	valueFlags := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			return
		}
		valueFlags["-"+f.Name] = true
		valueFlags["--"+f.Name] = true
	})

	var flagArgs []string
	skipNext := false

	for i := 0; i < len(args); i++ {
		if skipNext {
			flagArgs = append(flagArgs, args[i])
			skipNext = false
			continue
		}
		arg := args[i]
		if opts.subcommand == "" && (arg == "split" || arg == "send" || arg == "capture" || arg == "dump-pane" || arg == "pipe-pane" || arg == "close" || arg == "wait" || arg == "upgrade-server" || arg == "web" || arg == "prompt" || arg == "palette" || arg == "trust" || arg == "untrust" || arg == "rename-pane" || arg == "move-pane" || arg == "show-clipboard" || arg == "set-pane-status" || arg == "hook-status" || arg == "wait-output" || arg == "wait-status" || arg == "events") {
			opts.subcommand = arg
			opts.subcommandArgs = args[i+1:]
			opts.globalArgs = append([]string(nil), flagArgs...)
			break
		}
		if opts.subcommand == "" && (arg == "server" || arg == "attach" || arg == "kill-session" || arg == "forget" || arg == "status" || arg == "cleanup" || arg == "version" || arg == "help" || arg == "desktop") {
			opts.subcommand = arg
			continue
		}
		if opts.subcommand == "" && (arg == "ls" || arg == "list-sessions") {
			opts.subcommand = "ls"
			continue
		}
		flagArgs = append(flagArgs, arg)
		if valueFlags[arg] {
			skipNext = true
		}
	}

	if err := fs.Parse(flagArgs); err != nil {
		return opts, err
	}
	if opts.followReadOnly && !opts.follow.set {
		return opts, fmt.Errorf("--read-only applies to a follow; pass --follow[=ID] too")
	}
	if opts.follow.set && opts.subcommand != "" && opts.subcommand != "attach" {
		return opts, fmt.Errorf("--follow applies to attach; drop the %q subcommand or the flag", opts.subcommand)
	}
	if opts.subcommand == "version" {
		opts.showVer = true
	}
	if opts.subcommand == "help" {
		opts.showHelp = true
	}
	return opts, nil
}

func printHelp(w io.Writer) {
	fmt.Fprintf(w, `Usage:
  wideboi [flags]            Start a session in the background and attach to it,
                             or attach to the one already running
  wideboi [flags] server     Start a background server listening on socket
  wideboi [flags] attach     Attach a client to a running server, or
                             resurrect the session from its saved layout
                             when the server is gone
  wideboi [flags] kill-session
                             End the session: close every pane and stop the server
  wideboi [flags] status [--json] [--tail N] [--classify]
                             Show the layout snapshot and pane statuses; --tail also
                             prints each pane's last N lines; --classify adds
                             idle/busy/waiting/done/error per pane
  wideboi [flags] status --traffic [--json]
                             Show pane updates and bytes sent to each client
  wideboi [flags] split [--cwd <dir>] [--after <pane-id>] [--keep] [--label <name>] [command...]
                             Create a pane, optionally run command, and print its ID;
                             --keep retains it, screen and exit code, after it exits;
                             --label names the pane so commands can address it by name
  wideboi [flags] send <pane-id> <text> [--enter|-e]
                             Send input to a pane (literal by default; -e adds Enter;
                             quote text containing spaces)
  wideboi [flags] dump-pane [pane-id] [--scrollback|-S [lines]] [--offset <N>] [--limit|-n <N>] [--count|-c] [--ansi|--plain] [-o <file>]
                             Dump a pane's screen or scrollback (alias: capture)
  wideboi [flags] pipe-pane [pane-id] [-o <file>] [-a|--append]
                             Stream raw PTY output from a pane
  wideboi [flags] close <pane-id>
                             Close a pane using hangup semantics
  wideboi [flags] rename-pane [pane-id] [title]
                             Set or clear a pane's title (uses $WIDEBOI_PANE_ID if omitted;
                             empty title clears override)
  wideboi [flags] set-pane-status <status> [pane-id]
                             Set or clear a pane's status (working, input, done, failed,
                             idle, clear; uses $WIDEBOI_PANE_ID if omitted)
  wideboi [flags] hook-status [--event <name>] [--default <status>] [--waiting-tool <name>]... [--pane <id>] [--strict]
                             Read a hook payload from stdin and write the pane
                             status it calls for; --waiting-tool names a tool
                             whose invocation blocks on the user. An
                             undeliverable status is silent unless --strict
  wideboi [flags] show-clipboard [--json]
                             Print the most recent text a pane copied (OSC 52)
  wideboi [flags] wait [--timeout <duration>] <pane-id>
                             Block until a pane's process exits; exit with its code
                             (124 on timeout). Use split --keep to wait after exit
  wideboi [flags] wait-output [--timeout <dur>] [--lines <N>] <pane-id> <pattern>
                             Block until matching text or regex appears in pane output;
                             emits matched line (124 on timeout)
  wideboi [flags] wait-status [--timeout <dur>] [--until <statuses>] <pane-id> [status]
                             Block until pane transitions to target status (working,
                             input, done, failed, idle); emits status (124 on timeout)
  wideboi [flags] events [--json] [pane-id...]
                             Stream pane-created, pane-closed, status, title and
                             exited events as they happen; --json prints one JSON
                             object per line. Runs until the session ends or it is
                             interrupted.
  wideboi [flags] upgrade-server <binary-path>
                             Upgrade the running server in-place using a new binary
                             without closing panes or dropping processes
  wideboi [flags] web [status|start|stop]
                             Manage session web server (query status, start, or stop)
  wideboi forget [session]   Delete a session's saved layout, so the next
                             attach starts fresh instead of resurrecting it
  wideboi cleanup            Remove logs and sockets from dead sessions
  wideboi ls                 List running sessions and sessions that are
                             dead but resurrectable (alias: list-sessions)
  wideboi desktop            Open the local desktop session manager (desktop build)
  wideboi version            Display version information
  wideboi help               Show this help text

Pane arguments accept a pane ID or a pane label (the name given by
split --label or rename-pane). A numeric argument is the ID; anything
else is looked up as a label, and a label naming more than one pane is
an error listing the pane IDs.

Flags:
  -c, --config <path>    Path to TOML configuration file
                         (default: $XDG_CONFIG_HOME/wideboi/config.toml
                          or ~/.config/wideboi/config.toml)
  -l, --layout <mode>    Starting layout for this client: "cards" (default) or "scroll"
  -p, --prefix <key>     Control mode prefix key: "ctrl+<letter>" or "ctrl+space"
                         (default: "ctrl+b")
  -L, --session <name>   Session to start or attach to (default: "default");
                         its socket is $TMPDIR/wideboi-<uid>/<name>.sock
  -s, --socket <path>    Unix domain socket path, instead of a session name
      --websocket <addr> Address for WebSocket server (e.g. "127.0.0.1:8080")
      --websocket-token <token> Token required for WebSocket connections
      --disable-tls      Disable TLS/HTTPS for web server (use unencrypted HTTP/WS)
      --tls              Enable TLS/HTTPS for web server (enabled by default)
      --tls-cert <path>  Path to TLS certificate PEM file
      --tls-key <path>   Path to TLS private key PEM file
      --shell <path>     Shell executable to launch in panes
                         (default: $SHELL or /bin/sh)
      --disable-auto-cleanup Disable automatic cleanup of logs and artifacts on clean exit
      --disable-clipboard
                         Ignore clipboard writes (OSC 52) from programs in panes
      --end-session-on-owner-loss
                         End the session when the terminal that started it
                         hangs up (default: keep it running, detached)
      --allow-nested     Allow running nested wideboi sessions inside an existing session
      --notifications <mode>
                         Desktop host notifications: auto (default), osc9, osc99, bell, off
      --host-status <mode>
                         Report the focused pane's status to the host terminal with
                         OSC 7501 for rich tab content: auto (default), off
      --follow[=<id>]    With attach: mirror another client's focus and scroll.
                         Without an id, follow the first other attached client
                         (ids come from "wideboi status")
      --read-only        With --follow: observe without sending input
  -v, --version          Print version and exit
  -h, --help             Show this help text and exit

Environment Variables:
  WIDEBOI_LAYOUT         Starting layout for this client ("cards" or "scroll")
  WIDEBOI_PREFIX         Prefix key override (e.g. "ctrl+b")
  WIDEBOI_SESSION        Session name override
  WIDEBOI_ALLOW_NESTED   =1 to allow running nested wideboi sessions inside an existing session
  WIDEBOI_NOTIFICATIONS  Desktop notifications mode: auto, osc9, osc99, bell, off
  WIDEBOI_HOST_STATUS    Host terminal status mode: auto (default), off
  WIDEBOI_WEBSOCKET      Address for WebSocket server (e.g. "127.0.0.1:8080")
  WIDEBOI_TLS            Enable TLS/HTTPS for web server (default true)
  WIDEBOI_DISABLE_TLS    Disable TLS/HTTPS for web server
  WIDEBOI_TLS_CERT       Path to TLS certificate PEM file
  WIDEBOI_TLS_KEY        Path to TLS private key PEM file
  WIDEBOI_SOCK           Socket path override
  WIDEBOI_SHELL          Shell path override
  WIDEBOI_LOG_LEVEL      Log verbosity: trace, debug, info (default), warn, error
  WIDEBOI_AUTO_CLEANUP   Clean dead session artifacts and logs on clean exit (default 1)
  WIDEBOI_CLIPBOARD      Let programs in panes copy to this terminal's clipboard (default 1)
  WIDEBOI_KEEP_SESSION_ON_OWNER_LOSS
                         Keep the session when its terminal hangs up (default 1)
  WIDEBOI_TRAFFIC_TIMING =1 to time server render, patch build and encode (status --traffic)
  WIDEBOI_CPUPROFILE     Path prefix for CPU profiles
                         (<prefix>.server|client.cpu.<pid>.pprof)
  WIDEBOI_MEMPROFILE     Path prefix for memory (allocs) profiles
                         (<prefix>.server|client.mem.<pid>.pprof);
                         both written as the process exits normally
                         (kill-session, detach), so a server's files land
                         after kill-session returns; a signal-ended run
                         leaves an empty CPU file and no memory profile
  SHELL                  Default shell path (when shell is not set in config)
`)
}

func isNestedSession(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv("WIDEBOI") != "" ||
		getenv("LC_WIDEBOI") != "" ||
		getenv("WIDEBOI_PANE_ID") != ""
}

func isAllowNested(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	v := getenv("WIDEBOI_ALLOW_NESTED")
	if v == "" {
		return false
	}
	b, err := config.ParseBoolEnv("WIDEBOI_ALLOW_NESTED", v)
	return err == nil && b
}

func checkNestedSession(opts cliOptions, getenv func(string) string) error {
	if opts.subcommand == "" || opts.subcommand == "attach" || (opts.subcommand == "server" && opts.ownerFD == -1) || opts.subcommand == "desktop" {
		if opts.flags.AllowNested || isAllowNested(getenv) {
			return nil
		}
		if isNestedSession(getenv) {
			return errors.New("already running inside a wideboi session (refusing to nest sessions; use --allow-nested or WIDEBOI_ALLOW_NESTED=1 to force)")
		}
	}
	return nil
}

func main() {
	opts, err := parseCLI(os.Args[1:])
	if err != nil {
		fatal(err)
	}
	if opts.showVer {
		fmt.Printf("wideboi %s (%s, built %s)\n", version, commit, date)
		return
	}
	if opts.showHelp {
		printHelp(os.Stdout)
		return
	}
	if err := checkNestedSession(opts, os.Getenv); err != nil {
		fatal(err)
	}
	if opts.subcommand == "desktop" || opts.subcommand == "" && desktopBuild {
		fatal(runDesktop())
		return
	}

	if opts.flags.PromptTrust == nil && (opts.subcommand == "" || opts.subcommand == "server" || opts.subcommand == "desktop") {
		opts.flags.PromptTrust = defaultPromptTrust(os.Stdin, os.Stderr)
	}

	cfg, bindings, err := config.Load(opts.flags, os.Getenv)
	if err != nil {
		fatal(err)
	}
	cfg.FollowSet = opts.follow.set
	cfg.FollowID = opts.follow.id
	cfg.FollowReadOnly = opts.followReadOnly

	switch opts.subcommand {
	case "server":
		if err := runServerWith(cfg, opts.ownerFD, opts.resumeCheckpoint); errors.Is(err, transport.ErrSessionTaken) {
			fmt.Fprintln(os.Stderr, "wideboi:", err)
			os.Exit(exitSessionTaken)
		} else {
			fatal(err)
		}
	case "attach":
		fatal(runAttach(cfg, bindings))
	case "kill-session":
		fatal(runKillSession(cfg))
	case "forget":
		fatal(runForget(cfg, opts.subcommandArgs, os.Stdout))
	case "upgrade-server":
		if len(opts.subcommandArgs) < 1 {
			fatal(fmt.Errorf("usage: wideboi upgrade-server <path-to-new-binary>"))
		}
		fatal(runUpgradeServer(cfg, opts.subcommandArgs[0]))
	case "status":
		if opts.trafficOut {
			fatal(runTrafficStatus(cfg, opts.jsonOut, os.Stdout))
		} else {
			fatal(runStatusWithTail(cfg, opts.jsonOut, opts.tailLines, opts.classifyOut, os.Stdout))
		}
	case "cleanup":
		fatal(runCleanup(os.Stdout, config.SessionDir()))
	case "ls":
		fatal(runList(os.Stdout))
	case "split":
		fatal(runSplit(cfg, opts.globalArgs, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "prompt":
		fatal(runPrompt(cfg, opts.subcommandArgs, os.Stdin, os.Stdout, os.Stderr))
	case "palette":
		fatal(runPalette(cfg, opts.subcommandArgs, os.Stdin, os.Stdout, os.Stderr))
	case "send":
		fatal(runSend(cfg, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "dump-pane", "capture":
		fatal(runDumpPane(cfg, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "pipe-pane":
		fatal(runPipePane(cfg, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "close":
		fatal(runClose(cfg, opts.subcommandArgs, os.Stderr))
	case "rename-pane":
		fatal(runRenamePane(cfg, opts.subcommandArgs, os.Stderr))
	case "move-pane":
		fatal(runMovePane(cfg, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "set-pane-status":
		fatal(runSetPaneStatus(cfg, opts.subcommandArgs, os.Stderr))
	case "hook-status":
		fatal(runHookStatus(cfg, opts.subcommandArgs, os.Stdin, os.Stderr))
	case "show-clipboard":
		fatal(runShowClipboard(cfg, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "wait":
		code, err := runWait(cfg, opts.subcommandArgs, os.Stderr)
		fatal(err)
		os.Exit(code)
	case "wait-output":
		code, err := runWaitOutput(cfg, opts.subcommandArgs, os.Stdout, os.Stderr)
		fatal(err)
		os.Exit(code)
	case "wait-status":
		code, err := runWaitStatus(cfg, opts.subcommandArgs, os.Stdout, os.Stderr)
		fatal(err)
		os.Exit(code)
	case "events":
		fatal(runEvents(cfg, opts.jsonOut, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "web":
		fatal(runWeb(cfg, opts.subcommandArgs, os.Stdout, os.Stderr))
	case "trust":
		path := ".wideboi.toml"
		if len(opts.subcommandArgs) > 0 {
			path = opts.subcommandArgs[0]
		}
		absPath, hash, err := config.TrustProject(path, os.Getenv)
		fatal(err)
		fmt.Printf("trusted %s (%s)\n", absPath, hash)
	case "untrust":
		path := ".wideboi.toml"
		if len(opts.subcommandArgs) > 0 {
			path = opts.subcommandArgs[0]
		}
		absPath, err := config.UntrustProject(path, os.Getenv)
		fatal(err)
		fmt.Printf("untrusted %s\n", absPath)
	default:
		fatal(run(cfg, bindings))
	}
}

func defaultPromptTrust(stdin io.Reader, stderr io.Writer) func(string, bool) bool {
	return func(path string, hasSensitive bool) bool {
		if !hasSensitive {
			return false
		}
		if file, isFile := stdin.(*os.File); isFile && !term.IsTerminal(file.Fd()) {
			return false
		}
		fmt.Fprintf(stderr, "Project configuration %q contains sensitive settings (startup commands, shell, or network listeners).\n", path)
		fmt.Fprintf(stderr, "Trust and execute this project configuration? [y/N]: ")
		reader := bufio.NewReader(stdin)
		line, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		ans := strings.TrimSpace(strings.ToLower(line))
		return ans == "y" || ans == "yes"
	}
}

// fatal reports err on stderr and exits non-zero.
//
// Deliberately not log.Fatal. logger.Init calls slog.SetDefault, which
// since Go 1.21 also repoints the standard log package at the slog
// handler -- and that handler writes to a file under the runtime dir.
// That redirection is wanted for everything else (log.Printf from
// anywhere writes to stderr, which is live alt-screen real estate while
// wideboi is running, and LESSONS.md records that hazard), but it turned
// the one message a user most needs to see -- "no wideboi server running
// at ...; start one with 'wideboi server'" -- into a silent exit 1.
//
// os.Exit skips deferred closes, which is fine: os.File writes are
// unbuffered, so nothing already logged is lost.
func fatal(err error) {
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "wideboi:", err)
	os.Exit(1)
}

// runServer serves the session on cfg.Socket. ownerFD, when not -1, is
// the inherited connection of the plain wideboi that spawned this
// server and owns the session; see spawnServer.
func runServer(cfg config.Config, ownerFD int) error {
	return runServerWith(cfg, ownerFD, false)
}

// runServerWith is runServer with the internal resume flag: rebuild the
// session from its checkpoint instead of launching a fresh layout.
func runServerWith(cfg config.Config, ownerFD int, resumeCheckpoint bool) (retErr error) {
	f, _ := logger.Init(logger.Path(cfg.Socket, "server"), cfg.LogLevel, true)
	if f != nil {
		defer f.Close()
	}
	defer startProfiles("server")()
	slog.Info("starting wideboi server", "socketPath", cfg.Socket, "ownerFD", ownerFD)

	cwd, _ := os.Getwd()

	// Bound before anything else, so a lost race exits before a single
	// pane spawns. Logged as well as returned: a spawned server's
	// stderr is /dev/null.
	sl, err := transport.NewSocketListener(cfg.Socket)
	if err != nil {
		slog.Error("cannot listen", "err", err)
		return err
	}
	defer sl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A literally-nil interface when there is no owner: a nil
	// *ServerSocketConn stored in it would not compare equal to nil,
	// and NewServer would register it as a client.
	var ownerConn transport.Transport
	var ownerPID uint32
	if ownerFD >= 0 {
		of := os.NewFile(uintptr(ownerFD), "wideboi-owner")
		conn, err := net.FileConn(of)
		// FileConn dups the fd with close-on-exec set. The original
		// has it cleared -- that is how it got here -- so left open
		// it would leak into every pane this server spawns.
		of.Close()
		if err != nil {
			slog.Error("owner connection", "fd", ownerFD, "err", err)
			return fmt.Errorf("owner connection on fd %d: %w", ownerFD, err)
		}
		// The owner is whoever exec'd us, normally this very binary,
		// but a rebuild between its start and our exec can put two
		// builds on the pair. No pane exists yet, so there is no work
		// to protect: leaving instead of serving no-one keeps an
		// unreachable session from lingering (#174).
		peer, err := transport.Handshake(conn)
		if err != nil {
			conn.Close()
			slog.Error("owner failed the protocol handshake; exiting", "ownerPID", peer.PID, "err", err)
			return fmt.Errorf("owner connection: %w", err)
		}
		ownerPID = peer.PID
		sc := transport.NewServerSocketConn(conn, 256)
		sc.RunPumps(ctx)
		ownerConn = sc
	}

	srv := server.NewServer(ownerConn, cfg.Shell, cwd)
	srv.SetSession(cfg.Session, cfg.Socket)
	if path := config.SessionCheckpointPath(cfg.Session); path != "" {
		srv.SetCheckpointPath(path)
	}
	// Sampled first: RestoreState unsets it.
	restored := os.Getenv("WIDEBOI_RESTORE_STATE") != ""
	if err := server.RestoreState(srv); err != nil {
		slog.Error("failed to restore state after upgrade", "err", err)
		return fmt.Errorf("failed to restore state after upgrade: %w", err)
	}
	// An upgrade carries live processes and wins over a checkpoint,
	// which carries none. Only one of them can describe the layout.
	if resumeCheckpoint && !restored {
		if err := resumeFromCheckpoint(srv, cfg.Session); err != nil {
			// Reported, not fatal: a checkpoint that will not load is a
			// stale file, and the user asked for a session, not a file.
			slog.Warn("cannot resurrect session; starting fresh", "session", cfg.Session, "err", err)
			fmt.Fprintf(os.Stderr, "wideboi: cannot resurrect session %q, starting fresh: %v\n", cfg.Session, err)
		}
	}

	srv.SetMacros(cfg.ResolvedMacros())
	var saveMacrosMu sync.Mutex
	srv.SetOnSaveMacros(func(macros []protocol.Macro) {
		saveMacrosMu.Lock()
		defer saveMacrosMu.Unlock()
		macrosPath := config.UserMacrosPath(os.Getenv)
		if err := config.SaveMacrosFile(macrosPath, macros); err != nil {
			slog.Error("saving macros to file", "path", macrosPath, "err", err)
		}
	})
	if os.Getenv("WIDEBOI_TRAFFIC_TIMING") == "1" {
		srv.SetTrafficTiming(true)
	}
	if ownerConn != nil {
		srv.SetOwner(ownerConn)
		srv.SetPeerPID(ownerConn, ownerPID)
	}
	bindings := cfg.Bindings
	if len(bindings) == 0 {
		bindings = keys.Bindings
	}
	srv.SetBindings(keys.ToProtocolList(bindings))
	srv.SetKeepSessionOnOwnerLoss(cfg.KeepSessionOnOwnerLossEnabled)
	srv.SetOnOwnerLost(func() {
		_ = logger.AppendExit(cfg.Socket, "server", "owner lost, session kept", "ownerPID", ownerPID)
	})
	if len(cfg.WidthPresets) > 0 {
		srv.SetWidthPresets(cfg.WidthPresets)
	}
	if len(cfg.Startup) > 0 {
		panes := make([]server.StartupPane, len(cfg.Startup))
		for i, pane := range cfg.Startup {
			panes[i] = server.StartupPane{
				Type:      pane.Type,
				Dashboard: pane.Dashboard,
				Command:   pane.Command,
				Width:     pane.Width,
				Pinned:    pane.Pinned,
			}
		}
		srv.SetStartupPanes(panes)
	}

	// The server is responsible for its panes, and there is no
	// terminal to restore: teardown is the whole job. Without this,
	// SIGTERM took Go's default disposition and srv.Close never ran,
	// which left the socket file behind.
	var signalled atomic.Bool
	// exitRecorded makes the "server exit" record happen exactly once,
	// whichever path gets there: the signal guard, the end of Run, or a
	// startup failure.
	var exitRecorded atomic.Bool
	var guard *hostterm.Guard
	guard = hostterm.NewGuard(func() error {
		signalled.Store(true)
		var err error
		if sig := guard.Signal(); sig != nil {
			// Written before teardown: if it wedges, this is the record.
			_ = logger.AppendExit(cfg.Socket, "server", "server signalled", "signal", sig.String())
			err = srv.CloseFor(server.ReasonSignal, "signal", sig.String())
			// Nothing after Run executes on this path -- the re-raise
			// ends the process first -- so the exit is recorded here.
			if exitRecorded.CompareAndSwap(false, true) {
				_ = logger.AppendExit(cfg.Socket, "server", "server exit",
					"reason", server.ReasonSignal, "signal", sig.String(), "err", errString(err))
			}
		} else {
			err = srv.Close()
		}
		// The re-raise skips defers, and a socket nobody answers is
		// litter the next server has to step over.
		_ = sl.Close()
		return err
	})
	defer guard.Stop()
	guard.Arm(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)

	// Paired with a "server exit" record below. A start with no exit for
	// its pid is a death no code in this process got to record: SIGKILL,
	// a crash, the OOM killer.
	//
	// Placed before ListenSocket to avoid answering queries until startup
	// is prepared. srv.startedTransports guarantees each transport receives
	// exactly one reader loop even if admitted before Run (#279).
	_ = logger.AppendExit(cfg.Socket, "server", "server started",
		"ownerFD", ownerFD, "restored", restored)
	// Any return from here on that has not recorded its exit is a
	// startup failure (the web server, say). Left unrecorded, it would
	// read as a death nothing survived to record.
	defer func() {
		if exitRecorded.CompareAndSwap(false, true) {
			_ = logger.AppendExit(cfg.Socket, "server", "server exit",
				"reason", "startup-failed", "err", errString(retErr))
		}
	}()

	distFS, err := web.DistFS()
	if err != nil {
		return fmt.Errorf("failed to load web dist: %w", err)
	}

	srv.InitWebServer(server.WebServerConfig{
		SocketPath: cfg.Socket,
		ListenAddr: cfg.Websocket,
		Token:      cfg.WebsocketToken,
		TLSEnabled: cfg.TLSEnabled,
		TLSCert:    cfg.TLSCert,
		TLSKey:     cfg.TLSKey,
		AssetFS:    distFS,
	})

	// The pane-transfer socket is a sibling of the session socket. Its
	// own error is not fatal: a session that cannot accept moves is
	// still a usable session, so it degrades rather than refusing to
	// start.
	if mv, err := srv.ListenMove(server.MoveSocketPath(cfg.Socket)); err != nil {
		slog.Warn("cannot accept pane transfers", "err", err)
	} else {
		defer mv.Close()
	}

	srv.ListenSocket(ctx, sl)

	if restored {
		if restoredWeb := srv.RestoredWebState(); restoredWeb.Running {
			resp, err := srv.StartWebServer(ctx, protocol.MsgWebServerControlRequest{
				Action:     protocol.WebServerActionStart,
				Addr:       restoredWeb.Addr,
				Token:      restoredWeb.Token,
				DisableTLS: !restoredWeb.TLSEnabled,
			})
			if err != nil {
				slog.Error("cannot restart web server after upgrade", "err", err)
				return err
			}
			if resp.Warning != "" {
				fmt.Fprintln(os.Stderr, resp.Warning)
			}
			if restoredWeb.Token != "" {
				host := resp.Addr
				if tcpAddr, err := net.ResolveTCPAddr("tcp", resp.Addr); err == nil && (tcpAddr.IP.IsLoopback() || tcpAddr.IP.IsUnspecified()) {
					host = fmt.Sprintf("127.0.0.1:%d", tcpAddr.Port)
				}
				scheme := "https"
				if !resp.TLSEnabled {
					scheme = "http"
				}
				fmt.Fprintf(os.Stderr, "wideboi: web client resumed at %s://%s/ (token configured)\n", scheme, host)
			} else {
				fmt.Fprintf(os.Stderr, "wideboi: web client resumed at %s\n", resp.URL)
			}
		}
	} else if cfg.Websocket != "" {
		resp, err := srv.StartWebServer(ctx, protocol.MsgWebServerControlRequest{
			Action:     protocol.WebServerActionStart,
			Addr:       cfg.Websocket,
			Token:      cfg.WebsocketToken,
			DisableTLS: !cfg.TLSEnabled,
		})
		if err != nil {
			slog.Error("cannot listen on websocket address", "err", err)
			return err
		}
		if resp.Warning != "" {
			fmt.Fprintln(os.Stderr, resp.Warning)
		}
		if cfg.WebsocketToken != "" {
			host := resp.Addr
			if tcpAddr, err := net.ResolveTCPAddr("tcp", resp.Addr); err == nil && (tcpAddr.IP.IsLoopback() || tcpAddr.IP.IsUnspecified()) {
				host = fmt.Sprintf("127.0.0.1:%d", tcpAddr.Port)
			}
			scheme := "https"
			if !resp.TLSEnabled {
				scheme = "http"
			}
			fmt.Fprintf(os.Stderr, "wideboi: web client listening at %s://%s/ (token configured)\n", scheme, host)
		} else {
			fmt.Fprintf(os.Stderr, "wideboi: web client listening at %s\n", resp.URL)
		}
	}

	err = srv.Run(ctx)

	// Run returns as soon as Close begins, and the guard's Close is
	// one way that happens. Let it finish and re-raise rather than
	// exit 0 underneath it. (Before the deferred Stop runs, signalled
	// can only have been set by a signal.)
	if signalled.Load() {
		_ = guard.Stop()
		time.Sleep(signalExitMargin)
	}

	startupOK := srv.StartupComplete()
	cleanup := cfg.AutoCleanupEnabled && !signalled.Load() && err == nil && startupOK
	reason, reasonAttrs := srv.CloseReason()
	record := append([]any{"reason", reason}, reasonAttrs...)
	record = append(record, "err", errString(err), "startupComplete", startupOK, "autoCleanup", cleanup)
	if exitRecorded.CompareAndSwap(false, true) {
		_ = logger.AppendExit(cfg.Socket, "server", "server exit", record...)
	}
	if cleanup {
		// Remove this session's own logs and token before closing the listener
		// (which releases the flock), preventing a successor from racing.
		_ = os.Remove(logger.Path(cfg.Socket, "server"))
		_ = os.Remove(logger.Path(cfg.Socket, "client"))
		_ = os.Remove(server.WebTokenPath(cfg.Socket))

		_ = sl.Close()

		// Only sweep dead sockets and tokens in the dedicated, wideboi-owned session directory.
		// Dead logs of other sessions are preserved for forensic post-mortem analysis.
		_ = runAutoCleanupSweep(config.SessionDir(), cfg.Socket)
	}
	return err
}

// errString is err's message for a log record, empty for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// runUpgradeServer asks the running server to exec binPath, passing its state
// and file descriptors across the upgrade boundary.
func runUpgradeServer(cfg config.Config, binPath string) error {
	absBin, err := filepath.Abs(binPath)
	if err != nil {
		return fmt.Errorf("resolving binary path: %w", err)
	}
	fi, err := os.Stat(absBin)
	if err != nil {
		return fmt.Errorf("binary not found: %w", err)
	}
	if fi.Mode()&0111 == 0 {
		return fmt.Errorf("binary %s is not executable", absBin)
	}

	resp, err := commands.RPCQueryUpgrade[protocol.MsgUpgradeResponse](
		context.Background(),
		commands.Invocation{Cfg: cfg},
		protocol.MsgUpgradeRequest{BinPath: absBin},
		5*time.Second,
	)
	if err != nil {
		return err
	}
	if resp.Error != "" {
		return fmt.Errorf("upgrade failed: %s", resp.Error)
	}
	return nil
}

// runKillSession ends the session at cfg.Socket and waits until it has:
// the server hangs up only once every pane is reaped.
func runKillSession(cfg config.Config) error {
	conn, err := net.Dial("unix", cfg.Socket)
	if err != nil {
		return fmt.Errorf("no wideboi server running at %s: %w", cfg.Socket, err)
	}
	if _, err := transport.Handshake(conn); err != nil {
		conn.Close()
		return describeHandshakeErr(cfg.Socket, err, killHint(cfg.Socket, err))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := transport.NewClientSocketConn(conn, 256)
	cc.RunPumps(ctx)
	if !hangUp(ctx, cc, protocol.MsgShutdown{}, shutdownCeiling) {
		return fmt.Errorf("wideboi server at %s did not shut down within %s", cfg.Socket, shutdownCeiling)
	}
	return nil
}

// runAttach attaches to the session at cfg.Socket. A session that is not
// running but left a valid checkpoint is resurrected first: attaching to
// a rebooted machine should give the layout back, not an error.
func runAttach(cfg config.Config, bindings []keys.Binding) error {
	conn, err := net.Dial("unix", cfg.Socket)
	if err == nil {
		return runClient(cfg, bindings, conn, nil)
	}
	if _, ok, cpErr := resumableCheckpoint(cfg.Session); !ok {
		if cpErr != nil {
			return fmt.Errorf("no wideboi server running at %s, and its checkpoint cannot be used: %w", cfg.Socket, cpErr)
		}
		return fmt.Errorf("no wideboi server running at %s (start one with 'wideboi server'): %w", cfg.Socket, err)
	}
	slog.Info("session is not running; resurrecting it from its checkpoint", "session", cfg.Session)
	return spawnAndAttach(cfg, bindings, resumeArgs(os.Args[1:]))
}

// run is plain `wideboi`: attach to the session on cfg.Socket if there
// is one, otherwise start one in the background and own it.
func run(cfg config.Config, bindings []keys.Binding) error {
	if conn, err := net.Dial("unix", cfg.Socket); err == nil {
		return runClient(cfg, bindings, conn, nil)
	}
	// A named session that is not running but has a checkpoint comes
	// back as it was. Without the flag the fresh layout would bury the
	// checkpoint on the first write, and the session the user meant to
	// reopen would be gone for good.
	if _, ok, _ := resumableCheckpoint(cfg.Session); ok {
		slog.Info("session is not running; resurrecting it from its checkpoint", "session", cfg.Session)
	}
	return spawnAndAttach(cfg, bindings, resumeArgs(os.Args[1:]))
}

// spawnAndAttach starts a server with args and attaches to it as its
// owner. When another wideboi wins the session first, it joins that one
// instead (#86).
func spawnAndAttach(cfg config.Config, bindings []keys.Binding, args []string) error {
	conn, exited, err := spawnServer(cfg.Socket, args)
	if err != nil {
		return err
	}
	err = runClient(cfg, bindings, conn, exited)
	if !errors.Is(err, errSessionTaken) {
		return err
	}
	// Another wideboi started this session between our dial and our
	// server's bind (#86). Join it: the user asked for a wideboi.
	slog.Info("another server took the session first; attaching to it", "socketPath", cfg.Socket)
	conn, err = dialWithin(cfg.Socket, takenCeiling)
	if err != nil {
		return fmt.Errorf("another wideboi took the session at %s first, but it did not answer within %s: %w",
			cfg.Socket, takenCeiling, err)
	}
	return runClient(cfg, bindings, conn, nil)
}

// errSessionTaken is runClient's report that the server it spawned
// found the session already held; run attaches to that one instead.
var errSessionTaken = errors.New("session taken")

// takenCeiling bounds the wait for the winning server to listen. It
// holds the lock before it binds, so it is normally milliseconds away.
const takenCeiling = 5 * time.Second

// reconnectHandshakeCeiling bounds the wait for a reconnected server's
// hello. After an in-place upgrade the new process binds the socket
// before restoring state and answers only once the restore is done:
// 8 panes of 10,000 scrollback lines took 12-18s to restore
// (BenchmarkRestoreStateHeavy, 2026-09-26, #299). The dial itself
// stays short -- a dead server refuses it just as a not-yet-bound one
// does -- so only a server that accepted the connection gets this long.
const reconnectHandshakeCeiling = 60 * time.Second

// reapCeiling bounds the wait for a spawned server's exit code once
// its owner connection has closed; the reap follows the close promptly.
const reapCeiling = 2 * time.Second

// dialWithin dials socket until it answers or ceiling passes: a wait
// for observed state, with the ceiling as the timeout. It retries with
// backoff between attempts.
func dialWithin(socket string, ceiling time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(ceiling)
	delay := 20 * time.Millisecond
	for {
		conn, err := net.Dial("unix", socket)
		if err == nil || time.Now().After(deadline) {
			return conn, err
		}
		time.Sleep(delay)
		if delay < 100*time.Millisecond {
			delay += 10 * time.Millisecond
		}
	}
}

// serverExitCode waits up to ceiling for a spawned server's exit code;
// -1 if it does not arrive.
func serverExitCode(exited <-chan serverExitStatus, ceiling time.Duration) int {
	if st, ok := awaitServerStatus(exited, ceiling); ok {
		return st.Code
	}
	return -1
}

// awaitServerStatus waits up to ceiling for a spawned server's reaped
// status, reporting whether it arrived.
func awaitServerStatus(exited <-chan serverExitStatus, ceiling time.Duration) (serverExitStatus, bool) {
	select {
	case st := <-exited:
		return st, true
	case <-time.After(ceiling):
		return serverExitStatus{}, false
	}
}

// runClient drives the host terminal for a session reached over conn.
//
// serverExit is non-nil for the plain wideboi that spawned the session,
// and delivers that server's exit code (see spawnServer). This process
// then owns the session, which ends with it -- on a quit, a signal, or
// a death that runs no code at all -- unless it detached first.
func runClient(cfg config.Config, bindings []keys.Binding, conn net.Conn, serverExit <-chan serverExitStatus) (retErr error) {
	owner := serverExit != nil
	f, _ := logger.Init(logger.Path(cfg.Socket, "client"), cfg.LogLevel, false)
	if f != nil {
		defer f.Close()
	}
	defer startProfiles("client")()
	slog.Info("wideboi client starting", "socketPath", cfg.Socket, "owner", owner)

	// endReason says why this client is leaving, for its exits record.
	// Each exit path sets it; a signal records itself from the guard,
	// since the re-raise ends the process before this defer could run.
	endReason := "returned"
	defer func() {
		slog.Info("client exiting", "reason", endReason, "err", errString(retErr))
		_ = logger.AppendExit(cfg.Socket, "client", "client exit",
			"reason", endReason, "owner", owner, "err", errString(retErr))
	}()

	// Before the terminal is touched, so a refusal prints plainly.
	if _, err := transport.Handshake(conn); err != nil {
		conn.Close()
		endReason = "handshake failed"
		// A server we spawned that quit during startup hung up without
		// a hello; that is its startup failure, not a mismatch. One that
		// did say hello in another version exits too, and its exit
		// code must not hide why.
		if owner && errors.Is(err, io.EOF) {
			switch serverExitCode(serverExit, reapCeiling) {
			case exitSessionTaken:
				return errSessionTaken
			case -1:
			default:
				return startupExitError(cfg.Socket)
			}
		}
		return describeHandshakeErr(cfg.Socket, err, "")
	}

	t := uv.DefaultTerminal()
	scr := t.Screen()

	var (
		screenLock sync.Mutex
		// cConnLock serializes teardown/reconnect swaps of cConn
		cConnLock sync.Mutex
		// stopped: a signal's teardown has begun, so stop drawing.
		stopped atomic.Bool
		// hungUp: the connection is over, so there is nothing left
		// to tell the server.
		hungUp atomic.Bool
		// started: the terminal is initialized and in alt-screen.
		started atomic.Bool
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cConn := transport.NewClientSocketConn(conn, 256)
	cConn.RunPumps(ctx)

	// The guard restores the terminal on every exit path, a signal
	// included; before this, SIGTERM to an attached client left the
	// host terminal in the alt screen. Deferred after cancel so it
	// runs first, while ctx is still live.
	var cli *client.Client

	var guard *hostterm.Guard
	guard = hostterm.NewGuard(func() error {
		stopped.Store(true)
		sig := guard.Signal()
		farewell, ceiling := ownerFarewell(sig, cfg.KeepSessionOnOwnerLossEnabled)
		_, detaching := farewell.(protocol.MsgDetach)
		if sig != nil {
			_ = logger.AppendExit(cfg.Socket, "client", "client exit",
				"reason", "signal", "signal", sig.String(), "owner", owner,
				"detached", owner && detaching)
		}
		// An owner's session dies with it -- unless its terminal hung
		// up and the session is kept, when it detaches instead -- or
		// unless the connection has already ended: a detach, a quit,
		// or the server hanging up. Say so *before* restoring the
		// terminal, and wait: on a shutdown the panes are then hung up
		// before this process re-raises, which is the order
		// verify-exit asserts. If the ceiling passes, restore and exit
		// anyway; the server still sees our EOF with no detach before
		// it, and ends or keeps the session itself as configured.
		var late bool
		if owner && !hungUp.Load() {
			cConnLock.Lock()
			currentConn := cConn
			cConnLock.Unlock()
			late = !hangUp(ctx, currentConn, farewell, ceiling)
		}

		var err error
		screenLock.Lock()
		defer screenLock.Unlock()
		if started.Load() {
			// Remove the host terminal's OSC 7501 report before leaving
			// the alt screen. A rich tab keeps that metadata after the
			// restore, so without this it would outlive the session.
			if cli != nil {
				if wrote, _ := cli.ClearHostStatus(scr); wrote {
					_ = scr.Flush()
				}
			}
			// The control menu can leave the screen's cursor state hidden.
			// ExitAltScreen carries that state to the parent screen, and
			// Terminal.Stop's Reset does not show a hidden cursor.
			scr.ShowCursor()
			scr.DisableBracketedPaste()
			scr.ExitAltScreen()
			_ = scr.Flush()
			err = t.Stop()
		}

		if late {
			what := "shutdown"
			if detaching {
				what = "detach"
			}
			fmt.Fprintf(os.Stderr, "wideboi: server did not confirm %s within %s\n", what, ceiling)
		}
		return err
	})
	defer guard.Stop()
	guard.Arm(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)

	// awaitReRaise is for every return below. If a signal's teardown is
	// running on the guard's goroutine, it re-raises when it finishes;
	// returning first would exit 0 underneath it, so the parent would
	// see the wrong status.
	awaitReRaise := func() {
		if stopped.Load() {
			_ = guard.Stop()
			time.Sleep(signalExitMargin)
		}
	}

	width, height, termErr := t.GetSize()
	if termErr != nil || width <= 0 || height <= 0 {
		width, height = 80, 24
	}

	cli = client.NewClient(cConn, width, height, cfg.PrefixLabel)
	cli.SetPanStep(cfg.PanStep)
	cli.SetWidthPresets(cfg.WidthPresets)
	cli.SetTheme(client.NewTheme(cfg.Theme, nil))
	cli.SetLayoutMode(cfg.LayoutMode)
	cli.SetBindings(bindings)
	cli.SetDetachable(true)
	cli.SetNotifications(cfg.Notifications)
	cli.SetHostStatus(cfg.HostStatus)
	rt := &router{prefix: cfg.Prefix, detachable: true, bindings: bindings}

	cli.Attach(ctx)
	// Follow after attach on the same connection: the server records the
	// follow against this client, so a separate command connection
	// cannot start it for us (#329).
	if cfg.FollowSet {
		leader := cfg.FollowID
		if leader == 0 {
			leader = protocol.FollowFirstActive
		}
		cli.Follow(ctx, leader, cfg.FollowReadOnly)
	}

	var frame *time.Ticker
	defer func() {
		if frame != nil {
			frame.Stop()
		}
	}()

	var (
		// gotMsg: the server has said anything at all. An owner's
		// connection that ends before it did means the server we
		// spawned never got going.
		gotMsg bool
	)
	var events <-chan uv.Event
	var frameC <-chan time.Time

	performDetach := func() error {
		slog.Info("client detaching")
		cConnLock.Lock()
		hConn := cConn
		cConnLock.Unlock()
		if !hangUp(ctx, hConn, protocol.MsgDetach{}, detachCeiling) {
			slog.Warn("server did not acknowledge the detach", "ceiling", detachCeiling)
		}
		hungUp.Store(true)
		awaitReRaise()
		signalled := stopped.Load()
		_ = guard.Stop()
		if !signalled {
			printDetachNotice(os.Stdout, cfg.Socket)
		}
		endReason = "detached"
		return nil
	}

	for {
		cConnLock.Lock()
		currentConn := cConn
		cConnLock.Unlock()

		select {
		case msg, ok := <-currentConn.ServerSendChan():
			if !ok {
				hungUp.Store(true)
				awaitReRaise()
				// The stream ended. Distinguish a server that shut
				// down or was detached from cleanly -- both ordinary,
				// both exit 0 -- from a protocol failure, which used
				// to look exactly the same from here and so hid a
				// defect that killed every session on the first
				// coloured cell a child printed.
				if err := currentConn.Err(); err != nil {
					endReason = "connection failed"
					return fmt.Errorf("connection to wideboi server failed: %w", err)
				}
				if owner && !gotMsg {
					endReason = "server startup failed"
					if serverExitCode(serverExit, reapCeiling) == exitSessionTaken {
						endReason = "session taken"
						return errSessionTaken
					}
					return startupExitError(cfg.Socket)
				}
				if owner {
					select {
					case st := <-serverExit:
						slog.Info("server closed the connection", "status", st.Desc)
						endReason = "server closed the connection; server " + st.Desc
						// An ordinary end -- the last pane exited, or a
						// kill-session -- needs no word. Anything else
						// the user must hear about, not just a log.
						if !st.clean() {
							endSessionNotice(guard, &stopped, cfg.Socket, "server "+st.Desc)
						}
						return nil
					default:
						// The server process is still alive (e.g. an in-place upgrade via syscall.Exec).
						// Reconnect instead of exiting.
					}
				}

				// The server is gone but we didn't ask to detach, and we don't own it.
				// It might be a network drop or a server restart. Try to reconnect.
				slog.Info("connection dropped, attempting to reconnect...")
				hungUp.Store(false) // Not permanently hung up yet

				reconnectConn, err := dialWithin(cfg.Socket, 2*time.Second)
				if err != nil {
					slog.Info("reconnect failed", "err", err)
					why := "server gone"
					if owner {
						// Only on this give-up path: the server we
						// spawned is dead or about to be reaped, and how
						// it died is the one thing worth waiting for.
						if st, ok := awaitServerStatus(serverExit, reapCeiling); ok {
							why += "; server " + st.Desc
						} else {
							why += fmt.Sprintf("; server not reaped within %s", reapCeiling)
						}
					}
					endReason = why + "; reconnect failed: " + err.Error()
					// Over for good this time, so the teardown must not
					// try to tell the dead server anything.
					hungUp.Store(true)
					// Still exit 0: a kill-session ends every attached
					// client this way, and that is not a failure.
					endSessionNotice(guard, &stopped, cfg.Socket, why)
					return nil
				}

				// A server restarted from another build is not one to
				// rejoin.
				if err := handshakeServerWithin(reconnectConn, cfg.Socket, reconnectHandshakeCeiling); err != nil {
					var mm *transport.MismatchError
					if errors.As(err, &mm) {
						endReason = "reconnected to an incompatible server"
					} else {
						endReason = "reconnected server did not answer: " + err.Error()
					}
					return err
				}
				slog.Info("reconnected successfully")

				// Close the old transport pumps and swap in the new one.
				// The transport handles stopping its own writeLoop when Close is called.
				currentConn.Close()

				cConnLock.Lock()
				cConn = transport.NewClientSocketConn(reconnectConn, 256)
				cConn.RunPumps(ctx)
				cli.SetTransport(cConn)
				cConnLock.Unlock()

				cli.Attach(ctx)
				continue
			}
			if !gotMsg {
				gotMsg = true
				screenLock.Lock()
				if !stopped.Load() {
					scr.EnterAltScreen()
					scr.EnableBracketedPaste()
					enableMouse(scr, cfg)
					if err := t.Start(); err != nil {
						scr.ShowCursor()
						scr.DisableBracketedPaste()
						scr.ExitAltScreen()
						_ = scr.Flush()
						_ = t.Stop()
						screenLock.Unlock()
						return fmt.Errorf("start terminal: %w", err)
					}
					started.Store(true)
					events = t.Events()
					frame = time.NewTicker(16 * time.Millisecond)
					frameC = frame.C
				}
				screenLock.Unlock()
			}
			// A pane copied (OSC 52). Written here rather than by the
			// client because writeClipboard must not interleave with a
			// frame flush; the client's switch ignores the type.
			if m, ok := msg.(protocol.MsgPaneClipboard); ok && cfg.ClipboardEnabled {
				screenLock.Lock()
				if !stopped.Load() {
					writeClipboard(scr, m.Text)
				}
				screenLock.Unlock()
			}
			cli.HandleServerMsg(msg)

		case ev := <-events:
			switch ev := ev.(type) {
			case uv.WindowSizeEvent:
				screenLock.Lock()
				if !stopped.Load() {
					scr.Resize(ev.Width, ev.Height)
				}
				screenLock.Unlock()
				cli.SendResize(ctx, ev.Width, ev.Height)

			case uv.KeyPressEvent:
				cli.ClearSelection()
				act := rt.route(ev)
				switch act.Kind {
				case routeDetach:
					return performDetach()
				case routeQuit:
					slog.Info("client ending the session")
					acked := hangUp(ctx, cConn, protocol.MsgShutdown{}, shutdownCeiling)
					// Set either way. Unacknowledged, the teardown
					// would otherwise send a second shutdown and wait
					// out the whole ceiling again; our EOF, with no
					// detach before it, ends an owned session anyway.
					hungUp.Store(true)
					awaitReRaise()
					endReason = "quit"
					if !acked {
						return fmt.Errorf("wideboi server did not shut down within %s", shutdownCeiling)
					}
					return nil
				case routeVerb:
					cli.SendVerb(ctx, act.Verb)
				case routeToggleLayout:
					cli.ToggleLayout()
				case routeScroll:
					cli.SendScroll(ctx, act.Scroll)
				case routePan:
					cli.PanFocused(act.Pan)
				case routeToggleFollowPTY:
					cli.ToggleFollowPTY()
				case routeSearchStart:
					cli.StartSearch()
				case routeSearchEdit:
					cli.SearchEdit(act.Text, act.Backspace)
				case routeSearchCommit:
					cli.SearchCommit(ctx)
				case routeSearchNavigate:
					cli.SearchNavigate(ctx, act.Direction)
				case routeSearchCancel:
					cli.SearchEnd(ctx, true, false)
				case routeSearchAccept:
					cli.SearchEnd(ctx, false, false)
				case routeSearchLive:
					cli.SearchEnd(ctx, false, true)
				case routeFocusColumn:
					cli.FocusColumn(ctx, act.Column)
				case routePrompt:
					cli.StartPrompt()
				case routePromptEdit:
					cli.PromptEdit(act.Text, act.Backspace)
				case routePromptCommit:
					q := strings.TrimSpace(cli.PromptQuery())
					if q == "detach" || q == "d" {
						cli.PromptCancel()
						return performDetach()
					}
					inv := commands.Invocation{
						Cfg:          cfg,
						Socket:       cfg.Socket,
						CallerPaneID: cli.FocusedPaneID(),
					}
					go func() {
						if err := cli.PromptCommit(ctx, inv); err != nil {
							slog.Warn("prompt command failed", "err", err)
						}
					}()
				case routePromptCancel:
					cli.PromptCancel()

				case routePalette:
					cli.StartPalette()
				case routePaletteEdit:
					cli.PaletteEdit(act.Text, act.Backspace)
				case routePaletteNavigate:
					cli.PaletteNavigate(act.Direction)
				case routePaletteCommit:
					if cli.SelectedPaletteCommand() == "detach" {
						cli.PaletteCancel()
						return performDetach()
					}
					inv := commands.Invocation{
						Cfg:          cfg,
						Socket:       cfg.Socket,
						CallerPaneID: cli.FocusedPaneID(),
					}
					go func() {
						if err := cli.PaletteCommit(ctx, inv); err != nil {
							slog.Warn("palette command failed", "err", err)
						}
					}()
				case routePaletteCancel:
					cli.PaletteCancel()
				case routeForward:
					cli.SendKey(ctx, uv.KeyEvent(ev))
				case routeIgnore:
				}
				cli.SetControlMode(rt.control)
				cli.SetHelpVisible(rt.help)

			case uv.PasteEvent:
				handlePaste(ctx, cli, rt, ev)

			case uv.MouseEvent:
				if text := cli.HandleMouse(ctx, ev); text != "" {
					screenLock.Lock()
					if !stopped.Load() {
						writeClipboard(scr, text)
					}
					screenLock.Unlock()
				}
			}

		case <-frameC:
			screenLock.Lock()
			if !stopped.Load() {
				if cli.Draw(scr) {
					present(scr)
				}
				// After the frame, never inside it: present has just
				// flushed, so the OSC lands between frames.
				if wrote, err := cli.SyncHostStatus(scr); err != nil {
					slog.Debug("host status write failed", "err", err)
				} else if wrote {
					_ = scr.Flush()
				}
			}
			screenLock.Unlock()
		}
	}
}

// printDetachNotice tells a user who just detached that the session did
// not end with the screen: it is still running, and this is where. The
// commands name the session the way the user would: nothing for the
// default, so the common case stays short; -L for another named
// session; -s for a socket anywhere else.
func printDetachNotice(w io.Writer, socket string) {
	target := " -s " + socket
	if name, ok := config.SessionName(socket); ok {
		target = " -L " + name
		if name == "default" {
			target = ""
		}
	}
	fmt.Fprintf(w, "[wideboi detached; the session is still running at %s]\n", socket)
	fmt.Fprintf(w, "[reattach: wideboi%s   end it: wideboi%s kill-session]\n", target, target)
}

// endSessionNotice restores the terminal and, unless a signal's teardown
// is what restored it, says the session ended under the user. Restored
// first, so the notice lands in the scrollback rather than in the alt
// screen the restore wipes; the deferred Stop is then a no-op.
func endSessionNotice(guard *hostterm.Guard, stopped *atomic.Bool, socket, why string) {
	signalled := stopped.Load()
	_ = guard.Stop()
	if !signalled {
		printEndNotice(os.Stderr, socket, why)
	}
}

// printEndNotice tells a user whose session ended without their asking
// that it did, why as far as this side knows, and where the record is.
// Before it, a lost session exited 0 with the terminal restored and not
// a word -- indistinguishable from nothing having happened.
func printEndNotice(w io.Writer, socket, why string) {
	fmt.Fprintf(w, "[wideboi: the session at %s ended (%s); see %s]\n", socket, why, logger.ExitsPath(socket))
}

// handlePaste routes a bracketed paste event: clearing any active selection,
// directing text to search query input if searching, or forwarding the raw bytes
// to the focused pane.
func handlePaste(ctx context.Context, cli *client.Client, rt *router, ev uv.PasteEvent) {
	cli.ClearSelection()
	if rt.help {
		return
	}
	if rt.search == 1 {
		cli.SearchEdit(ev.Content, false)
		return
	}
	if rt.search == 2 {
		return
	}
	cli.SendPaste(ctx, []byte(ev.Content))
}

// enableMouse asks the host terminal to report presses, releases and
// drags in SGR encoding, unless config turned the mouse off.
//
// Drag tracking (DEC 1002), not all-motion (1003): wideboi only needs
// motion while a button is held, and all-motion would send an event for
// every cell the pointer crosses. Terminal.Stop's Reset turns tracking
// back off, so teardown needs nothing extra.
func enableMouse(scr *uv.TerminalScreen, cfg config.Config) {
	if !cfg.MouseEnabled {
		return
	}
	scr.SetMouseMode(uv.MouseModeDrag)
	scr.SetMouseEncoding(uv.MouseEncodingSGR)
}

// writeClipboard sets the host clipboard over OSC 52, which reaches the
// terminal the user is sitting at even through SSH -- unlike shelling
// out to pbcopy, which would copy on whichever machine wideboi runs on.
//
// Written straight to the screen's output rather than into a cell:
// ultraviolet drops OSC sequences from cell content deliberately,
// because a cell is repainted on every change and a clipboard write
// must fire exactly once. screenLock must be held.
func writeClipboard(scr *uv.TerminalScreen, text string) {
	_, _ = scr.WriteString(ansi.SetSystemClipboard(text))
	_ = scr.Flush()
	writeLocalClipboard(text)
}
