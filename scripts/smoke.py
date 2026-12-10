#!/usr/bin/env python3
"""Scripted acceptance checks for wideboi, asserted on the wire.

Every assertion here is about the bytes wideboi writes to the host pty.
That is deliberate. Plan 1's rendering tests asserted against our own
cell buffer, and two user-visible defects hid there: the cursor is not a
cell, so its absence was unassertable, and no test sent a keystroke far
enough to notice that every shifted key was dropped.

Cases derive from the spec's user-journey list. Add one per feature.
"""

import argparse
import base64
import fcntl
import itertools
import os
import re
import signal
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
from concurrent.futures import ThreadPoolExecutor

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from ptylib import (
    ALT_SCREEN_ENTER, ALT_SCREEN_EXIT, Drainer, spawn_in_pty,
    wait_for_exit, descendants, force_cleanup, ps_rows,
    settle_output, still_alive, private_run_dir, run_main, harness_args,
    wait_until,
)

CUP = re.compile(rb"\x1b\[(\d+);(\d+)H")
DIVIDER = "[│┃]".encode()
# The renderer diffs cell-by-cell, so a divider redrawn at an unchanged
# column may ride on the cursor's position left over from the previous
# write with no cursor move of its own. But whenever a divider's column
# actually changes, that new position requires an absolute cursor move
# (optionally followed by an SGR reset) before the glyph -- so this
# surfaces *new* divider columns appearing in a byte range, which is
# exactly the signal a column-width change should produce.
#
# Since the renderer's incremental-damage rewrite (upstream ultraviolet
# #245) a row can also be repainted with the cells *before* the glyph
# written out first: `ESC[2;81H` then the padding spaces, then the
# glyph. Those spaces are real cells at columns of their own, so the
# glyph's true column is the cursor move's column plus however many
# padding characters preceded it. Matching the run of spaces/SGR and
# adding its length keeps the reported column the position the divider
# was actually drawn at, which is what the assertions are about.
DIVIDER_CUP = re.compile(
    rb"\x1b\[(\d+);(\d+)H((?:\x1b\[[0-9;]*m|[ ])*)" + DIVIDER
)
_SGR = re.compile(rb"\x1b\[[0-9;]*m")
# The status line's "focus: [pane N ★]" prefix is only ever transmitted once
# (the first frame). After that the diffing renderer only rewrites the
# digit itself, addressed by an absolute cursor move to column 14 of the
# status row (len("focus: [pane ") == 13). Combine the one-time literal
# with later positional updates, in stream order, to track the current
# focused pane ID across a whole session.
FOCUS_LITERAL = re.compile(
    rb"(?:\[)?(?:\x1b\[[0-9;]*m)*\xe2\x97\x8f(?:\x1b\[[0-9;]*m)*\s+(\d+)|focus: (?:pane|\[pane) (\d+)"
)


def _focus_digit_re(status_row: int) -> re.Pattern:
    return re.compile(
        rb"\x1b\[" + str(status_row).encode() + rb";(?:4|5|13|14)H(?:\x1b\[[0-9;]*m)*(\d+)"
    )


def focus_pane_id(out: bytes, status_row: int) -> int | None:
    """The most recently reported focused pane ID, or None if never seen."""
    matches = []
    for m in FOCUS_LITERAL.finditer(out):
        d = m.group(1) or m.group(2)
        matches.append((m.start(), int(d)))
    matches += [(m.start(), int(m.group(1))) for m in _focus_digit_re(status_row).finditer(out)]
    if not matches:
        return None
    return max(matches, key=lambda t: t[0])[1]


def divider_columns(out: bytes) -> set[int]:
    """Columns where a divider glyph was drawn via an absolute cursor move.

    A repaint may write the row's leading cells before the glyph, so the
    cursor move names the start of that run, not the divider itself; the
    padding's length (SGR stripped) is what turns it back into a column.
    """
    cols = set()
    for _row, col, padding in DIVIDER_CUP.findall(out):
        cols.add(int(col) + len(_SGR.sub(b"", padding)))
    return cols


# Cursor visibility is the one part of control mode that is assertable
# on the wire. The bar's inversion is an SGR attribute, which survives
# a test only if someone looks for the exact byte; the cursor is a mode
# escape the renderer emits on change. Taking the last one in stream
# order gives the state as of the end of the capture.
CURSOR_VIS = re.compile(rb"\x1b\[\?25(h|l)")


def cursor_visible(out: bytes) -> bool | None:
    """Whether the cursor was last shown or hidden, in stream order."""
    found = CURSOR_VIS.findall(out)
    return None if not found else found[-1] == b"h"


ANSI_ESCAPE = re.compile(rb"\x1b\[[0-9;?]*[a-zA-Z]")


def strip_ansi(b: bytes) -> bytes:
    """Strips ANSI terminal control sequences, returning printable text."""
    return ANSI_ESCAPE.sub(b"", b)


# A plain wideboi probes its socket and *attaches* to whatever answers
# (cmd/wideboi/main.go), so a server running anywhere -- attachcheck's, a
# parallel run's, or the one the developer has open in another terminal
# -- silently captures every session this suite starts. With a server up,
# `make smoke` failed 9 cases.
#
# So every session gets a socket of its own, in a directory private to
# this run. Of its own, not one per run: when nothing answers, a plain
# wideboi spawns a server that *binds* the path (#25), and cases run in
# parallel -- one shared path and the first case's server would capture
# every other case. A real directory, because servers write into it,
# removed at exit because a SIGKILLed server leaves its socket behind --
# unless the run failed, since the logs beside the sockets are the
# first thing to read.
RUNTIME_DIR = private_run_dir("wideboi-smoke-")
_SOCK_IDS = itertools.count()

# SPAWNED is the only state shared across cases, and with --jobs > 1 the
# cases run on separate threads. list.append is atomic under CPython
# today, but the guard's correctness should not rest on that.
SPAWNED_LOCK = threading.Lock()

# The smallest settle ceiling any case may use. See Session.type.
MIN_SETTLE = 3.0

# wideboi emits exactly one "$" of its own, in the DECRQM query
# ESC[?2027$p. Every other "$" on a fresh screen is a pane shell's
# prompt, because ptylib pins PS1="$ ".
_DECRQM = re.compile(rb"\x1b\[\?2027\$p")


def prompts_seen(out: bytes) -> int:
    """How many pane shells have written their prompt."""
    return _DECRQM.sub(b"", out).count(b"$")


# A pane's shell may already exist and have prompted, but that says
# nothing about whether a *typed command* has been parsed and run. Under
# `make -j` contention a shell can echo a typed line and then be starved
# before it execs it, staying "quiet" the whole time -- which is exactly
# the window in which settle_output() declares the screen settled. The
# cases below that type a command and then act on its effect wait for a
# marker the command itself prints (see docs/LESSONS.md: "waits are
# ceilings, not durations"), so a slow shell costs wall-clock time
# instead of producing a false pass.
def run_command(s: "Session", command: str, marker: str, timeout: float = 10.0) -> bool:
    """Type a command and wait until its own sentinel appears.

    `command` is a shell command line; wideboi appends a `printf` of
    `marker` to it so the caller observes the command having *run*
    rather than the screen having gone quiet. Returns whether the
    marker appeared within `timeout`; a False return is a real failure
    the caller reports with its own message, because a command that
    never ran makes the assertion after it meaningless.
    """
    before = len(s.output())
    s.type(f"{command}; printf '%s' '{marker}'\r", settle=1.0)
    try:
        wait_until(lambda: marker.encode() in s.output()[before:],
                   timeout=timeout, what=f"{marker!r} from {command!r}")
        return True
    except TimeoutError:
        return False


def wait_for_bytes(s: "Session", needle: bytes, since: int = 0,
                   timeout: float = 10.0) -> bool:
    """Wait until `needle` appears in output past offset `since`.

    For assertions about something wideboi itself draws (a hints bar, a
    cursor-state change) rather than something a shell prints. Under
    contention the client's 33ms frame tick can be starved, so reading
    the buffer the instant after a keystroke observes a frame that has
    not been produced yet -- the same false-negative shape as reading a
    command's output before it ran (#398).
    """
    try:
        wait_until(lambda: needle in s.output()[since:], timeout=timeout,
                   what=f"{needle!r} on the wire")
        return True
    except TimeoutError:
        return False


def pane_size(s: "Session", command_marker: str, timeout: float = 10.0):
    """Run `stty size` and return its (rows, cols), or None if it never ran.

    `stty size` prints "<rows> <cols>" and nothing else, so its own
    output is the observation -- no separate sentinel needed. Reading
    only the bytes produced *after* the command is typed keeps a size
    from an earlier call from satisfying a later one.
    """
    before = len(s.output())
    s.type("stty size\r", settle=0.5)
    # stty size prints one "<rows> <cols>" line. Wait for one to appear
    # after this call's mark. The echoed command line contains no digits
    # pair, so any match past `before` is real output.
    try:
        wait_until(lambda: re.search(rb"\d+ \d+", s.output()[before:]) is not None,
                   timeout=timeout, what=f"stty size output ({command_marker})")
    except TimeoutError:
        return None
    found = re.findall(rb"(\d+) (\d+)", s.output()[before:])
    return found[-1] if found else None


class Session:
    """A running wideboi in a pty, with helpers to type and observe."""

    def __init__(self, cols=100, rows=30, startup=4.0, env=None, args=None):
        with SPAWNED_LOCK:
            sock = os.path.join(RUNTIME_DIR, f"s{next(_SOCK_IDS)}.sock")
        self.sock = sock
        env = {"WIDEBOI_SOCK": sock, **(env or {})}
        cmd = harness_args("./bin/wideboi", *(args or []))
        self.pid, self.fd = spawn_in_pty(cmd, cols, rows, True, env)
        self.rows = rows
        with SPAWNED_LOCK:
            SPAWNED.append(self.pid)
        self.drainer = Drainer(self.fd)
        self.drainer.start()
        # startup and settle are ceilings now, not durations. Every
        # value a case passes was chosen as "long enough for this to
        # finish", which is exactly the right timeout; waiting for the
        # screen to stop changing turns it into the worst case rather
        # than the every case. Measured: startup settles in 0.154s
        # against this ceiling, a keystroke in 0.10-0.28s.
        #
        # Raised from 1.2s/0.8s when the suite went parallel. Contention
        # roughly doubles per-case latency -- measured 42.9 to 89.3
        # case-seconds at --jobs 8 -- and settle_output returning False
        # does not fail, it just hands the case a half-drawn screen. A
        # ceiling costs nothing when things are fast, so the headroom is
        # free; the old values were the entire margin under load.
        settle_output(self.drainer, timeout=startup)
        # Settling only says wideboi's own chrome stopped changing, and
        # it draws that immediately -- well before either pane shell has
        # exec'd and prompted. A case that types into a pane with no
        # shell behind it gets no echo back, which surfaced under `make
        # -j` contention as "lowercase input never reached the pane".
        #
        # Both panes, because every session starts with two. Bounded by
        # the same ceiling, so a slow shell degrades to the old
        # behaviour rather than hanging.
        deadline = time.monotonic() + startup
        while time.monotonic() < deadline:
            if prompts_seen(self.drainer.output()) >= 2:
                break
            time.sleep(0.02)

    def type(self, text: str, settle=3.0):
        os.write(self.fd, text.encode())
        # Floored, not just defaulted: twenty call sites pass their own
        # settle between 0.5 and 1.6, all chosen serially, and raising
        # only the default would leave exactly those under-provisioned
        # under contention. Each value is a ceiling, so a floor cannot
        # slow a case that settles promptly -- it only stops one being
        # handed a half-drawn screen when the machine is loaded.
        settle_output(self.drainer, timeout=max(settle, MIN_SETTLE))

    def command(self, line: str, timeout: float = 15.0) -> bool:
        """Type a shell command line and wait for the shell to finish it.

        `settle_output` observes *quiet*, and a starved shell echoes a
        typed line and then stays quiet before it has run anything --
        so a case that typed a command and asserted on its effect could
        read a screen the command had not touched yet (issue #398).

        A command that returns to a prompt is observed differently: the
        shell prints its prompt again, and `prompts_seen` counts
        prompts. Waiting for that count to rise is an observation of
        the command having run, not an inference from silence.

        Returns whether a new prompt appeared. A False return means the
        command never finished, so a caller should fail with its own
        message rather than assert on output that was never produced.
        Commands that do not return to a prompt (cat, a full-screen
        program) must not use this.
        """
        before = prompts_seen(self.output())
        self.type(line + "\r")
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if prompts_seen(self.output()) > before:
                return True
            time.sleep(0.02)
        return False

    def output(self) -> bytes:
        return self.drainer.output()

    def cursor_positions(self) -> list[tuple[int, int]]:
        return [(int(r), int(c)) for r, c in CUP.findall(self.output())]

    def close(self) -> None:
        """Tears the session down without asserting anything about how.

        quit_and_reap sends SIGTERM and waits for the ordinary teardown
        path, which costs ~2s: an interactive /bin/sh ignores SIGTERM,
        so pane teardown always burns its full grace before escalating
        to SIGKILL. None of that is the panes -- still_alive returns in
        0.000s -- it is wideboi waiting.

        That contract is real and asserted twice already: by the
        verify-exit target, and by case_quit_restores_and_reaps, the
        only reader of s.leaked. The other 24 cases were each paying 2s
        to re-verify it, which is ~47s of the suite.

        Children are reaped explicitly rather than trusting a SIGKILL'd
        wideboi to have done it. Trading 47 seconds for a process leak
        would be a bad deal, and check_no_strays below is what notices
        if this stops holding.
        """
        # descendants, not pane_children: a pane's shell can leave
        # behind a grandchild that escaped its process group entirely,
        # which is the whole subject of ptyx's reap tests. Direct
        # children miss exactly the process most likely to leak.
        #
        # Such a process often dies anyway, via SIGHUP when the pty
        # master closes -- but that is incidental, and the reap tests
        # exist because it is not guaranteed.
        kids = [p for p, _ in descendants(self.pid)]
        force_cleanup(self.pid)
        for kid in kids:
            try:
                os.kill(kid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        still_alive(kids, 1.0)
        # Hand them to the guard too. Tracking only the wideboi pid
        # would let this path leak a descendant while the suite still
        # reported a clean run.
        with SPAWNED_LOCK:
            SPAWNED.extend(kids)
        if hasattr(self, "sock") and os.path.exists(self.sock):
            try:
                subprocess.run(
                    harness_args("./bin/wideboi", "-s", self.sock, "kill-session"),
                    timeout=3.0,
                    check=False,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )
            except Exception:
                pass
        self.drainer.stop()

    def quit_and_reap(self, sig=signal.SIGTERM, timeout=8.0) -> int | None:
        # descendants, not pane_children: the panes belong to the
        # `wideboi server` this session spawned, so they are
        # grandchildren, and the server itself must go too.
        kids = [p for p, _ in descendants(self.pid)]
        os.kill(self.pid, sig)
        status = wait_for_exit(self.pid, timeout)
        if status is None:
            force_cleanup(self.pid)
        self.drainer.stop()
        self.leaked = still_alive(kids, 2.0)
        return status


def case_launch_shows_two_panes(fail):
    s = Session()
    out = s.output()
    if ALT_SCREEN_ENTER not in out:
        fail("never entered the alt screen")
    if "│".encode() not in out and "┃".encode() not in out:
        fail("no column divider in the first frames")
    if not s.cursor_positions():
        fail("no cursor positioning emitted -- is the cursor being rendered?")
    s.close()


def case_typing_reaches_the_focused_pane(fail):
    s = Session()
    s.command("echo smoke-lower-42")
    if b"smoke-lower-42" not in s.output():
        fail("lowercase input never reached the pane")
    s.close()


def case_shifted_keys_reach_the_pane(fail):
    # The defect that shipped in Plan 1: every ModShift key was dropped.
    s = Session()
    s.command("echo SMOKE_CAPS '!bang'")
    out = s.output()
    if b"SMOKE_CAPS" not in out:
        fail("capital letters never reached the pane")
    if b"!bang" not in out:
        fail("shifted punctuation never reached the pane")
    s.close()


def case_focus_switch_moves_the_cursor(fail):
    s = Session()
    s.command("echo pane-zero")
    before = s.cursor_positions()[-1] if s.cursor_positions() else None
    s.type("\x02l")  # C-b l -> focus right, which exits control mode on its own
    s.command("echo pane-one")
    after = s.cursor_positions()[-1] if s.cursor_positions() else None
    if before is None or after is None:
        fail("no cursor positions observed around a focus switch")
        return
    if before[1] == after[1]:
        fail(f"cursor column did not move across panes: {before} -> {after}")
    if b"pane-one" not in s.output():
        fail("input did not follow focus to the second pane")
    s.close()


def case_click_focuses_pane(fail):
    # Asserted through focus_pane_id, which parses the status line --
    # bytes only wideboi emits -- not through anything the click itself
    # sends. Startup focuses pane 1 at the left; column 95 of a
    # 100-column viewport is inside pane 2 in either layout.
    s = Session()
    if b"\x1b[?1002h" not in s.output():
        fail("startup never enabled mouse drag tracking (DEC 1002)")
    before = focus_pane_id(s.output(), s.rows)
    s.type("\x1b[<0;95;5M\x1b[<0;95;5m")  # SGR left press + release, 1-based
    after = focus_pane_id(s.output(), s.rows)
    s.close()
    if before is None or after is None:
        fail("no focus-pane-id observed around the click")
        return
    if after == before:
        fail(f"clicking column 95 left focus on pane {before}")


def case_drag_copies_over_osc52(fail):
    # The typed command is printf 'AB%sCD' XY; only its *output* reads
    # ABXYCD, so finding that in the clipboard payload proves the text
    # came off the screen rather than out of the echoed command line.
    # And OSC 52 itself is emitted by nothing but wideboi -- the shell
    # never writes one.
    #
    # Scroll layout, so pane 1 starts at column 0. The drag runs from
    # the top-left of its content (1-based row 2: row 1 is the header)
    # down a dozen rows, which covers the prompt, the command and its
    # output on a fresh session.
    s = Session(args=["--layout", "scroll"])
    s.type("printf 'AB%sCD\\n' XY\r")
    s.type("\x1b[<0;1;2M\x1b[<32;20;8M\x1b[<0;30;14m")
    out = s.output()
    s.close()
    m = re.search(rb"\x1b\]52;c;([A-Za-z0-9+/=]*)(?:\x07|\x1b\\)", out)
    if not m:
        fail("no OSC 52 clipboard write after a drag")
        return
    copied = base64.b64decode(m.group(1))
    if b"ABXYCD" not in copied:
        fail(f"clipboard payload lacks the command's output: {copied!r}")


OSC52_WRITE = re.compile(rb"\x1b\]52;c;([A-Za-z0-9+/=]*)(?:\x07|\x1b\\)")
# The pane runs this; "passthrough-ok" in base64. The echo's output reads
# osc52-done-42 only once the shell has executed the line -- the typed
# text shows $((40+2)) -- so seeing it proves the printf ran, which
# output going quiet does not on a loaded machine (#398).
OSC52_COMMAND = "printf '\\033]52;c;%s\\a' cGFzc3Rocm91Z2gtb2s=; echo osc52-done-$((40+2))\r"
OSC52_DONE = b"osc52-done-42"


def osc52_payloads(out: bytes) -> list[bytes]:
    return [base64.b64decode(m) for m in OSC52_WRITE.findall(out)]


def case_pane_osc52_passes_through(fail):
    # The pane's printf emits OSC 52 itself; wideboi must re-emit it to
    # the host. The typed command line holds the base64 only as plain
    # text, never after ESC ] 52 ; c ; -- so a match is the passthrough.
    # SSH_TTY is set because that is the scenario, and so that
    # writeLocalClipboard does not run pbcopy on the dev's machine.
    s = Session(args=["--layout", "scroll"], env={"SSH_TTY": "/dev/null"})
    s.type(OSC52_COMMAND)
    try:
        wait_until(lambda: b"passthrough-ok" in osc52_payloads(s.output()), timeout=5.0,
                   what="the pane's OSC 52 on the host terminal")
    except TimeoutError:
        fail(f"pane OSC 52 never reached the host terminal; OSC 52 payloads seen: {osc52_payloads(s.output())!r}")
    s.close()


def case_disable_clipboard_blocks_pane_osc52(fail):
    # The same pane copy with the client told to ignore pane clipboard
    # writes: no OSC 52 may reach the host at all. The sentinel proves
    # the printf ran; the settle after it covers server-side delivery,
    # which no longer depends on the shell being scheduled.
    s = Session(args=["--layout", "scroll", "--disable-clipboard"], env={"SSH_TTY": "/dev/null"})
    s.type(OSC52_COMMAND)
    try:
        wait_until(lambda: OSC52_DONE in s.output(), timeout=5.0, what="the command's sentinel")
    except TimeoutError:
        fail("the pane never ran the OSC 52 command, so the check would prove nothing")
        s.close()
        return
    settle_output(s.drainer, timeout=MIN_SETTLE)
    out = s.output()
    s.close()
    if b"\x1b]52;" in out:
        fail("--disable-clipboard still wrote an OSC 52 to the host terminal")


def case_click_reaches_mouse_tracking_child(fail):
    # The child turns on SGR mouse tracking, reads the nine raw bytes of
    # one press report (ESC [ < 0 ; 5 ; 4 M), and prints them as hex.
    # "1b 5b 3c" is ESC [ < -- the start of an SGR
    # mouse report -- and appears nowhere in the typed command, so
    # finding it means the click was forwarded and encoded for the
    # child rather than consumed by wideboi or echoed back.
    #
    # Scroll layout keeps pane 1, the focused one, at the left edge.
    s = Session(args=["--layout", "scroll"])
    s.type("stty raw -echo; printf '\\033[?1000h\\033[?1006h'; "
           "dd bs=1 count=9 2>/dev/null | od -An -tx1; "
           "printf '\\033[?1000l\\033[?1006l'; stty sane\r")
    before = len(s.output())
    s.type("\x1b[<0;5;5M\x1b[<0;5;5m")
    landed = s.output()[before:]
    s.close()
    # Matched on whitespace, not a literal: od's column spacing varies
    # by platform, and wideboi's renderer may re-space the cells.
    if not re.search(rb"1b\s+5b\s+3c", landed):
        fail("a click in a mouse-tracking pane never reached the child")


def case_new_column_opens_pane(fail):
    # "Typing reaches a pane" is true whether or not a column ever opened
    # -- ctrl+n used to be routed to VerbNewColumn and to the pane itself
    # equally well as far as that assertion could tell. Pin down the
    # verb's actual effect instead: the focused pane ID must change, and
    # the next input must land in that new, distinct pane.
    s = Session()
    before_focus = focus_pane_id(s.output(), s.rows)
    before_len = len(s.output())
    s.type("\x02n")  # C-b n -> new column, which exits control mode on its own
    after_focus = focus_pane_id(s.output(), s.rows)
    if before_focus is None or after_focus is None:
        fail("no focus-pane-id observed around C-b n")
        return
    if after_focus == before_focus:
        fail(f"C-b n did not change the focused pane: still pane {after_focus}")
    s.command("echo pane-three")
    landed = s.output()[before_len:]
    if b"pane-three" not in landed:
        fail("input did not reach the newly opened column pane")
    s.close()


def case_cycle_width(fail):
    # As with new-column, "typing reaches a pane" cannot distinguish a
    # cycled width from a no-op -- the same pane keeps taking input
    # either way. The client draws a "│" divider at the right edge of
    # every column short of the far edge, so a genuine width change must
    # move that divider to a column it was not at before.
    s = Session()
    before_cols = divider_columns(s.output())
    before_len = len(s.output())
    s.type("\x02w")  # C-b w -> cycle width, which exits control mode on its own
    moved_to = divider_columns(s.output()[before_len:]) - before_cols
    if not moved_to:
        fail(f"C-b w did not move any column divider off of {sorted(before_cols)}")
    s.command("echo cycled-width")
    if b"cycled-width" not in s.output():
        fail("input failed to reach pane after cycling column width")
    s.close()


def case_grow_and_shrink_width(fail):
    s = Session()
    before_cols = divider_columns(s.output())
    before_len = len(s.output())
    # C-b p -> grow width by 10 cells
    s.type("\x02p")
    moved_to = divider_columns(s.output()[before_len:]) - before_cols
    if not moved_to:
        fail(f"C-b p did not move any column divider off of {sorted(before_cols)}")

    # C-b C-o C-o -> repeated shrink width by 10 cells twice (tests ctrl repeat form!)
    shrunk_len = len(s.output())
    s.type("\x02\x0f\x0f")  # \x0f is ctrl+o
    shrunk_cols = divider_columns(s.output()[shrunk_len:])
    if not shrunk_cols:
        fail("C-b C-o C-o did not observe any column dividers after shrink")

    s.command("echo width-adjusted")
    if b"width-adjusted" not in s.output():
        fail("input failed to reach pane after growing and shrinking width")
    s.close()


def case_prefix_routes_verbs(fail):
    # The whole point of the plan: verbs reachable without the terminal
    # being configured to send Option as Meta.
    s = Session()
    s.type("\x02n")  # C-b n -> new column, which exits control mode on its own
    s.command("echo prefix-pane3")
    if b"prefix-pane3" not in s.output():
        fail("C-b n failed to create a new column and accept input")
    s.type("\x02h")  # C-b h -> focus left, which exits control mode on its own
    s.command("echo back-in-pane2")
    if b"back-in-pane2" not in s.output():
        fail("C-b h failed to move focus left")
    s.close()


def case_control_mode_is_visible_and_escapable(fail):
    # A mode you cannot tell you are in is worse than no mode. The hints bar
    # appears with charcoal background (48;5;236) and the cursor hides
    # (DECTCEM), while the bottom status bar remains visible.
    s = Session()
    s.command("echo before-mode")
    if cursor_visible(s.output()) is not True:
        fail("cursor was not visible before entering control mode")
    before = len(s.output())

    s.type("\x02")  # C-b, and stay there
    # Wait for the redraw rather than reading the instant after the
    # keystroke: a starved frame tick has not drawn the hints bar yet.
    if not wait_for_bytes(s, b"48;5;236", since=before):
        fail("entering control mode did not show charcoal hints bar (no 48;5;236 on the wire)")
    entered = s.output()[before:]
    if cursor_visible(s.output()) is not False:
        fail("entering control mode did not hide the cursor")
    plain = strip_ansi(entered)
    if b"q quit" not in plain:
        fail("control mode did not show the verb menu")
    if b"for commands" not in plain and b"for commands" not in strip_ansi(s.output()):
        fail("status bar not visible during control mode")
    mid = len(s.output())

    s.type("\x1b")  # escape
    # Escape's effect is another redraw; wait for the cursor to come
    # back rather than sampling once.
    try:
        wait_until(lambda: cursor_visible(s.output()) is True, timeout=10.0,
                   what="cursor restored after leaving control mode")
    except TimeoutError:
        pass
    if cursor_visible(s.output()) is not False and cursor_visible(s.output()) is None:
        fail("no cursor state observed after leaving control mode")
    if cursor_visible(s.output()) is not True:
        fail("leaving control mode did not restore the cursor")
    if b"for commands" not in s.output():
        fail("leaving control mode did not retain the normal status line")

    s.command("echo after-mode")
    if b"after-mode" not in s.output():
        fail("input did not reach the pane after leaving control mode")
    s.close()


def case_ctrl_repeat_moves_two_columns(fail):
    # C-h C-h must move two columns on one prefix. Plain h h no longer
    # does this: an unmodified verb exits control mode on the first h,
    # so the second h would land in a pane as a literal letter -- that
    # is deliberate now (case_unmodified_verb_exits_control_mode), and
    # ctrl+h is the repeat form that stays in the mode instead.
    #
    # A new column is inserted right after the currently focused one,
    # not at the end -- so two "\x02n"s from the default two panes
    # leave the strip in column order [1, 3, 4, 2] with focus on 4. One
    # C-h reaches 3; a second is required to reach 1. That is what
    # makes this case able to fail if only one repeat actually fired.
    #
    # The focus check is the only assertion here on purpose: anything
    # that types further text afterward and greps for it in the output
    # cannot fail on a stuck mode, because the terminal echoes typed
    # bytes whether or not they land where intended. focus_pane_id reads
    # a structured escape sequence, not echoed keystrokes -- but only
    # once control mode has ended: while it is active, the status row
    # shows the verb menu instead of the "focus: [pane N]" hint, so the
    # check has to come after leaving, not while the repeat is live.
    s = Session()
    s.type("\x02n")   # columns: [1, 3, 2], focus 3
    s.type("\x02n")   # columns: [1, 3, 4, 2], focus 4
    s.type("\x02")    # enter control mode
    s.type("\x08")    # C-h: focus left, 4 -> 3, stay
    s.type("\x08")    # C-h: focus left, 3 -> 1, stay
    s.type("\x1b")    # leave control mode
    if focus_pane_id(s.output(), s.rows) != 1:
        fail(f"focus did not reach pane 1 after C-h C-h: got pane {focus_pane_id(s.output(), s.rows)}")
    s.close()


def case_move_column_reorders(fail):
    # Startup is columns [1, 2], focus 1. Two new columns make
    # [1, 3, 4, 2] with focus on 4 (a new column lands right after the
    # focused one). C-y moves 4 left and stays in control mode; the
    # plain y moves it again and leaves: [4, 1, 3, 2], focus still 4,
    # because focus follows the card.
    #
    # The focus check alone would pass after zero, one or two moves.
    # The position jump below tells all three apart: position 2 is
    # pane 1 after two moves, 4 after one, 3 after none.
    s = Session(cols=100, rows=30)
    s.type("\x02n", settle=1.2)
    s.type("\x02n", settle=1.2)
    s.type("\x02\x19y")  # C-b C-y y
    if focus_pane_id(s.output(), s.rows) != 4:
        fail(f"focus did not follow the moved card: got pane {focus_pane_id(s.output(), s.rows)}")
    s.type("\x02" "2")   # position 2
    if focus_pane_id(s.output(), s.rows) != 1:
        fail(f"position 2 is pane {focus_pane_id(s.output(), s.rows)}, want 1 -- "
             "4 for one move, 3 for none")
    s.close()


def case_digit_and_last_pane_jumps(fail):
    # Startup: columns [1, 2], focus 1. Every assertion reads the status
    # line through focus_pane_id -- only wideboi emits it -- never text
    # the keystrokes might have echoed.
    s = Session()
    s.type("\x02l")      # focus right -> 2
    if focus_pane_id(s.output(), s.rows) != 2:
        fail(f"C-b l did not reach pane 2: got {focus_pane_id(s.output(), s.rows)}")
    s.type("\x02\t")     # previous pane -> 1
    if focus_pane_id(s.output(), s.rows) != 1:
        fail(f"C-b tab did not flip back to pane 1: got {focus_pane_id(s.output(), s.rows)}")
    s.type("\x02" "0")   # last column -> 2
    if focus_pane_id(s.output(), s.rows) != 2:
        fail(f"C-b 0 did not reach the last column: got {focus_pane_id(s.output(), s.rows)}")
    s.type("\x02" "1")   # first column -> 1
    if focus_pane_id(s.output(), s.rows) != 1:
        fail(f"C-b 1 did not reach the first column: got {focus_pane_id(s.output(), s.rows)}")
    s.close()


def case_doubled_prefix_reaches_the_pane(fail):
    # Without this there is no way to type the prefix byte at all, and
    # readline's backward-char becomes unreachable in every pane.
    #
    # stty first for the same reason case_reclaimed_control_keys_pass_through
    # needs it: on a canonical-mode pty the kernel's line discipline eats
    # some control bytes before cat ever reads them.
    s = Session()
    # Raw tty before the prefix bytes, observed via cat's own marker
    # rather than inferred from quiet (issue #398).
    if not run_command(s, "stty -icanon -iexten -echo; cat -v", "doubled-ready"):
        fail("the pane never reached a raw tty; the prefix bytes would be eaten by the line discipline")
        s.close()
        return
    settle_output(s.drainer, timeout=MIN_SETTLE)
    before = len(s.output())
    os.write(s.fd, b"\x02\x02")
    time.sleep(0.6)
    s.type("\r", settle=1.2)
    if b"^B" not in s.output()[before:]:
        fail("a doubled prefix did not put a literal ctrl+b into the pane")
    s.close()


def case_reclaimed_control_keys_pass_through(fail):
    # ctrl+q and ctrl+o existed only as the escape hatch for a terminal
    # that would not send Option as Meta. The prefix is that hatch now,
    # so these belong to the pane again -- ctrl+q is XON/XOFF resume and
    # ctrl+o is readline's operate-and-get-next.
    s = Session()
    # Wait for cat's own readiness marker, not for the screen to go
    # quiet: a starved shell echoes the line and stays quiet *before*
    # running stty, so settling would hand the case a tty still in
    # canonical mode with -ixon unset -- and then the kernel swallows
    # ctrl+q as XON (issue #398).
    if not run_command(s, "stty -icanon -iexten -ixon -echo; cat -v", "reclaimed-ready"):
        fail("the pane never reached a raw, -ixon tty; the key assertions would prove nothing")
        s.close()
        return
    settle_output(s.drainer, timeout=MIN_SETTLE)
    before = len(s.output())
    for byte in (b"\x11", b"\x0f"):  # ctrl+q, ctrl+o
        os.write(s.fd, byte)
        time.sleep(0.5)
    s.type("\r", settle=1.2)
    seen = s.output()[before:]
    for name, mark in (("ctrl+q", b"^Q"), ("ctrl+o", b"^O")):
        if mark not in seen:
            fail(f"{name} is still claimed by the multiplexer; the pane should have it now")
    s.close()


def case_custom_prefix_from_env(fail):
    # Configurability is not a later nicety: running wideboi inside tmux
    # collides on ctrl+b, and the whole justification for claiming a
    # shell key is that the user can move it.
    s = Session(env={"WIDEBOI_PREFIX": "ctrl+a"})
    out = s.output()
    if b"C-a for commands" not in out:
        fail("status line does not name the configured prefix")
    s.type("\x01n")  # C-a n -> new column, which exits control mode on its own
    s.command("echo custom-prefix-pane")
    if b"custom-prefix-pane" not in s.output():
        fail("the configured prefix did not route a verb")
    s.close()


def case_config_file_and_key_remapping(fail):
    with tempfile.NamedTemporaryFile("w", suffix=".toml", delete=False) as f:
        f.write('prefix = "ctrl+a"\nlayout = "cards"\n[keys]\nkill_pane = "k"\nscroll_up = "e"\n')
        cfg_path = f.name
    try:
        s = Session(args=["-c", cfg_path])
        out = s.output()
        if b"C-a for commands" not in out:
            fail("status line does not name the configured prefix from config file")
        s.type("\x01")  # ctrl+a enters control mode
        out = strip_ansi(s.output())
        if b"k kill" not in out:
            fail("status line does not show remapped 'k kill'")
        if b"hjel move" not in out:
            fail("status line does not show updated movement 'hjel move'")
        s.close()
    finally:
        try:
            os.unlink(cfg_path)
        except OSError:
            pass


def case_config_key_list_alias_moves_focus(fail):
    # A list entry's second key is an alias; typing it must move focus.
    # Startup focuses pane 1 on the left, as case_click_focuses_pane
    # relies on, so focus_right has somewhere to go.
    with tempfile.NamedTemporaryFile("w", suffix=".toml", delete=False) as f:
        f.write('[keys]\nfocus_right = ["l", "g"]\n')
        cfg_path = f.name
    try:
        s = Session(args=["-c", cfg_path])
        before = focus_pane_id(s.output(), s.rows)
        s.type("\x02g")  # C-b g -> the alias for focus_right
        after = focus_pane_id(s.output(), s.rows)
        s.close()
        if before is None or after is None:
            fail("no focus-pane-id observed around the alias")
            return
        if after == before:
            fail(f"alias g for focus_right left focus on pane {before}")
    finally:
        os.unlink(cfg_path)



# The OSC 133 case is back, and asserts through focus_pane_id.
#
# Its predecessor was deleted rather than patched, because it passed for
# that feature's entire broken life: it echoed a command into a pane and
# grepped the wire for the text it had just typed, which proves the pane
# echoes and nothing else. The handler underneath never matched a single
# sequence. See docs/LESSONS.md, "A smoke test that types a command and
# then greps for its own text proves nothing."
#
# This version writes the escape sequences into a pane and then asks the
# multiplexer a question only a working handler can answer: which pane
# does smart jump choose? The answer arrives as the focused-pane digit
# in the status line, which no amount of pane echo can fake.
def case_osc133_status_drives_smart_jump(fail):
    s = Session()

    s.type("\x02l")                                  # focus pane 2
    s.type("printf '\\033]133;D;1\\007'\r")           # mark pane 2 failed
    s.type("\x02h")                                  # back to pane 1

    if focus_pane_id(s.output(), s.rows) != 1:
        s.close()
        fail("setup did not return focus to pane 1")
        return

    before = len(s.output())
    s.type("\x02a")                                  # smart jump
    landed = focus_pane_id(s.output()[before:], s.rows)
    s.close()

    if landed != 2:
        fail(f"smart jump landed on pane {landed}, want the failed pane 2")


def case_status_dashboard_opens_and_navigates(fail):
    s = Session()
    s.type("\x02s")  # open status dashboard

    # Wait for dashboard output
    deadline = time.time() + 3.0
    saw_header = False
    while time.time() < deadline:
        if b"PANE ID" in s.output():
            saw_header = True
            break
        time.sleep(0.05)

    if not saw_header:
        s.close()
        fail("status dashboard did not render table header")
        return

    # Press Enter to jump to selected pane
    s.type("\r")
    deadline = time.time() + 3.0
    landed = 0
    while time.time() < deadline:
        landed = focus_pane_id(s.output(), s.rows)
        if landed != 0 and landed != 3:
            break
        time.sleep(0.05)

    s.close()
    if landed == 0 or landed == 3:
        fail(f"Enter on dashboard did not jump to an active pane (focus={landed})")


# CardStrategy shipped complete in Plan 8 and was unreachable until
# Plan 17 -- nothing outside a test ever called Strip.SetStrategy. This
# asserts the toggle actually reaches the client's placement maths.
#
# Asserted on the cursor, not on divider columns: the dividers do move,
# but the renderer emits them inside line runs rather than behind an
# absolute cursor move, so divider_columns' CUP-then-glyph pattern does
# not see them on a repaint. The focused pane's origin shifts when the
# fan opens, and the cursor goes with it -- same observable
# case_focus_switch_moves_the_cursor uses.
def case_card_layout_toggles(fail):
    s = Session()
    s.type("\x02n")                       # third pane, so there is a fan

    positions = s.cursor_positions()
    if not positions:
        fail("no cursor position reported before toggling")
        return
    default_col = positions[-1][1]

    s.type("\x02c")                       # toggle away from the default
    toggled_col = s.cursor_positions()[-1][1]

    s.type("\x02c")                       # and back
    back_col = s.cursor_positions()[-1][1]
    s.close()

    if toggled_col == default_col:
        fail(f"the toggled layout left the focused pane at column {default_col}; "
             "the toggle never reached the placement maths")
    if back_col != default_col:
        fail(f"toggling back landed at column {back_col}, want {default_col}")


def case_scroll_mode_marks_off_screen_panes(fail):
    # Issue #48: a pane scrolled fully out of view in scroll mode has no
    # placement at all. The client counts those and draws "+N" on the
    # header row. The in-process tests cover the counting; this covers
    # the marker surviving the renderer onto the wire.
    s = Session(cols=100, args=["--layout", "scroll"])
    mark = len(s.output())
    if "scroll · ".encode() not in s.output():
        fail("status line does not show 'scroll' for a --layout scroll session (#91)")
    if b"+1" in s.output():
        fail("marker drawn before any pane was off-screen")
    # Three columns do not fit in 100 cells, and focus on the newest
    # scrolls pane 1 fully off the left edge.
    s.type("\x02n")
    landed = s.output()[mark:]
    s.close()
    if b"+1" not in landed:
        fail("no +1 marker for the pane scrolled off the left edge")


def case_quit_restores_and_reaps(fail):
    s = Session()
    s.command("echo before-quit")
    status = s.quit_and_reap()
    if status is None:
        fail("did not exit after a signal")
        return
    if not os.WIFSIGNALED(status):
        fail(f"exited normally (code {os.WEXITSTATUS(status)}) instead of by signal")
    if not s.drainer.saw(ALT_SCREEN_EXIT):
        fail("never left the alt screen -- the terminal would be stranded")
    if s.leaked:
        fail(f"leaked pane processes: {s.leaked}")


def case_exit_from_control_mode_restores_cursor(fail):
    s = Session()
    s.type("\x02")  # The control menu hides the host cursor.
    if cursor_visible(s.output()) is not False:
        fail("control mode did not hide the cursor before exit")
    status = s.quit_and_reap()
    if status is None:
        fail("did not exit after a signal")
        return
    out = s.output()
    alt_exit = out.rfind(ALT_SCREEN_EXIT)
    if alt_exit < 0:
        fail("never left the alt screen")
    elif cursor_visible(out[alt_exit:]) is not True:
        fail("cursor remained hidden after leaving the alt screen")
    if s.leaked:
        fail(f"leaked pane processes: {s.leaked}")


def case_status_line_names_the_prefix(fail):
    # Normal mode's only affordance is the hint. If it goes missing, a
    # new user has no way to discover that any verbs exist.
    s = Session()
    out = s.output()
    if b"$mod" in out:
        fail("status line renders the literal placeholder '$mod'")
    if b"C-b for commands" not in out:
        fail("status line never tells the user how to reach the verbs")
    # #91: the layout tag sits right before the hint. Cards is the
    # default, and the first frame draws the whole line as one literal.
    if "cards · C-b for commands".encode() not in out:
        fail("status line does not show the default layout ('cards') before the hint")
    if b"alt+" in out:
        fail("status line still advertises the removed alt bindings")
    s.close()


def case_control_mode_names_every_entry_at_80_columns(fail):
    # 80 is the commonest terminal width and cmd/wideboi's own fallback
    # when the host reports no size. h/j/k/l collapse into one "hjkl
    # move" entry precisely so the whole menu still fits here: the
    # descriptive form needs 81 cells against a budget of 79.
    s = Session(cols=80, rows=24)
    s.type("\x02")
    out = strip_ansi(s.output())
    for verb in (b"hjkl move", b"n new", b"w width", b"x kill",
                 b"a attn", b"? help", b"q quit", b"esc exit"):
        if verb not in out:
            fail(f"at 80 columns control mode never shows {verb.decode()!r}")
    # Every session is on a socket now (#25), so detach is real from a
    # plain wideboi too -- the commonest way to start one.
    if b"d detach" not in out:
        fail("at 80 columns control mode never shows 'd detach'")
    s.type("\x1b")
    s.close()


def case_ctrl_repeats_control_mode(fail):
    # The feature, typed as real bytes. A unit test that synthesises
    # KeyPressEvent{Code:'l', Mod:ModCtrl} proves the router, not the
    # binding: MatchString returns false indistinguishably for "not
    # pressed" and "name I can never produce".
    #
    # 0x02 = C-b, 0x0c = C-l, 0x6c = plain l. Columns are [1, 3, 4, 2]
    # with focus on 4: the first C-l reaches the last column, 2, and the
    # second clamps there rather than wrapping. The final plain l clamps
    # again and exits the mode, so focus stays on pane 2 throughout --
    # the actual two-hop repeat is what case_ctrl_repeat_moves_two_columns
    # pins; this case's job is the mode-exit proof below, not movement.
    s = Session(cols=100, rows=30)
    s.type("\x02n", settle=1.2)   # a third column
    s.type("\x02n", settle=1.2)   # a fourth
    s.type("\x02")                # enter control mode
    s.type("\x0c")                # C-l: focus right, stay
    s.type("\x0c")                # C-l: focus right (clamped), stay
    if cursor_visible(s.output()) is not False:
        fail("cursor is visible mid-repeat; control mode should hide it")
    s.type("l")                   # plain l: focus right (clamped), exit
    out = s.output()
    if focus_pane_id(out, s.rows) != 2:
        fail(f"expected focus on pane 2, got {focus_pane_id(out, s.rows)}")
    # Typing must now reach the pane, which is the proof the mode ended.
    # Wait for the command's own output rather than the echo of the
    # typed line: under load the echo can land while the shell is still
    # starved, and the assertion would pass or fail on scheduling.
    if not run_command(s, "echo ctrl-repeat-done", "ctrl-repeat-ran"):
        fail("still in control mode after an unmodified verb -- the mode did not exit")
    s.close()


def case_unmodified_verb_exits_control_mode(fail):
    s = Session()
    s.type("\x02")
    s.type("l")
    s.command("echo one-shot-done")
    if b"one-shot-done" not in s.output():
        fail("an unmodified verb did not leave control mode")
    s.close()


def case_unknown_key_exits_control_mode(fail):
    # A keystroke that did nothing must never strand you in a mode that
    # eats the next one.
    s = Session()
    s.type("\x02")
    s.type("z")          # not a verb
    s.command("echo unknown-exits")
    if b"unknown-exits" not in s.output():
        fail("an unknown key left the session stuck in control mode")
    s.close()


def case_help_overlay_opens_and_any_key_dismisses(fail):
    s = Session(cols=100, rows=30)
    s.type("\x02?", settle=1.0)
    out = s.output()
    if b"hold ctrl to stay in control mode" not in out:
        fail("? did not raise the help overlay")
    # j and k share one overlay line since #80/#74 (TestHelpOverlayFitsAt80x24).
    if b"scroll this pane's history down / up" not in out:
        fail("the overlay does not describe the bindings")

    before = len(s.output())
    # k dismisses, and must NOT also scroll.
    s.type("k", settle=1.0)
    after = s.output()[before:]
    if b"hold ctrl to stay" in after:
        fail("the overlay redrew after the dismissing key")

    # The check above cannot fail in either direction: ultraviolet only
    # emits *changed* cells, so if k dismissed the overlay the text is
    # simply not re-emitted (passes), and if k did nothing the frame is
    # identical and nothing is emitted at all (also passes). Force a
    # redraw instead: press ? again. If k returned to control mode, this
    # reopens the overlay and repaints its text. If k did nothing, the
    # overlay was still up and this ? is consumed as *its* dismissing
    # key instead -- so the text does not appear, and now the two states
    # disagree.
    before = len(s.output())
    s.type("?", settle=1.0)
    reopened = s.output()[before:]
    if b"hold ctrl to stay in control mode" not in reopened:
        fail("the overlay did not reopen on a second '?' -- k may never have dismissed it")

    # Dismiss this second overlay, then leave control mode entirely and
    # confirm typing reaches the pane again.
    s.type("k", settle=1.0)
    s.type("\x1b", settle=0.5)
    s.command("echo help-dismissed")
    if b"help-dismissed" not in s.output():
        fail("could not get back to typing after dismissing help")
    s.close()


def case_search_history_and_restore(fail):
    s = Session(cols=100, rows=30)
    # The command text contains no literal needle, so the only history
    # match comes from the shell's output, not readline's command echo.
    s.type("printf 'prefix-%b-suffix\\n' '\\156\\145\\145\\144\\154\\145'\r")
    s.type("seq 1 40\r")
    s.type("printf 'live-tail-marker\\n'\r")
    before = len(s.output())
    s.type("\x02/needle\r")
    # The snapshot reply can arrive after the first quiet window. Wait
    # for the actual historical row, which was off-screen before search.
    deadline = time.monotonic() + 3.0
    while time.monotonic() < deadline:
        found = s.output()[before:]
        if b"prefix-needle-suffix" in found:
            break
        time.sleep(0.02)
    found = s.output()[before:]
    if b"prefix-needle-suffix" not in found:
        fail("search did not repaint the earlier matching row")
    before_restore = len(s.output())
    s.type("\x1b")
    deadline = time.monotonic() + 3.0
    while time.monotonic() < deadline and b"live-tail-marker" not in s.output()[before_restore:]:
        time.sleep(0.02)
    if b"live-tail-marker" not in s.output()[before_restore:]:
        fail("Escape did not restore the prior pane view")
    s.close()


def case_help_overlay_works_after_a_focus_switch(fail):
    # A focus switch starts an 8-frame wipe. This does not prove help
    # wins the race against the wipe -- the wipe self-clears in ~128ms
    # (8 frames at the 16ms tick), well inside this case's settle time,
    # so the overlay would show up here even with the layers in the
    # wrong order. The actual precedence is asserted directly, without a
    # terminal, by TestLayerLockedPrecedence in
    # internal/client/help_overlay_test.go. This case is just an
    # integration check that raising help right after a focus switch
    # still works end to end.
    s = Session(cols=100, rows=30)
    s.type("\x02")
    os.write(s.fd, b"l")     # focus right: starts a wipe
    os.write(s.fd, b"\x02?")  # and immediately raise help
    time.sleep(1.0)
    if b"hold ctrl to stay in control mode" not in s.output():
        fail("help raised during a wipe never appeared")
    s.type("k", settle=0.5)
    s.type("\x1b", settle=0.5)
    s.close()


def case_shell_control_keys_pass_through(fail):
    # cat -v echoes control bytes visibly as ^X, so we can see exactly
    # which ones survive the multiplexer's binding matrix. Plain "cat -v"
    # is not enough: on a canonical-mode pty (the pane's default), the
    # kernel's own line discipline treats ctrl+w as WERASE and silently
    # eats it before cat ever reads it -- a false negative that exists
    # even with wideboi entirely out of the picture. Disabling icanon
    # and iexten first removes that kernel-level interception so this
    # only measures what the multiplexer itself does with the byte.
    s = Session()
    # Same reason as the reclaimed-keys case: the kernel's line
    # discipline eats these bytes until stty has actually run, and
    # "quiet" does not prove it has (issue #398).
    if not run_command(s, "stty -icanon -iexten -echo; cat -v", "shellkeys-ready"):
        fail("the pane never reached a raw tty; the key assertions would prove nothing")
        s.close()
        return
    settle_output(s.drainer, timeout=MIN_SETTLE)
    before = len(s.output())
    for byte in (b"\x17", b"\x0c", b"\x0e", b"\x08"):  # ctrl+w l n h
        os.write(s.fd, byte)
        time.sleep(0.5)
    s.type("\r", settle=1.2)
    seen = s.output()[before:]
    for name, mark in (("ctrl+w", b"^W"), ("ctrl+l", b"^L"),
                       ("ctrl+n", b"^N"), ("ctrl+h", b"^H")):
        if mark not in seen:
            fail(f"{name} was swallowed by the multiplexer; the shell needs it")
    s.close()


def case_host_resize_resizes_panes(fail):
    # A pane's child must learn its new size, or it keeps wrapping at the
    # old width and full-screen apps lay out wrong.
    #
    # This only asserts the whole (rows, cols) pair changes, not cols
    # specifically: for a *fully visible, focused* pane, a plain host
    # resize is only ever supposed to change rows -- column width is the
    # column's own property, independent of the host's size (see
    # case_partly_clipped_pane_keeps_full_width, and the layout spec's
    # invariant 4). Rows changing is what proves SIGWINCH actually reached
    # the child at all.
    s = Session(cols=120, rows=30)
    before = pane_size(s, "host-resize initial")
    if before is None:
        fail("could not read the pane's initial size")
        s.close()
        return

    mark = len(s.output())
    fcntl.ioctl(s.fd, termios.TIOCSWINSZ, struct.pack("HHHH", 20, 70, 0, 0))
    deadline = time.monotonic() + 3.0
    while time.monotonic() < deadline and b"\x1b[20;" not in s.output()[mark:]:
        time.sleep(0.02)
    settle_output(s.drainer, timeout=2.0)
    after = pane_size(s, "host-resize after")
    if after is None:
        fail("pane produced no size output after the host resized")
    elif after == before:
        fail(f"pane size unchanged after host resize: {before} -- SIGWINCH never reached the child")
    s.close()


def case_partly_clipped_pane_keeps_full_width(fail):
    # Regression guard: a column scrolled mostly off-screen must keep its
    # own full logical width. Resizing it down to whatever sliver is on
    # screen -- what an earlier version of this fix actually shipped --
    # corrupts its line layout and lies to its child about its own width,
    # even though nothing about the pane itself changed; only a neighbor's
    # share of the screen did.
    s = Session(cols=120, rows=30)

    s.type("\x02l")  # C-b l -> focus right, onto pane 2, which exits control mode on its own
    first = pane_size(s, "clipped initial")
    if first is None:
        fail("could not read pane 2's initial size")
        s.close()
        return
    before_cols = first[1]
    s.type("\x02h")  # C-b h -> focus back to pane 1, leaving pane 2 unfocused, exits on its own

    # Narrow enough that two full-width columns no longer both fit: pane 1
    # (focused) stays fully visible, pane 2 is scrolled down to a sliver.
    mark = len(s.output())
    fcntl.ioctl(s.fd, termios.TIOCSWINSZ, struct.pack("HHHH", 20, 70, 0, 0))
    deadline = time.monotonic() + 3.0
    while time.monotonic() < deadline and b"\x1b[20;" not in s.output()[mark:]:
        time.sleep(0.02)
    settle_output(s.drainer, timeout=2.0)

    s.type("\x02l")  # C-b l -> focus pane 2, which exits control mode on its own
    after = pane_size(s, "clipped after focus")
    if after is None:
        fail("pane 2 produced no size output after being focused post-resize")
        s.close()
        return
    after_cols = after[1]
    if after_cols != before_cols:
        fail(
            f"partly-clipped pane's column width changed from "
            f"{before_cols.decode()} to {after_cols.decode()} -- a "
            "partly-covered pane must keep its full logical width"
        )
    s.close()


def case_command_prompt_and_palette(fail):
    s = Session(cols=100, rows=30)
    # 1. Test prompt spawn and cancellation with Esc
    s.type("\x02:", settle=1.0)
    s.type("\x1b", settle=1.0)
    if not run_command(s, "echo prompt-cancel-check", "prompt-cancel-done"):
        fail("could not type in original pane after prompt was cancelled with Esc")

    # 2. Test palette spawn and cancellation with Esc
    s.type("\x02 ", settle=1.0)
    s.type("\x1b", settle=1.0)
    if not run_command(s, "echo palette-cancel-check", "palette-cancel-done"):
        fail("could not type in original pane after palette was cancelled with Esc")

    s.close()


def case_palette_detach(fail):
    s = Session(cols=100, rows=30)
    # Open palette
    s.type("\x02 ", settle=1.0)
    # Type detach and Enter
    s.type("detach\r", settle=1.0)

    status = wait_for_exit(s.pid, 5.0)
    if status is None:
        fail("palette detach did not exit client within timeout")
        s.close()
        return

    if os.WEXITSTATUS(status) != 0:
        fail(f"palette detach exited with status {os.WEXITSTATUS(status)}")

    out = s.output()
    if b"detached" not in out:
        fail("detach notice missing from output after palette detach")

    s.close()


def case_idle_emits_no_bytes(fail):
    s = Session()
    if not settle_output(s.drainer, timeout=5.0):
        fail("wideboi never settled after startup")
        s.close()
        return
    initial_len = len(s.output())
    time.sleep(0.5)
    idle_bytes = len(s.output()) - initial_len
    s.close()
    if idle_bytes > 0:
        fail(f"wideboi emitted {idle_bytes} bytes over 0.5s while completely idle")


# A synchronized update with nothing in it but the cursor-visibility
# wrapper Flush puts around every write. present() draws a frame and its
# cursor move inside one bracket, so a bracket this empty is a present
# with nothing to present -- what the old dirtyFrames follow-up tick
# wrote after every change (#77). A real frame cannot produce it: with
# the cursor shown, copyToHostScreen's own show precedes the bracket.
EMPTY_SYNC_UPDATE = b"\x1b[?2026h\x1b[?25h\x1b[?25l\x1b[?2026l"


def case_no_empty_frames(fail):
    s = Session()
    s.command("echo busy-frames")
    n = s.output().count(EMPTY_SYNC_UPDATE)
    if n:
        fail(f"{n} empty synchronized updates written -- a frame was presented with nothing changed")
    s.close()


CASES = [
    ("launch shows two panes and a cursor", case_launch_shows_two_panes),
    ("idle emits no bytes", case_idle_emits_no_bytes),
    ("no empty frames", case_no_empty_frames),
    ("typing reaches the focused pane", case_typing_reaches_the_focused_pane),
    ("shifted keys reach the pane", case_shifted_keys_reach_the_pane),
    ("focus switch moves the cursor", case_focus_switch_moves_the_cursor),
    ("click focuses the pane under the pointer", case_click_focuses_pane),
    ("drag copies over OSC 52", case_drag_copies_over_osc52),
    ("pane OSC 52 passes through", case_pane_osc52_passes_through),
    ("--disable-clipboard blocks pane OSC 52", case_disable_clipboard_blocks_pane_osc52),
    ("click reaches a mouse-tracking child", case_click_reaches_mouse_tracking_child),
    ("new column opens pane", case_new_column_opens_pane),
    ("cycle width adjusts column", case_cycle_width),
    ("grow and shrink width", case_grow_and_shrink_width),
    ("prefix routes verbs", case_prefix_routes_verbs),
    ("control mode is visible and escapable", case_control_mode_is_visible_and_escapable),
    ("ctrl repeat moves two columns", case_ctrl_repeat_moves_two_columns),
    ("move column reorders", case_move_column_reorders),
    ("digit and last-pane jumps", case_digit_and_last_pane_jumps),
    ("doubled prefix reaches the pane", case_doubled_prefix_reaches_the_pane),
    ("reclaimed control keys pass through", case_reclaimed_control_keys_pass_through),
    ("custom prefix from env", case_custom_prefix_from_env),
    ("config file and key remapping", case_config_file_and_key_remapping),
    ("config key list alias moves focus", case_config_key_list_alias_moves_focus),
    ("osc133 status drives smart jump", case_osc133_status_drives_smart_jump),
    ("status dashboard opens and navigates", case_status_dashboard_opens_and_navigates),
    ("card layout toggles", case_card_layout_toggles),
    ("scroll mode marks off-screen panes", case_scroll_mode_marks_off_screen_panes),
    ("quit restores the terminal and reaps", case_quit_restores_and_reaps),
    ("exit from control mode restores cursor", case_exit_from_control_mode_restores_cursor),
    ("status line names the prefix", case_status_line_names_the_prefix),
    ("control mode names every entry at 80 columns", case_control_mode_names_every_entry_at_80_columns),
    ("ctrl repeats control mode", case_ctrl_repeats_control_mode),
    ("unmodified verb exits control mode", case_unmodified_verb_exits_control_mode),
    ("unknown key exits control mode", case_unknown_key_exits_control_mode),
    ("help overlay opens and any key dismisses", case_help_overlay_opens_and_any_key_dismisses),
    ("search history and restore", case_search_history_and_restore),
    ("help overlay works after a focus switch", case_help_overlay_works_after_a_focus_switch),
    ("shell control keys pass through", case_shell_control_keys_pass_through),
    ("host resize resizes panes", case_host_resize_resizes_panes),
    ("partly clipped pane keeps full width", case_partly_clipped_pane_keeps_full_width),
    ("command prompt and palette", case_command_prompt_and_palette),
    ("palette detach", case_palette_detach),
]


# Every pid this run spawned, so the stray check can be about what we
# started rather than about whatever else is on the machine. A global
# "is any wideboi running" check false-positives on a stray from an
# earlier run, another terminal, or a developer poking at the binary
# -- and a check that cries wolf gets ignored, which is worse than not
# having one.
SPAWNED: list[int] = []


def strays() -> list[tuple[int, str]]:
    """Processes this run started that are still alive.

    Session.close SIGKILLs wideboi rather than letting it tear itself
    down, which is what makes the suite fast -- and the whole risk of
    that trade is leaking processes instead of time. Nothing noticed
    before, because every case that cared used quit_and_reap.
    """
    live = {pid: cmd for pid, _, cmd in ps_rows()}
    return [(pid, live[pid]) for pid in SPAWNED if pid in live]


def run_case(item) -> tuple[str, list]:
    """Runs one case and collects its problems. Never raises: a crashed
    case is a failed case, and under a thread pool an escaping exception
    would be reported against whichever future happened to surface it.
    """
    name, fn = item
    problems = []
    try:
        fn(problems.append)
    except Exception as exc:
        problems.append(f"raised {exc!r}")
    return name, problems


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--only", help="substring filter on case names")
    # Threads, not processes: cases block on pty reads, which release
    # the GIL. Each case owns its own pty, pid, Drainer and socket (see
    # RUNTIME_DIR), so two cases cannot reach each other. Measured 42.9s -> 13.2s at 8.
    #
    # The default is a ceiling rather than a target: 8 buys only 1.4s
    # over 4, and CI's smaller runners self-limit through cpu_count.
    ap.add_argument("--jobs", type=int, default=min(8, os.cpu_count() or 1),
                    help="cases to run concurrently (default: min(8, cpu count); 1 runs serially)")
    args = ap.parse_args()

    selected = [(n, f) for n, f in CASES if not args.only or args.only in n]

    if args.jobs > 1:
        with ThreadPoolExecutor(max_workers=args.jobs) as ex:
            results = list(ex.map(run_case, selected))
    else:
        results = [run_case(item) for item in selected]

    # Reported in declaration order, not completion order, so the
    # transcript is diffable between runs and between --jobs values.
    failures = []
    for name, problems in results:
        if problems:
            failures.append((name, problems))
            print(f"FAIL  {name}")
            for p in problems:
                print(f"        {p}")
        else:
            print(f"OK    {name}")

    case_failures = len(failures)

    # Still after every case, and still counting only what this run
    # spawned.
    left = strays()
    if left:
        print("FAIL  no stray processes after the suite")
        for pid, cmd in left:
            print(f"        still running: {pid} {cmd}")
        failures.append(("no stray processes after the suite", left))

    # Counted against what actually ran, and against case failures
    # only -- the stray guard is not a case. The old form was
    # len(CASES) - len(failures), which misreported under --only and
    # double-counted a stray failure against the pass total.
    print(f"\n{len(selected) - case_failures} passed, {len(failures)} failed")
    return 1 if failures else 0


if __name__ == "__main__":
    run_main(main)
