package server

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/movefd"
)

// newMoveServer builds a server with a real shell and a socket path in a
// temp directory, so a move's target path resolves beside it.
func moveDir(t *testing.T) string {
	t.Helper()
	// A socket path is limited to 104 bytes on macOS, and t.TempDir()
	// embeds the test name twice. The short base keeps the sibling
	// .move path inside the limit.
	dir, err := os.MkdirTemp("", "wbmv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newMoveServer(t *testing.T, dir, name string) (*Server, string) {
	t.Helper()
	socket := filepath.Join(dir, name+".sock")
	s := NewServer(nil, "/bin/sh", dir)
	s.SetSession(name, socket)
	s.SetCloseGrace(200 * time.Millisecond)
	s.SetDimensionsForTest(80, 24)
	t.Cleanup(func() { _ = s.Close() })
	return s, socket
}

// waitForText polls a pane's screen until it contains needle. A PTY
// echoes and a shell prints its prompt asynchronously, so the wait is
// for the content rather than for a fixed delay.
func waitForText(t *testing.T, s *Server, id int, needle string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(s.PaneTextForTest(id), needle) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pane %d never showed %q; screen was:\n%s", id, needle, s.PaneTextForTest(id))
}

// startPane spawns a shell pane and puts a marker on its screen, so a
// later assertion can tell a restored screen from an empty one.
func startPane(t *testing.T, s *Server, marker string) int {
	t.Helper()
	id, err := s.SpawnPane()
	if err != nil {
		t.Fatalf("spawning pane: %v", err)
	}
	if !s.SendTextForTest(id, "echo "+marker+"\n") {
		t.Fatalf("pane %d vanished before it could be written to", id)
	}
	waitForText(t, s, id, marker)
	return id
}

func TestMovePaneCarriesChildAndScreen(t *testing.T) {
	dir := moveDir(t)
	src, srcSocket := newMoveServer(t, dir, "src")
	dst, dstSocket := newMoveServer(t, dir, "dst")
	if _, err := dst.ListenMove(MoveSocketPath(dstSocket)); err != nil {
		t.Fatalf("target listener: %v", err)
	}

	id := startPane(t, src, "MOVE-MARKER")
	pid := src.PanePIDForTest(id)
	if pid == 0 {
		t.Fatal("pane has no child pid before the move")
	}

	targetID, err := src.MovePaneOut(context.Background(), id, moveSocketPathBeside(srcSocket, "dst"), 0)
	if err != nil {
		t.Fatalf("MovePaneOut: %v", err)
	}

	if src.HasPaneForTest(id) {
		t.Fatal("source still lists the moved pane")
	}
	if !dst.HasPaneForTest(targetID) {
		t.Fatalf("target does not list pane %d", targetID)
	}
	if got := dst.PanePIDForTest(targetID); got != pid {
		t.Fatalf("target pane pid = %d, want the same child %d", got, pid)
	}
	// The screen came across: the marker was printed in the source and
	// must be visible in the target without re-running anything.
	if text := dst.PaneTextForTest(targetID); !strings.Contains(text, "MOVE-MARKER") {
		t.Fatalf("restored screen lost the marker:\n%s", text)
	}

	// The child is still wired to its pty: input through the target
	// reaches it and the answer comes back.
	if !dst.SendTextForTest(targetID, "echo ACROSS-THE-MOVE\n") {
		t.Fatal("target pane rejected input")
	}
	waitForText(t, dst, targetID, "ACROSS-THE-MOVE")
}

func TestMovePaneRefusedRestoresThePane(t *testing.T) {
	dir := moveDir(t)
	src, srcSocket := newMoveServer(t, dir, "src")

	id := startPane(t, src, "STAYS-HERE")
	pid := src.PanePIDForTest(id)
	before := src.PaneTextForTest(id)

	// No listener at the target path: the offer cannot even be made.
	_, err := src.MovePaneOut(context.Background(), id, moveSocketPathBeside(srcSocket, "missing"), 0)
	if err == nil {
		t.Fatal("MovePaneOut succeeded with no target session")
	}
	if !src.HasPaneForTest(id) {
		t.Fatal("refused move dropped the pane from the source")
	}
	if got := src.PanePIDForTest(id); got != pid {
		t.Fatalf("restored pane pid = %d, want %d", got, pid)
	}
	if after := src.PaneTextForTest(id); !strings.Contains(after, "STAYS-HERE") || len(after) < len(before)-200 {
		t.Fatalf("restored screen lost its content:\n%s", after)
	}
	// The restored pane must still reach its child, which is what tells
	// a real restore from a shell that was hung up and replaced.
	if !src.SendTextForTest(id, "echo STILL-ALIVE\n") {
		t.Fatal("restored pane rejected input")
	}
	waitForText(t, src, id, "STILL-ALIVE")
}

func TestMovePaneRefusedByTargetValidation(t *testing.T) {
	dir := moveDir(t)
	src, srcSocket := newMoveServer(t, dir, "src")
	dst, dstSocket := newMoveServer(t, dir, "dst")
	if _, err := dst.ListenMove(MoveSocketPath(dstSocket)); err != nil {
		t.Fatalf("target listener: %v", err)
	}

	id := startPane(t, src, "NEEDS-A-HOME")

	// The target refuses during the offer, before the source has
	// detached: placing after a pane that does not exist there.
	_, err := src.MovePaneOut(context.Background(), id, moveSocketPathBeside(srcSocket, "dst"), 9999)
	if err == nil || !strings.Contains(err.Error(), "not found in target session") {
		t.Fatalf("err = %v, want the target's refusal", err)
	}
	if !src.HasPaneForTest(id) {
		t.Fatal("refused move dropped the pane from the source")
	}
	if text := src.PaneTextForTest(id); !strings.Contains(text, "NEEDS-A-HOME") {
		t.Fatalf("refused move lost the screen:\n%s", text)
	}
}

// TestMovePaneTargetDiesAfterAccepting covers the window the two-step
// handshake cannot close: the target said yes and then went away before
// the source learned whether the pane was adopted.
func TestMovePaneTargetDiesAfterAccepting(t *testing.T) {
	dir := moveDir(t)
	src, srcSocket := newMoveServer(t, dir, "src")

	target := filepath.Join(dir, "dst.move")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: target, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.AcceptUnix()
		if err != nil {
			return
		}
		// Read the offer and accept it, then vanish: the source is
		// about to detach with nobody to hand the pane to.
		if _, _, err := movefd.Recv(conn); err == nil {
			body, _ := json.Marshal(paneTransferReply{OK: true})
			_ = movefd.Send(conn, body, nil)
		}
		conn.Close()
		ln.Close()
	}()
	t.Cleanup(func() { ln.Close() })

	id := startPane(t, src, "ORPHAN-PREVENTED")
	pid := src.PanePIDForTest(id)

	_, err = src.MovePaneOut(context.Background(), id, moveSocketPathBeside(srcSocket, "dst"), 0)
	if err == nil {
		t.Fatal("MovePaneOut reported success with a target that vanished")
	}
	<-done

	if !src.HasPaneForTest(id) {
		t.Fatal("the pane was lost when the target died mid-transfer")
	}
	if got := src.PanePIDForTest(id); got != pid {
		t.Fatalf("restored pane pid = %d, want %d (the child must not be replaced)", got, pid)
	}
	if !src.SendTextForTest(id, "echo NOT-ORPHANED\n") {
		t.Fatal("restored pane rejected input")
	}
	waitForText(t, src, id, "NOT-ORPHANED")
}

func TestMoveSocketPath(t *testing.T) {
	got := MoveSocketPath("/tmp/wb/default.sock")
	if want := filepath.Join("/tmp/wb", "default.move"); got != want {
		t.Fatalf("MoveSocketPath = %q, want %q", got, want)
	}
	// A socket without the .sock suffix still gets a distinct sibling.
	got = MoveSocketPath("/tmp/wb/custom")
	if want := filepath.Join("/tmp/wb", "custom.move"); got != want {
		t.Fatalf("MoveSocketPath = %q, want %q", got, want)
	}
	if _, err := os.Stat(got); err == nil {
		t.Fatal("MoveSocketPath created a file")
	}
}
