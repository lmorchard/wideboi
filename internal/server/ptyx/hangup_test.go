package ptyx_test

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/server/ptyx"
)

// The flipped test: teardown is the hangup, and a job that opted out
// of it survives by design. If this fails, something is reaping
// again -- read docs/LESSONS.md's Teardown section before "fixing" it.
func TestHangupLeavesANohupJobRunning(t *testing.T) {
	dir := t.TempDir()
	p, err := ptyx.Spawn([]string{"/bin/sh"}, 40, 10, dir)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	tag := fmt.Sprintf("wideboi-nohup-%d", time.Now().UnixNano())
	plantNohupJob(t, dir, tag)
	cmd := fmt.Sprintf("nohup ./%s >/dev/null 2>&1 &\n", tag)
	if _, err := io.WriteString(p.Master, cmd); err != nil {
		t.Fatalf("write to pty: %v", err)
	}
	if !waitForProcess(t, tag, true, 5*time.Second) {
		code, reaped := p.ExitCode()
		desc, _ := p.ExitDescription()
		t.Fatalf("nohup'd job never started (shell reaped=%v code=%d desc=%q)", reaped, code, desc)
	}
	t.Cleanup(func() { _ = exec.Command("pkill", "-f", tag).Run() })

	p.Hangup(2 * time.Second)

	select {
	case <-p.Done():
	default:
		t.Error("the shell outlived its terminal's hangup")
	}
	if !processExists(tag) {
		t.Fatal("a nohup'd job did not survive the hangup -- something is reaping again")
	}
}

func TestHangupEndsAnInteractiveShell(t *testing.T) {
	p, err := ptyx.Spawn([]string{"/bin/sh"}, 40, 10, t.TempDir())
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p.Hangup(2 * time.Second)
	select {
	case <-p.Done():
	default:
		t.Fatal("an interactive shell outlived its terminal's hangup")
	}
}

func TestHangupIsIdempotent(t *testing.T) {
	p, err := ptyx.Spawn([]string{"/bin/sh"}, 40, 10, t.TempDir())
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	p.Hangup(testGrace)
	start := time.Now()
	p.Hangup(2 * time.Second)
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("second Hangup took %v; want an immediate return", d)
	}
}

// plantNohupJob writes a tagged shell script into the pane's cwd. The
// script loops on sleep so its own command line keeps the tag visible
// to ps, and nohup's ignored SIGHUP is inherited across both execs.
//
// A tagged symlink to sleep is the obvious spelling and used to work
// locally, but GitHub Actions Linux runners route coreutils through an
// applet shim: /usr/bin/sleep is a symlink to the multiplexer, and
// executing it under another name fails closed with "Requested utility
// does not match executable name" before the job starts (#410). A
// script has no applet to mismatch.
func plantNohupJob(t *testing.T, dir, tag string) {
	t.Helper()
	script := "#!/bin/sh\nwhile :; do sleep 1; done\n"
	if err := os.WriteFile(dir+"/"+tag, []byte(script), 0o755); err != nil {
		t.Fatalf("write nohup job: %v", err)
	}
}

// waitForProcess polls the real process table until a process matching
// tag is present (want=true) or absent (want=false).
func waitForProcess(t *testing.T, tag string, want bool, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if processExists(tag) == want {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func processExists(tag string) bool {
	out, err := exec.Command("ps", "-axo", "command").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, tag) && !strings.Contains(line, "ps -axo") {
			return true
		}
	}
	return false
}
