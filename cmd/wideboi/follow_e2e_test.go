package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/server/ptyx"
	"github.com/lmorchard/wideboi/internal/server/term"
)

// screenReader parses a client's PTY output into a terminal grid so a
// test can assert on what the user sees.
type screenReader struct {
	mu   sync.Mutex
	grid term.Grid
}

func watchScreen(p *ptyx.Pane, cols, rows int) *screenReader {
	sr := &screenReader{grid: term.NewVT(cols, rows)}
	// The emulator answers terminal queries (DA, DSR) by writing to the
	// stream its Read side exposes. Nobody in this harness sends keys
	// through the grid, so drain it: an unread reply blocks Write.
	go func() {
		buf := make([]byte, 1024)
		for {
			if _, err := sr.grid.Read(buf); err != nil {
				return
			}
		}
	}()
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := p.Master.Read(buf)
			if n > 0 {
				sr.mu.Lock()
				_, _ = sr.grid.Write(buf[:n])
				sr.mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	return sr
}

func (sr *screenReader) text() string {
	sr.mu.Lock()
	defer sr.mu.Unlock()
	return sr.grid.CaptureText(false, 0)
}

// waitForScreen polls a client's parsed screen until it contains needle.
func waitForScreen(t *testing.T, sr *screenReader, needle string, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	var last string
	for time.Now().Before(deadline) {
		last = sr.text()
		if strings.Contains(last, needle) {
			return last
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("client screen never showed %q within %s; screen:\n%s", needle, within, last)
	return ""
}

// waitForScreenGone polls until needle is no longer on the screen.
func waitForScreenGone(t *testing.T, sr *screenReader, needle string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	last := ""
	for time.Now().Before(deadline) {
		last = sr.text()
		if !strings.Contains(last, needle) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("client screen still showed %q after %s; screen:\n%s", needle, within, last)
}

// followEnv drops the wideboi session variables the test process may
// have inherited, so -L names the session instead of colliding with an
// ancestor's WIDEBOI_SESSION/WIDEBOI_SOCK (this suite runs inside a
// wideboi pane during development).
func followEnv() []string {
	var out []string
	for _, entry := range os.Environ() {
		switch {
		case strings.HasPrefix(entry, "WIDEBOI_SESSION="),
			strings.HasPrefix(entry, "WIDEBOI_SOCK="),
			strings.HasPrefix(entry, "WIDEBOI="):
			continue
		}
		out = append(out, entry)
	}
	return out
}

func startFollowServer(t *testing.T, bin, name string) *exec.Cmd {
	t.Helper()
	srvLog, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
	if err != nil {
		t.Fatalf("create log: %v", err)
	}
	t.Cleanup(func() { _ = srvLog.Close() })
	cmd := exec.Command(bin, "-L", name, "server")
	cmd.Env = followEnv()
	cmd.Stdout, cmd.Stderr = srvLog, srvLog
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	sock := config.SessionSocketPath(name)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return cmd
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not bind %s", sock)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestFollowModeE2E runs two real clients against one session: the
// second follows the first, the first sees a follower, and manual
// navigation on the second stops the follow and says so (#329).
func TestFollowModeE2E(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	bin := buildWideboiBinary(t)
	name := "fol-" + strings.ReplaceAll(time.Now().Format("150405.000"), ".", "")
	srv := startFollowServer(t, bin, name)
	defer func() {
		kill := exec.Command(bin, "-L", name, "kill-session")
		kill.Env = followEnv()
		_ = kill.Run()
		_ = srv.Process.Kill()
		_ = srv.Wait()
		_ = os.Remove(config.SessionCheckpointPath(name))
	}()

	runCLI := func(args ...string) string {
		cmd := exec.Command(bin, append([]string{"-L", name}, args...)...)
		cmd.Env = followEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wideboi %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	runCLI("split")

	// The leader attaches first, so it becomes client 1.
	leader, err := ptyx.Spawn([]string{bin, "-L", name, "attach"}, 110, 24, "")
	if err != nil {
		t.Fatalf("spawn leader: %v", err)
	}
	defer leader.Close()
	leaderScreen := watchScreen(leader, 110, 24)
	waitForScreen(t, leaderScreen, "for commands", 10*time.Second)

	// The leader's status bar is drawn only once it is attached, so the
	// wait above is also the proof that client 1 exists before the
	// follower names it.

	follower, err := ptyx.Spawn([]string{bin, "-L", name, "attach", "--follow=1"}, 110, 24, "")
	if err != nil {
		t.Fatalf("spawn follower: %v", err)
	}
	defer follower.Close()
	followerScreen := watchScreen(follower, 110, 24)

	waitForScreen(t, followerScreen, "follow #1", 10*time.Second)
	waitForScreen(t, leaderScreen, "1 follower", 10*time.Second)

	// The follower focuses its second column: that is navigation, so
	// the follow stops and the status bar says so.
	if _, err := follower.WriteBounded([]byte("\x02l"), time.Second); err != nil {
		t.Fatalf("send focus key: %v", err)
	}
	waitForScreen(t, followerScreen, "follow stopped", 10*time.Second)
	// Breaking the follow also releases the leader: it no longer has a
	// follower, so its status-bar count goes away.
	waitForScreenGone(t, leaderScreen, "1 follower", 10*time.Second)
}
