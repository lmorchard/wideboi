package ptyx_test

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/server/ptyx"
)

// The flipped test: teardown is the hangup, and a job that opted out
// of it survives by design. If this fails, something is reaping
// again -- read docs/LESSONS.md's Teardown section before "fixing" it.
func TestHangupLeavesANohupJobRunning(t *testing.T) {
	if runtime.GOOS == "linux" && os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Skip("planted nohup job dies instantly on GitHub Actions Linux runners; see #410")
	}
	p, err := ptyx.Spawn([]string{"/bin/sh"}, 40, 10, t.TempDir())
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	tag := fmt.Sprintf("wideboi-nohup-%d", time.Now().UnixNano())
	cmd := fmt.Sprintf("%s && nohup ./%s 300 >/dev/null 2>&1 &\n", linkSleepAs(tag), tag)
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

// TestGitHubActionsHangupDiagnostic is temporary instrumentation for #410.
// It runs only on the hosted Linux runner and fails with the job's own log so
// the CI output shows whether the planted process started, exited, or was
// signalled.
func TestGitHubActionsHangupDiagnostic(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("hosted-runner diagnostic; see #410")
	}
	dir := t.TempDir()
	p, err := ptyx.Spawn([]string{"/bin/sh"}, 40, 10, dir)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	tag := fmt.Sprintf("wideboi-nohup-%d", time.Now().UnixNano())
	link := linkSleepAs(tag)
	cmd := fmt.Sprintf(`{ pwd; command -v nohup; ls -l "$(command -v nohup)"; command -v sleep; %s; echo ln=$?; readlink ./%s; ls -l ./%s; ./%s 1; echo fg=$?; } > diag.setup 2>&1
nohup ./%s 300 > diag.out 2> diag.err &
pid=$!
echo pid=$pid > diag.run
sleep 0.2
if kill -0 $pid 2>/dev/null; then echo alive > diag.alive; kill -TERM $pid; else echo dead > diag.alive; fi
cat /proc/$pid/status > diag.status 2>&1
ps -o pid,ppid,stat,comm,args -p $pid > diag.ps 2>&1
wait $pid
echo wait=$? > diag.wait
`, link, tag, tag, tag, tag)
	if _, err := io.WriteString(p.Master, cmd); err != nil {
		t.Fatalf("write to pty: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return string(b)
	}
	t.Fatalf("#410 direct diagnostic\n--- setup ---\n%s\n--- run ---\n%s\n--- alive ---\n%s\n--- status ---\n%s\n--- ps ---\n%s\n--- wait ---\n%s\n--- err ---\n%s",
		read("diag.setup"), read("diag.run"), read("diag.alive"), read("diag.status"), read("diag.ps"), read("diag.wait"), read("diag.err"))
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

// linkSleepAs returns a shell command that symlinks sleep into the
// pane's cwd under a unique name, so the planted job is findable in ps
// by that name.
//
// The obvious spelling is `exec -a TAG sleep 300`. `exec -a` is a bash
// builtin, not POSIX: on Ubuntu /bin/sh is dash, which answers
// `exec: -a: not found`. macOS /bin/sh is bash, which is why that
// survived until CI ran on Linux.
//
// A symlink rather than a copy: copying a system binary on macOS
// breaks its code signature and the kernel SIGKILLs it immediately
// ("Killed: 9"). A symlink keeps the signature, works in any POSIX
// shell, and still gives ps a distinct argv[0].
func linkSleepAs(tag string) string {
	return fmt.Sprintf("ln -s \"$(command -v sleep)\" ./%s", tag)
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
