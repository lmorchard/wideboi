---
name: wideboi-control
description: Use when an agent wants to control wideboi panes headlessly (split, send, dump-pane, pipe-pane, wait, close, status) to run commands, read their output and exit codes, or drive interactive programs in persistent session panes.
---

# Wideboi Control Skill

Use these CLI subcommands to control wideboi panes headlessly, by integer
pane ID, without attaching the interactive TUI. They talk to the session
server over its UNIX socket. Each prints clean stdout for piping and exits 0
on success, or non-zero with a message on stderr.

## Pane addressing: ID or label

Every command that takes a pane accepts either a numeric pane ID or a
pane **label** — the name set by `split --label` or `rename-pane`:

```bash
PANE_ID=$(wideboi split --label tests make test)   # label is the handle
wideboi wait tests                                  # no ID bookkeeping
wideboi capture tests -S -n 50
```

A numeric argument is the ID it looks like; anything else is looked up
as a label. A label naming more than one pane is an error listing the
pane IDs (`ambiguous pane name "tests": 3, 7`). Labels resolve lazily:
the numeric path costs no extra round trip.

## Session targeting

By default, subcommands target the `default` session. To target a
specific session:

- Pass `-L <session-name>` (or `--session <session-name>`)
- Pass `-s <socket-path>` (or `--socket <socket-path>`)
- Or set the environment variable `WIDEBOI_SESSION` or `WIDEBOI_SOCK`

To keep an agent's panes out of your own session, use a dedicated session
name (`-L agent-$$`).

## Subcommands

### `split`: create a pane

`split` creates a pane and prints its ID. **If no server is running for the
session, `split` starts one.** That server runs in the background and exits
when its last pane closes.

```bash
PANE_ID=$(wideboi split)                          # a shell
PANE_ID=$(wideboi split --label tests make test)  # a named shell
PANE_ID=$(wideboi split 'make test && echo ok')   # one argument: a shell command line
PANE_ID=$(wideboi split grep "a b" notes.txt)     # several arguments: argv, quoting kept
PANE_ID=$(wideboi split --keep make test)         # keep the pane after make exits
PANE_ID=$(wideboi split --cwd /path/to/repo --after 2 npm run build)
```

Options:
- `--keep`: when the process exits, keep the pane with its screen and exit
  code intact until you `close` it. **Use this whenever you want the output
  or exit code of a command that finishes.** Without it, the pane disappears
  as soon as its process exits, just as a pane in the TUI does.
- `--cwd <dir>`: the working directory for the process.
- `--after <pane-id>`: insert the new column after that pane.

Commands run under `$SHELL -c`. A single argument is passed through as a
shell command line. Several arguments are quoted one by one, so each
arrives as exactly one argument.

`split`'s own flags go **before** the command. Everything from the first
command word on belongs to the command, so `wideboi split --keep make -j4
test` hands `-j4` to make. `--` also ends split's flags.

### `send`: type into a pane

```bash
wideboi send "$PANE_ID" "git status" -e      # type, then Enter (-e / --enter)
wideboi send "$PANE_ID" "partial input"      # type only; no Enter
wideboi send "$PANE_ID" -- "-v"              # text starting with '-' goes after --
wideboi send "$PANE_ID" $'\x03'              # Ctrl-C
wideboi send "$PANE_ID" $'\x04'              # Ctrl-D (EOF)
wideboi send "$PANE_ID" $'\x1b'              # Escape
```

- **Literal:** `send` never adds a newline on its own. Pass `-e` to press
  Enter.
- **Exactly one text argument:** quote text that contains spaces.
  `send 1 echo hi` is an error, not a truncated send.
- **Control keys** are just bytes. Use bash's `$'\xNN'` quoting: Ctrl-<letter>
  is the letter's position in the alphabet (Ctrl-C = `\x03`).
- Sending to a kept pane whose process has exited is an error.
- **Verified answers:** pass the screen hash you read to `--expect-screen-hash`.
  The send is refused, and no keys are written, if the pane's screen changed
  since. Read `pane_screen_hashes` from `status --json` (or `screen_hash` from
  a dump-pane response) before deciding what to send:

  ```bash
  H=$(wideboi status --json | jq -r '.pane_screen_hashes["3"]')
  wideboi send 3 "1" --expect-screen-hash "$H" --json
  ```

  The refusal carries the current hash and the pane's last lines in its error
  (or as `screen_hash` and `tail` in `--json` output), so the caller can re-read
  and decide again. `--json` also reports `changed`: whether the screen moved
  during the half-second the server waits after writing the keys. `changed:
  false` means the keys did nothing, which a bare Enter on an unaccepted
  suggestion does. Without `--expect-screen-hash` the send is unverified and
  `changed` is not settled.

### `dump-pane`: inspect screen and scrollback (alias: `capture`)

```bash
wideboi dump-pane "$PANE_ID"                       # active screen
wideboi dump-pane "$PANE_ID" -S                    # screen plus scrollback (--scrollback)
wideboi dump-pane "$PANE_ID" --scrollback 100      # last 100 lines of scrollback+screen
wideboi dump-pane "$PANE_ID" -S -n 100             # same, using -n / --lines / --limit

# Paging through scrollback from top of buffer (0-indexed):
TOTAL=$(wideboi dump-pane "$PANE_ID" -S -c)        # total lines available (-c / --count)
wideboi dump-pane "$PANE_ID" -S --offset 0 --limit 100   # page 1: lines 0..99
wideboi dump-pane "$PANE_ID" -S --offset 100 --limit 100 # page 2: lines 100..199

# Formatting and output destination:
wideboi dump-pane "$PANE_ID" --ansi                # preserve ANSI colors and SGR escapes
wideboi dump-pane "$PANE_ID" -o /tmp/pane.txt      # write to file instead of stdout (-o / --output)

# When run inside a wideboi session pane, pane ID can be omitted:
wideboi dump-pane                                  # dumps the calling pane ($WIDEBOI_PANE_ID)
```

Trailing spaces are trimmed from each row, and unwritten blank rows at the
bottom are dropped. Wide characters (CJK, emoji) come through once each.
Output is the screen as drawn, so a line longer than the pane is wide
comes back split across rows. Match on short markers, not on long lines.
`dump-pane` (and `capture`) works on a kept pane after its process has exited.

### `pipe-pane`: stream raw PTY output

```bash
wideboi pipe-pane "$PANE_ID"                       # stream raw PTY bytes to stdout
wideboi pipe-pane "$PANE_ID" -o /tmp/output.raw    # stream to file instead of stdout
wideboi pipe-pane "$PANE_ID" -o /tmp/output.raw -a # append to existing file (-a / --append)

# When run inside a wideboi session pane, pane ID can be omitted:
wideboi pipe-pane -o /tmp/session.raw              # taps the calling pane ($WIDEBOI_PANE_ID)
```

`pipe-pane` streams unparsed raw bytes directly from the child process's PTY
master descriptor in real time, before emulator parsing and query sequence
filtering. Use it to capture reproducible test fixtures from complex programs
(e.g., `htop`, `vim`, curses apps), record sessions for playback in tools like
`asciinema`, or diagnose terminal escape sequence bugs.

`pipe-pane` runs in the foreground until interrupted (Ctrl-C / SIGINT) or until
the pane closes. If the reader consumer is slow, chunks are dropped to ensure
the live pane and its process never stall.

### `wait`: block until the process exits

```bash
wideboi wait "$PANE_ID"; echo "exit code: $?"
wideboi wait --timeout 5m "$PANE_ID"   # gives up with exit 124
```

`wait` exits with **the pane process's own exit code**. A process killed by
a signal reports 128+signal, as a shell does (SIGTERM → 143, SIGHUP → 129).
`--timeout` takes a Go duration (`30s`, `5m`) and exits 124 on expiry, like
`timeout(1)`.

- A kept pane that has already exited answers at once, so `wait` is safe to
  call late.
- A pane that was split **without `--keep`** can only be waited on while
  its process is still running. Once it has exited and gone, `wait` reports
  "pane not found". Use `--keep` for anything you want to wait on.
- Closing a pane while someone waits on it wakes the waiter. It gets the
  hangup's code, or an error if the process outlived the close.

### `wait-output`: block until text or regex appears

```bash
wideboi wait-output "$PANE_ID" "Build completed"
wideboi wait-output "$PANE_ID" --regex "Listening on :[0-9]+" --timeout 30s
```

`wait-output` blocks on the server until matching output appears in the pane's
recent lines or scrollback. It prints the matched line to stdout and exits 0
(or exits 124 on timeout). This replaces polling loops (`while ! capture | grep; do sleep ...; done`).

### `wait-status`: block until pane transitions to status

```bash
wideboi wait-status "$PANE_ID" done
wideboi wait-status "$PANE_ID" --until "needs_input,done" --timeout 1m
```

`wait-status` blocks on the server until the pane transitions to one of the specified
target statuses (`working`, `input`, `done`, `failed`, `idle`, `interrupted`). It prints
the achieved status to stdout and exits 0 (or exits 124 on timeout).

### `close`: remove a pane

```bash
wideboi close "$PANE_ID"
```

`close` hangs up the pane's terminal, as closing a terminal window does. The
process gets SIGHUP, and the pane leaves the layout. Closing the last pane
ends the session.

### `set-pane-status`: declare explicit agent status

```bash
wideboi set-pane-status working            # marks calling pane ($WIDEBOI_PANE_ID) as working
wideboi set-pane-status input              # marks calling pane as needs input / waiting for permission
wideboi set-pane-status done               # marks calling pane as completed
wideboi set-pane-status idle               # marks calling pane as idle
wideboi set-pane-status clear              # removes explicit override (resumes PTY/OSC heuristics)
wideboi set-pane-status working "$PANE_ID" # targets an explicit pane ID
```

A recent explicit status takes precedence over PTY write heuristics. It is trusted
for two minutes; past that, a screen that contradicts it wins, so a status whose
clearing event never fired cannot latch a pane forever. Refresh the status on each
lifecycle event and the override stays authoritative. A kept pane's exit status
always outranks both.

#### Recommended Claude Code Hooks (`~/.claude/settings.json`)

Use `hook-status`, described below, rather than mapping `Notification` straight
to `input`. Claude Code fires `Notification` for an unaccepted suggestion in the
composer as well as for a real question, so `set-pane-status input` there marks
an idle pane as waiting. The two-minute trust window bounds the mistake but does
not prevent it.

### `hook-status`: write status from the hook payload

`set-pane-status` cannot tell a real question from a case where the agent is
merely busy. `hook-status` reads the hook payload from stdin and decides:

```bash
echo "$HOOK_PAYLOAD" | wideboi hook-status \
  --event PreToolUse \
  --default working \
  --waiting-tool AskUserQuestion
```

- `--event <name>` names the hook event. Without it, `hook_event_name` from the
  payload is used. An event wideboi does not know exits non-zero and writes
  **nothing**.
- `--default <status>` is the status written for ordinary invocations
  (default `working`). It takes the same words as `set-pane-status`.
- `--waiting-tool <name>` (repeatable) declares a tool whose invocation blocks
  on the user. On `PreToolUse`, a matching `tool_name` writes `input` instead
  of the default; every other tool keeps the default. On `PostToolUse`, the
  default is written again, which restores the status after the question is
  answered.
- `--pane <id>` targets an explicit pane; by default the calling pane
  (`$WIDEBOI_PANE_ID`) is used.

Missing or malformed JSON on stdin exits non-zero before writing anything, so a
broken hook cannot leave a pane stuck on a guessed status.

A hook invocation is best-effort. When the status cannot be delivered at all —
no server on the socket, a server speaking another protocol (long sessions
outlive rebuilds), or no caller pane id because the agent runs outside a
wideboi pane — `hook-status` writes nothing and exits 0, so a hook never fails
the agent. Pass `--strict` to see the reason while wiring hooks up. A malformed
payload, an unknown event, or an invalid `--default` still exits non-zero:
those are mistakes in the hook command, not an environment that cannot carry
the status.

Claude Code passes the payload on stdin, so declare the tool that blocks:

```json
{
  "hooks": {
    "PreToolUse": [{
      "matcher": "*",
      "type": "command",
      "command": "wideboi hook-status --event PreToolUse --default working --waiting-tool AskUserQuestion"
    }],
    "PostToolUse": [{
      "matcher": "*",
      "type": "command",
      "command": "wideboi hook-status --event PostToolUse --default working --waiting-tool AskUserQuestion"
    }]
  }
}
```

#### Telling a question from an unaccepted suggestion

A pane can report `needs_input` for two different situations. Only one of them
needs a person:

- **A real question.** An `Ask` panel is up and the agent is blocked until
  someone chooses. The panel draws its own box with `❯ ◉` / `○` option markers
  and a Submit row; it has no `❯ <text>` composer line.
- **An unaccepted suggestion.** The composer holds dimmed ghost text that
  nothing has accepted. The agent is not blocked: one TAB and Enter clears it.

For a pane whose hooks use `hook-status --waiting-tool`, this distinction is
already made at the source and the status is trustworthy. For any other pane,
`dump-pane --ansi` carries the discriminator in SGR attributes:

```bash
wideboi dump-pane "$PANE_ID" --ansi | tail -3
```

```
# suggestion — agent is idle, nothing is waiting
❯ \e[2mlet's tackle the package Makefile push targets\e[m
```

`\e[2m` is SGR faint (`\x1b[2m`). Suggestion text is faint; real typed input and
the `❯ ` prompt marker are not. Treat a faint composer line as an idle pane, not
as a question.

Limits of the check:

- Plain `dump-pane` drops SGR attributes, so `--ansi` is required.
- Faint may be combined with other SGR codes in one sequence, and the reset may
  be `\e[0m` or `\e[m`.
- The character after `❯` is U+00A0 (no-break space), not an ASCII space, so
  match the marker and the SGR state rather than a literal `"> "` prefix.
- An `Ask` panel has no `❯ <text>` line at all. Finding one is not a question.
- A pane whose hooks still write `input` on `Notification` can report
  `needs_input` for up to two minutes after the suggestion appears. Past that
  window the screen decides.

Prefer the `hook-status` hooks above. This check is the fallback for panes whose
hooks were configured before `hook-status` existed.

### `status`: inspect the session

```bash
wideboi status             # table
wideboi status --json      # machine-readable
wideboi status --classify  # add a triage class per pane
```

```json
{
  "columns": [{ "pane_id": 1, "width": 80, "height": 20 }],
  "pane_statuses": { "1": "failed" },
  "pane_titles": { "1": "" },
  "pane_metadata": {
    "1": { "pane_id": 1, "cwd": "", "user_vars": null, "exited": true, "exit_code": 3 }
  }
}
```

- Statuses are `idle`, `working`, `needs_input`, `done` and `failed`.
- A kept pane that has exited shows `done` (exit 0) or `failed`, and its
  metadata carries `"exited": true`.
- `exit_code` is only meaningful when `exited` is true.
- Map keys are pane IDs as strings.

With `--classify`, each pane also gets one of `idle`, `busy`, `waiting`,
`done`, or `error`, and `--json` adds `pane_classes` keyed by pane ID. The class
is computed from facts the server already reports; it does not read the screen:

| Class | Comes from |
|---|---|
| `done` | a pane that exited 0, or status `done` |
| `error` | a pane that exited non-zero, or status `failed` |
| `waiting` | status `needs_input`, or an OSC 7501 `needs_input` record on an otherwise idle pane |
| `busy` | status `working` |
| `idle` | anything else, including `interrupted` |

The status is the daemon's best answer: an explicit override while fresh, the
screen heuristic after the two-minute trust window. `--classify` does not
second-guess it, so a stale `needs_input` that the screen contradicts is
reported as whatever the screen says.

## Patterns

### Run a command and get its result

```bash
P=$(wideboi split --keep --cwd "$PWD" make test)
wideboi wait "$P"; RC=$?
wideboi capture "$P" -S -n 200     # the output, still there after exit
wideboi close "$P"
[ "$RC" -eq 0 ] || echo "tests failed with $RC" >&2
```

There's no polling and no sleeping. `wait` returns only after the
process's final output has reached the screen, so the `capture` right after
it sees the end of the run. The one exception is a background job the
command left running that keeps the terminal open. Then `wait` gives up
waiting for the output after about a second, and anything that job prints
later arrives on its own schedule.

### Drive an interactive program

Wait for observed state, not for time. Poll `capture` until the program's
prompt shows up, with a ceiling:

```bash
# wait_for PANE TEXT [TRIES]: poll the pane's last lines until TEXT appears.
wait_for() {
  for _ in $(seq "${3:-100}"); do
    wideboi capture "$1" -n 5 | grep -qF -- "$2" && return 0
    sleep 0.1
  done
  echo "timed out waiting for '$2' in pane $1" >&2; return 1
}

P=$(wideboi split --keep python3)
wait_for "$P" '>>>'
wideboi send "$P" "x = 40 + 2" -e
wideboi send "$P" "print(f'RESULT={x}')" -e
wait_for "$P" 'RESULT=42'
wideboi send "$P" "exit()" -e
wideboi wait "$P"
wideboi close "$P"
```

### Stop a runaway command

```bash
wideboi send "$P" $'\x03'          # Ctrl-C the foreground job
wideboi wait --timeout 10s "$P" || wideboi close "$P"
```

## Smoke test

This runs in an isolated, uniquely named session and needs no server
started beforehand:

```bash
S="smoke-$$"
P=$(wideboi -L "$S" split --keep 'echo MAGIC_SMOKE=$((20 * 2 + 2)); exit 7')
wideboi -L "$S" wait "$P"; RC=$?
OUT=$(wideboi -L "$S" capture "$P")
wideboi -L "$S" close "$P"            # last pane: the session ends
[ "$RC" -eq 7 ] || { echo "smoke: wait exit $RC, want 7" >&2; exit 1; }
echo "$OUT" | grep -q 'MAGIC_SMOKE=42' || { echo "smoke: output was: $OUT" >&2; exit 1; }
echo "smoke: ok"
```
