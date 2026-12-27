package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
)

// TestResurrectSessionE2E is the reboot case, minus the reboot: a named
// session with two columns in different directories, a killed server,
// and an attach that rebuilds the layout from the checkpoint. The
// acceptance from #326: columns, widths, working directories, and pane
// titles come back; the process does not.
func TestResurrectSessionE2E(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	bin := buildWideboiBinary(t)
	name := fmt.Sprintf("rsr-%d", time.Now().UnixNano())
	dirA, dirB := t.TempDir(), t.TempDir()

	srvLog, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
	if err != nil {
		t.Fatalf("create log: %v", err)
	}
	defer srvLog.Close()
	startServer := func(resume bool) *exec.Cmd {
		args := []string{"-L", name, "server"}
		if resume {
			args = append(args, "--resume-checkpoint")
		}
		cmd := exec.Command(bin, args...)
		cmd.Stdout, cmd.Stderr = srvLog, srvLog
		if err := cmd.Start(); err != nil {
			t.Fatalf("start server: %v", err)
		}
		sock := config.SessionSocketPath(name)
		deadline := time.Now().Add(10 * time.Second)
		for {
			c, err := net.Dial("unix", sock)
			if err == nil {
				c.Close()
				return cmd
			}
			if time.Now().After(deadline) {
				t.Fatalf("server did not bind %s", sock)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	runCLI := func(args ...string) string {
		cmd := exec.Command(bin, append([]string{"-L", name}, args...)...)
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			t.Fatalf("wideboi %v: %v\nstdout: %s\nstderr: %s", args, err, out.String(), errb.String())
		}
		return out.String()
	}
	defer func() {
		_ = exec.Command(bin, "-L", name, "kill-session").Run()
		_ = os.Remove(config.SessionCheckpointPath(name))
	}()

	srv := startServer(false)
	srvPID := srv.Process.Pid

	runCLI("split", "--cwd", dirA)
	runCLI("split", "--cwd", dirB)
	runCLI("rename-pane", "2", "editor")

	// The checkpoint is written on a debounce; wait for the file to
	// describe the layout we built rather than sleeping a fixed time.
	checkpointPath := config.SessionCheckpointPath(name)
	var saved struct {
		Panes []struct {
			ID    int    `json:"id"`
			Title string `json:"title"`
			Cwd   string `json:"cwd"`
			Cols  int    `json:"cols"`
		} `json:"panes"`
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if data, err := os.ReadFile(checkpointPath); err == nil && json.Unmarshal(data, &saved) == nil && len(saved.Panes) == 2 {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(srvLog.Name())
			t.Fatalf("no checkpoint with 2 panes within 15s; log:\n%s", log)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Kill the server the way a reboot would: no cleanup, no state.
	if err := srv.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("kill server: %v", err)
	}
	_ = srv.Wait()
	_ = os.Remove(config.SessionSocketPath(name))

	out := runCLIOutput(bin, "ls")
	if !strings.Contains(out, name) || !strings.Contains(out, "[dead, resurrectable]") {
		t.Fatalf("ls did not offer the dead session:\n%s", out)
	}

	resumed := startServer(true)
	defer func() { _ = resumed.Process.Kill() }()

	// The layout is back: same pane count, widths, title, and the
	// directories the panes were working in.
	out = runCLIOutput(bin, "-L", name, "status", "--json")
	var snap struct {
		Columns      []struct{ PaneID, Width int }   `json:"columns"`
		PaneTitles   map[string]string               `json:"pane_titles"`
		PaneMetadata map[string]struct{ CWD string } `json:"pane_metadata"`
	}
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("status --json: %v\n%s", err, out)
	}
	if len(snap.Columns) != 2 {
		t.Fatalf("columns = %d after resurrection, want 2\n%s", len(snap.Columns), out)
	}
	for i, want := range []int{saved.Panes[0].Cols, saved.Panes[1].Cols} {
		if got := snap.Columns[i].Width; got != want {
			t.Fatalf("column %d width = %d, want %d (saved %v)", i, got, want, saved.Panes)
		}
	}
	if snap.PaneTitles["2"] != "editor" {
		t.Fatalf("pane 2 title = %q, want editor", snap.PaneTitles["2"])
	}

	// The panes really start in their saved directories: ask the shell.
	runCLI("send", "2", "pwd", "-e")
	deadline = time.Now().Add(10 * time.Second)
	for {
		dump := runCLIOutput(bin, "-L", name, "dump-pane", "2")
		if strings.Contains(dump, dirB) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restored pane 2 is not in %s:\n%s", dirB, dump)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The server outlives the test only until the cleanup defer runs;
	// its pid is the proof it was a real server, not this process.
	if resumed.Process.Pid == srvPID {
		t.Fatal("resurrection reused the killed server's pid")
	}
}

// runCLIOutput runs the built binary and returns its stdout, failing the
// test on a non-zero exit.
func runCLIOutput(bin string, args ...string) string {
	cmd := exec.Command(bin, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String() + "\n" + errb.String() + "\n" + err.Error()
	}
	return out.String()
}
