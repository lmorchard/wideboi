package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
)

// numericArgs never need the server: they resolve to themselves.
func TestResolvePaneArgNumeric(t *testing.T) {
	cfg := config.Config{Socket: filepath.Join(t.TempDir(), "nope.sock")}
	for _, arg := range []string{"1", "42", "7"} {
		id, err := resolvePaneArg(cfg, arg)
		if err != nil {
			t.Errorf("resolvePaneArg(%q): %v", arg, err)
			continue
		}
		if id != mustAtoi(t, arg) {
			t.Errorf("resolvePaneArg(%q) = %d, want itself", arg, id)
		}
	}
}

// A label that matches nothing fails clearly without needing panes.
func TestResolvePaneArgUnknownLabelNeedsServer(t *testing.T) {
	cfg := config.Config{Socket: filepath.Join(t.TempDir(), "nope.sock")}
	_, err := resolvePaneArg(cfg, "tests")
	if err == nil {
		t.Fatal("resolvePaneArg with no server: want an error")
	}
	if !strings.Contains(err.Error(), "tests") {
		t.Errorf("error %q does not name the pane", err)
	}
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("atoi %q: %v", s, err)
	}
	return n
}

// exitCode pulls the process exit code out of an exec error, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// End-to-end: split --label, then address the pane by name for wait,
// capture, and set-pane-status -- the acceptance shape from #406.
func TestLabelAddressingEndToEnd(t *testing.T) {
	dir := t.TempDir()
	// Short and unique: Unix socket paths cap around 104 bytes on macOS,
	// and the session name becomes part of the socket path.
	session := "lbl-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	bin := builtBinary(t)

	env := append(os.Environ(),
		"WIDEBOI_SESSION="+session,
		"TMPDIR="+dir,
	)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, append([]string{"-L", session}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// split --label prints the ID but the label is the handle. This
	// pane exits on its own; --keep holds its screen for capture.
	out, err := run("split", "--label", "tests", "--keep", "echo MAGIC_SMOKE=$((20 * 2 + 2)); exit 7")
	if err != nil {
		t.Fatalf("split --label: %v\n%s", err, out)
	}
	id := strings.TrimSpace(out)
	if id == "" {
		t.Fatalf("split printed no pane ID: %q", out)
	}

	// wait by name: blocks, exits with the command's code.
	if _, err := run("wait", "tests"); err == nil {
		t.Fatal("wait tests: want exit 7 from the pane's command")
	} else if exitCode(err) != 7 {
		t.Errorf("wait tests exit = %v, want 7", err)
	}

	// capture by name: the kept pane's output is still there.
	out, err = run("dump-pane", "tests", "-S")
	if err != nil {
		t.Fatalf("dump-pane tests: %v\n%s", err, out)
	}
	if !strings.Contains(out, "MAGIC_SMOKE=42") {
		t.Errorf("dump-pane tests output missing marker: %q", out)
	}

	// A second, still-running pane: set-pane-status by name only
	// applies to live panes (an exited kept pane refuses input).
	if _, err := run("split", "--label", "worker", "sleep 30"); err != nil {
		t.Fatalf("split --label worker: %v", err)
	}
	if _, err := run("set-pane-status", "input", "worker"); err != nil {
		t.Fatalf("set-pane-status input worker: %v", err)
	}
	out, err = run("status")
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, "needs_input") {
		t.Errorf("status does not show the labeled pane as needing input:\n%s", out)
	}
	if _, err := run("close", "worker"); err != nil {
		t.Fatalf("close worker: %v", err)
	}

	// close by name; last pane ends the session.
	if _, err := run("close", "tests"); err != nil {
		t.Fatalf("close tests: %v\n%s", err, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := run("status"); err != nil {
			break // session gone
		}
		time.Sleep(100 * time.Millisecond)
	}

	// A label that names nothing fails clearly. The CLI reports through
	// fatal(), which writes to stderr and exits 1, so the message lives
	// in the combined output, not the exec error.
	out2, err := run("wait", "nosuchpane")
	if err == nil {
		t.Fatal("wait nosuchpane: want an error")
	}
	if !strings.Contains(out2, "nosuchpane") {
		t.Errorf("output %q does not name the missing pane", out2)
	}
}

func builtBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "wideboi")
	// Build the package under test from its own directory; the test
	// binary's cwd is the package dir already.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = wd
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}
