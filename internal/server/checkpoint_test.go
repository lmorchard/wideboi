package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lmorchard/wideboi/internal/layout"
)

// newCheckpointTestServer is a server with room for panes and no
// geometry surprises: 120x40, the size an ordinary terminal gives.
func newCheckpointTestServer(t *testing.T) *Server {
	t.Helper()
	s := NewServer(nil, "/bin/sh", t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	s.SetSession("work", "")
	s.mu.Lock()
	s.cols, s.rows = 120, 40
	s.mu.Unlock()
	return s
}

func spawnTestPane(t *testing.T, s *Server) *Pane {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.spawnPaneLocked(0)
	if err != nil {
		t.Fatalf("spawn pane: %v", err)
	}
	return p
}

// TestCheckpointCapturesLayout is the save half: columns, widths,
// titles and the focused pane come out of a live server.
func TestCheckpointCapturesLayout(t *testing.T) {
	s := newCheckpointTestServer(t)
	first := spawnTestPane(t, s)
	second := spawnTestPane(t, s)

	s.mu.Lock()
	s.strip.SetColumnWidth(first.ID(), 55)
	s.strip.SetColumnWidth(second.ID(), 33)
	second.SetCustomTitle("editor")
	s.strip.FocusPaneID(second.ID())
	cp := s.checkpointLocked()
	s.mu.Unlock()

	if cp.Version != CheckpointVersion {
		t.Fatalf("version = %d, want %d", cp.Version, CheckpointVersion)
	}
	if len(cp.Panes) != 2 {
		t.Fatalf("panes = %d, want 2", len(cp.Panes))
	}
	widths := map[int]int{}
	titles := map[int]string{}
	for _, p := range cp.Panes {
		widths[p.ID] = p.Cols
		titles[p.ID] = p.Title
	}
	if widths[first.ID()] != 55 || widths[second.ID()] != 33 {
		t.Fatalf("widths = %v, want %d:55 %d:33", widths, first.ID(), second.ID())
	}
	if titles[second.ID()] != "editor" {
		t.Fatalf("titles = %v, want pane %d called editor", titles, second.ID())
	}
	if cp.FocusPaneID != second.ID() {
		t.Fatalf("focus = %d, want %d", cp.FocusPaneID, second.ID())
	}
	if err := cp.Validate(); err != nil {
		t.Fatalf("a captured checkpoint must validate: %v", err)
	}
}

// TestCheckpointFileRoundTrips is the file half: what is written can be
// read back, and a missing file is not an error.
func TestCheckpointFileRoundTrips(t *testing.T) {
	s := newCheckpointTestServer(t)
	pane := spawnTestPane(t, s)
	s.mu.Lock()
	s.strip.SetColumnWidth(pane.ID(), 44)
	cp := s.checkpointLocked()
	s.mu.Unlock()
	cp.Session = "work"

	path := filepath.Join(t.TempDir(), "sessions", "work.json")
	if err := WriteCheckpoint(path, cp); err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}
	got, found, err := ReadCheckpoint(path)
	if err != nil || !found {
		t.Fatalf("read checkpoint: found=%v err=%v", found, err)
	}
	if got.Session != "work" || len(got.Panes) != 1 || got.Panes[0].Cols != 44 {
		t.Fatalf("round trip lost state: %+v", got)
	}

	// The temporary file must not be left beside the checkpoint.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("read checkpoint dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("checkpoint dir has %d entries, want only the checkpoint", len(entries))
	}

	if _, found, err := ReadCheckpoint(filepath.Join(t.TempDir(), "absent.json")); err != nil || found {
		t.Fatalf("missing checkpoint: found=%v err=%v, want false, nil", found, err)
	}
}

// TestCheckpointValidateRefusesBadFiles keeps a resurrection from
// building half a layout out of a damaged file.
func TestCheckpointValidateRefusesBadFiles(t *testing.T) {
	good := Checkpoint{
		Version: CheckpointVersion,
		Session: "work",
		Cols:    80,
		Rows:    24,
		Panes:   []CheckpointPane{{ID: 1, Cols: 80, Rows: 22}},
		Columns: []CheckpointColumn{{PaneID: 1, Width: 80, Height: 22}},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("baseline must validate: %v", err)
	}
	cases := map[string]func(*Checkpoint){
		"wrong version":  func(cp *Checkpoint) { cp.Version = CheckpointVersion + 1 },
		"no session":     func(cp *Checkpoint) { cp.Session = "" },
		"no panes":       func(cp *Checkpoint) { cp.Panes = nil },
		"zero pane id":   func(cp *Checkpoint) { cp.Panes[0].ID = 0 },
		"duplicate pane": func(cp *Checkpoint) { cp.Panes = append(cp.Panes, cp.Panes[0]) },
		"orphan column":  func(cp *Checkpoint) { cp.Columns[0].PaneID = 9 },
	}
	for name, mutate := range cases {
		cp := good
		cp.Panes = append([]CheckpointPane(nil), good.Panes...)
		cp.Columns = append([]CheckpointColumn(nil), good.Columns...)
		mutate(&cp)
		if err := cp.Validate(); err == nil {
			t.Fatalf("%s: Validate() = nil, want an error", name)
		}
	}
}

// TestRestoreCheckpointRebuildsLayout is the load half: a fresh server
// takes the saved layout as its own and does not fall back to the
// startup set on the first attach.
func TestRestoreCheckpointRebuildsLayout(t *testing.T) {
	cwdA, cwdB := t.TempDir(), t.TempDir()
	cp := Checkpoint{
		Version:     CheckpointVersion,
		Session:     "work",
		Shell:       "/bin/sh",
		Cols:        120,
		Rows:        40,
		NextPaneID:  2,
		IsCards:     true,
		FocusPaneID: 2,
		Columns: []CheckpointColumn{
			{PaneID: 1, Width: 70, Height: 38},
			{PaneID: 2, Width: 50, Height: 38},
		},
		Panes: []CheckpointPane{
			{ID: 1, Cols: 70, Rows: 38, Cwd: cwdA},
			{ID: 2, Cols: 50, Rows: 38, Cwd: cwdB, Title: "editor"},
		},
	}

	s := NewServer(nil, "/bin/sh", t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	if err := RestoreCheckpoint(s, cp); err != nil {
		t.Fatalf("restore: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.panes) != 2 {
		t.Fatalf("panes = %d, want 2", len(s.panes))
	}
	if _, ok := s.strip.Strategy().(layout.CardStrategy); !ok {
		t.Fatal("cards mode was not restored")
	}
	if got, _ := s.strip.ColumnWidth(1); got != 70 {
		t.Fatalf("pane 1 width = %d, want 70", got)
	}
	if got, _ := s.strip.ColumnWidth(2); got != 50 {
		t.Fatalf("pane 2 width = %d, want 50", got)
	}
	if title, ok := s.panes[2].CustomTitle(); !ok || title != "editor" {
		t.Fatalf("pane 2 title = %q ok=%v, want editor", title, ok)
	}
	if got := s.strip.FocusedPaneID(); got != 2 {
		t.Fatalf("focus = %d, want 2", got)
	}
	if !s.startupLaunched {
		t.Fatal("a restored layout must not launch the startup panes on attach")
	}
	if s.nextPaneID < 2 {
		t.Fatalf("nextPaneID = %d, want at least 2 so a new pane does not reuse an id", s.nextPaneID)
	}
}

// TestSaveCheckpointKeepsTheLastGoodFile: teardown empties the pane
// map, and a checkpoint written then would be a file nothing can
// restore. The last layout that existed stays.
func TestSaveCheckpointKeepsTheLastGoodFile(t *testing.T) {
	s := newCheckpointTestServer(t)
	pane := spawnTestPane(t, s)
	path := filepath.Join(t.TempDir(), "sessions", "work.json")
	s.SetCheckpointPath(path)

	s.saveCheckpointIfChanged()
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("first save wrote nothing: %v", err)
	}

	// The pane exits; the next tick has no layout to record.
	s.mu.Lock()
	s.strip.KillPane(pane.ID())
	delete(s.panes, pane.ID())
	s.mu.Unlock()
	s.saveCheckpointIfChanged()

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("checkpoint vanished after the panes did: %v", err)
	}
	if string(after) != string(good) {
		t.Fatalf("checkpoint overwritten with an unrestorable layout:\n%s", after)
	}
}

// TestRestoreCheckpointRefusesInvalid keeps a bad file from becoming a
// broken session.
func TestRestoreCheckpointRefusesInvalid(t *testing.T) {
	s := NewServer(nil, "/bin/sh", t.TempDir())
	t.Cleanup(func() { _ = s.Close() })
	err := RestoreCheckpoint(s, Checkpoint{Version: CheckpointVersion + 1})
	if err == nil {
		t.Fatal("RestoreCheckpoint accepted an invalid checkpoint")
	}
	s.mu.Lock()
	n := len(s.panes)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("panes = %d after a refused restore, want 0", n)
	}
}
