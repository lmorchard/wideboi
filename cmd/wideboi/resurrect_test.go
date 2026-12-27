package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/server"
)

// writeTestCheckpoint puts a valid checkpoint for name under the test's
// isolated XDG_STATE_HOME -- testenv points that at a private directory,
// so this cannot reach a real session.
func writeTestCheckpoint(t *testing.T, name string) string {
	t.Helper()
	path := config.SessionCheckpointPath(name)
	cp := server.Checkpoint{
		Version:     server.CheckpointVersion,
		Session:     name,
		Cols:        80,
		Rows:        24,
		NextPaneID:  1,
		FocusPaneID: 1,
		Panes:       []server.CheckpointPane{{ID: 1, Cols: 80, Rows: 22}},
		Columns:     []server.CheckpointColumn{{PaneID: 1, Width: 80, Height: 22}},
	}
	if err := server.WriteCheckpoint(path, cp); err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}
	return path
}

// TestResumableCheckpointReadsOnlyUsableFiles: attaching must resurrect
// a valid file and refuse a damaged one, without guessing.
func TestResumableCheckpointReadsOnlyUsableFiles(t *testing.T) {
	if _, ok, _ := resumableCheckpoint("resume-none"); ok {
		t.Fatal("a session with no checkpoint must not be resumable")
	}

	writeTestCheckpoint(t, "resume-good")
	cp, ok, err := resumableCheckpoint("resume-good")
	if err != nil || !ok {
		t.Fatalf("valid checkpoint: ok=%v err=%v", ok, err)
	}
	if cp.Session != "resume-good" {
		t.Fatalf("session = %q", cp.Session)
	}

	path := config.SessionCheckpointPath("resume-bad")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := resumableCheckpoint("resume-bad"); ok || err == nil {
		t.Fatalf("damaged checkpoint: ok=%v err=%v, want false and an error", ok, err)
	}

	// A file that parses but names another session is not this
	// session's layout, whatever it contains.
	other := config.SessionCheckpointPath("resume-mismatch")
	cp.Session = "somebody-else"
	if err := server.WriteCheckpoint(other, cp); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := resumableCheckpoint("resume-mismatch"); ok || err == nil {
		t.Fatalf("mismatched session: ok=%v err=%v, want false and an error", ok, err)
	}
}

// TestResumeArgsPutsTheFlagFirst: the server's flag parser stops at the
// first non-flag argument, so a flag after the subcommand would be
// ignored.
func TestResumeArgsPutsTheFlagFirst(t *testing.T) {
	got := resumeArgs([]string{"-L", "work", "attach"})
	if len(got) != 4 || got[0] != "--resume-checkpoint" {
		t.Fatalf("resumeArgs = %v, want --resume-checkpoint first", got)
	}
}

// TestSessionListShowsResurrectableSessions: a session that is not
// running but can come back says so, and one that cannot does not.
func TestSessionListShowsResurrectableSessions(t *testing.T) {
	writeTestCheckpoint(t, "resume-listed")
	bad := config.SessionCheckpointPath("resume-broken")
	if err := os.MkdirAll(filepath.Dir(bad), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := writeSessionList(&buf, config.SessionDir(), filepath.Join(config.StateDir(), "sessions")); err != nil {
		t.Fatalf("writeSessionList: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "resume-listed") || !strings.Contains(out, "[dead, resurrectable]") {
		t.Fatalf("list did not mark the resurrectable session:\n%s", out)
	}
	if strings.Contains(out, "resume-broken") {
		t.Fatalf("list offered a damaged checkpoint:\n%s", out)
	}
}

// TestForgetRemovesOnlyADeadSessionsCheckpoint covers both the removal
// and the refusal: a running session's server would write the file
// straight back.
func TestForgetRemovesOnlyADeadSessionsCheckpoint(t *testing.T) {
	path := writeTestCheckpoint(t, "resume-forget")
	cfg := config.Config{Session: "resume-forget"}

	var buf bytes.Buffer
	if err := runForget(cfg, nil, &buf); err != nil {
		t.Fatalf("forget: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("checkpoint still exists after forget: %v", err)
	}
	if !strings.Contains(buf.String(), "checkpoint removed") {
		t.Fatalf("forget said nothing: %q", buf.String())
	}

	// A second forget is a no-op, not an error.
	buf.Reset()
	if err := runForget(cfg, nil, &buf); err != nil {
		t.Fatalf("second forget: %v", err)
	}
	if !strings.Contains(buf.String(), "no checkpoint to forget") {
		t.Fatalf("second forget said %q", buf.String())
	}

	// With a listener on the session socket, the checkpoint stays.
	writeTestCheckpoint(t, "resume-live")
	cfgLive := config.Config{Session: "resume-live"}
	sock := config.SessionSocketPath("resume-live")
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	if err := runForget(cfgLive, nil, &bytes.Buffer{}); err == nil {
		t.Fatal("forget agreed to remove a running session's checkpoint")
	}
	if _, err := os.Stat(config.SessionCheckpointPath("resume-live")); err != nil {
		t.Fatalf("checkpoint removed from a running session: %v", err)
	}
}
