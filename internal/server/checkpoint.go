package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/lmorchard/wideboi/internal/layout"
)

// A session checkpoint is the layout half of a session written where it
// survives the machine: columns, widths, pane titles, and each pane's
// working directory. Processes and their terminals are not in it. A
// reboot is the case it exists for, so the pwdx of a running shell is
// the most durable thing it can carry.
//
// It is deliberately not the upgrade snapshot: that one is gzipped into
// a temp file, carries file descriptors, and lives for the exec. A
// checkpoint is plain JSON under the state directory and is meant to be
// read by a human when something is wrong with it.

// CheckpointVersion is the schema version of a session checkpoint. A
// file from another version is ignored rather than guessed at: a wrong
// guess resurrects a session with the wrong layout, which is worse than
// not resurrecting it.
const CheckpointVersion = 1

// checkpointInterval is the debounce between layout changes and the
// write that records them. Panes resize on every terminal resize
// event, and a state file rewritten per keystroke is noise on disk.
const checkpointInterval = 2 * time.Second

// Checkpoint is one session's saved layout.
type Checkpoint struct {
	Version     int                `json:"version"`
	Session     string             `json:"session"`
	Shell       string             `json:"shell,omitempty"`
	Cwd         string             `json:"cwd,omitempty"`
	Cols        int                `json:"cols"`
	Rows        int                `json:"rows"`
	NextPaneID  int                `json:"next_pane_id"`
	IsCards     bool               `json:"is_cards"`
	FocusPaneID int                `json:"focus_pane_id"`
	LastFocusID int                `json:"last_focus_pane_id"`
	Columns     []CheckpointColumn `json:"columns"`
	Panes       []CheckpointPane   `json:"panes"`
}

// CheckpointColumn is one column's saved geometry. It mirrors
// layout.Column with field names a person can read in the file: this is
// the one wideboi state file meant to be inspected by hand.
type CheckpointColumn struct {
	PaneID    int  `json:"pane_id"`
	Width     int  `json:"width"`
	Height    int  `json:"height"`
	Pinned    bool `json:"pinned,omitempty"`
	Collapsed bool `json:"collapsed,omitempty"`
}

// CheckpointPane is one pane's saved identity. A pane is relaunched as
// a fresh shell in Cwd; nothing about its process is saved.
type CheckpointPane struct {
	ID        int    `json:"id"`
	Dashboard bool   `json:"dashboard,omitempty"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	Title     string `json:"title,omitempty"`
	Keep      bool   `json:"keep,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
}

// Validate reports whether cp is safe to restore. An invalid file is
// ignored and said so; restoring half a layout is worse than starting a
// new session.
func (cp Checkpoint) Validate() error {
	switch {
	case cp.Version != CheckpointVersion:
		return fmt.Errorf("checkpoint version %d, want %d", cp.Version, CheckpointVersion)
	case cp.Session == "":
		return errors.New("checkpoint has no session name")
	case cp.Cols < 0 || cp.Rows < 0:
		return fmt.Errorf("checkpoint geometry %dx%d", cp.Cols, cp.Rows)
	case len(cp.Panes) == 0:
		return errors.New("checkpoint has no panes")
	}
	seen := make(map[int]bool, len(cp.Panes))
	for _, p := range cp.Panes {
		if p.ID <= 0 {
			return fmt.Errorf("checkpoint pane id %d", p.ID)
		}
		if seen[p.ID] {
			return fmt.Errorf("checkpoint pane %d appears twice", p.ID)
		}
		seen[p.ID] = true
	}
	for _, col := range cp.Columns {
		if !seen[col.PaneID] {
			return fmt.Errorf("checkpoint column %d has no pane", col.PaneID)
		}
	}
	return nil
}

// ReadCheckpoint reads the checkpoint at path. A missing file is not an
// error: it is the ordinary "nothing to resurrect" case.
func ReadCheckpoint(path string) (Checkpoint, bool, error) {
	var cp Checkpoint
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cp, false, nil
	}
	if err != nil {
		return cp, false, err
	}
	if err := json.Unmarshal(data, &cp); err != nil {
		return cp, false, fmt.Errorf("parsing checkpoint %s: %w", path, err)
	}
	return cp, true, nil
}

// WriteCheckpoint writes cp to path atomically: a checkpoint half
// written when the machine dies is the one case the file must survive.
func WriteCheckpoint(path string, cp Checkpoint) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating checkpoint directory: %w", err)
	}
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding checkpoint: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".checkpoint-*")
	if err != nil {
		return fmt.Errorf("creating checkpoint file: %w", err)
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return fmt.Errorf("writing checkpoint: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("closing checkpoint: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("installing checkpoint: %w", err)
	}
	return nil
}

// SetCheckpointPath makes the server keep a checkpoint of its own layout
// at path. Empty disables checkpointing, which is what an unnamed
// session gets: nothing could find its file again.
func (s *Server) SetCheckpointPath(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checkpointPath = path
}

// checkpointLocked is the current layout as a Checkpoint. Callers hold
// s.mu.
func (s *Server) checkpointLocked() Checkpoint {
	cp := Checkpoint{
		Version:     CheckpointVersion,
		Session:     s.session,
		Shell:       s.shell,
		Cwd:         s.cwd,
		Cols:        s.cols,
		Rows:        s.rows,
		NextPaneID:  s.nextPaneID,
		FocusPaneID: s.strip.FocusedPaneID(),
		LastFocusID: s.strip.LastFocusPaneID(),
	}
	_, cp.IsCards = s.strip.Strategy().(layout.CardStrategy)
	for _, col := range s.strip.Columns() {
		cp.Columns = append(cp.Columns, CheckpointColumn{
			PaneID:    col.PaneID,
			Width:     col.Width,
			Height:    col.Height,
			Pinned:    col.Pinned,
			Collapsed: col.Collapsed,
		})
	}

	ids := make([]int, 0, len(s.panes))
	for id := range s.panes {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		p := s.panes[id]
		pp := CheckpointPane{
			ID:        id,
			Dashboard: p.isDashboard,
			Rows:      max(s.rows-2, 20),
			Keep:      p.keep,
		}
		if !p.isDashboard {
			pp.Cwd = p.CWD()
			if pp.Cwd == "" {
				pp.Cwd = p.SpawnDir()
			}
		}
		if width, ok := s.strip.ColumnWidth(id); ok {
			pp.Cols = width
		}
		if title, ok := p.CustomTitle(); ok {
			pp.Title = title
		}
		cp.Panes = append(cp.Panes, pp)
	}
	return cp
}

// saveCheckpointIfChanged writes the layout to the checkpoint file when
// it differs from the last write. Run calls it on a ticker: comparing
// whole checkpoints debounces every layout mutation at once, instead of
// threading a save through each of the handlers that can change one.
func (s *Server) saveCheckpointIfChanged() {
	s.mu.Lock()
	path := s.checkpointPath
	cp := s.checkpointLocked()
	s.mu.Unlock()
	if path == "" {
		return
	}
	data, err := json.Marshal(cp)
	if err != nil {
		slog.Warn("cannot encode session checkpoint", "err", err)
		return
	}
	if string(data) == s.lastCheckpoint {
		return
	}
	// Teardown empties the pane map before the session ends. A
	// checkpoint of nothing is not a layout to come back to, and
	// writing it would throw away the last one that was.
	if err := cp.Validate(); err != nil {
		return
	}
	if err := WriteCheckpoint(path, cp); err != nil {
		slog.Warn("cannot write session checkpoint", "path", path, "err", err)
		return
	}
	s.lastCheckpoint = string(data)
}

// RestoreCheckpoint rebuilds the layout saved in cp as fresh shells in
// their recorded directories. It is phase one of resurrection: columns,
// widths, titles, working directories. Processes, scrollback, and
// scroll offsets are deliberately not restored.
func RestoreCheckpoint(s *Server, cp Checkpoint) error {
	if err := cp.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stoppingLocked() {
		return errors.New("server is shutting down")
	}
	// Geometry first: panes spawn at the recorded width and the strip
	// clamps against s.cols.
	// A session nobody has attached to has no viewport yet; its panes
	// spawn at the default width and the first attach sizes them.
	if cp.Cols > 0 {
		s.cols = cp.Cols
	}
	if cp.Rows > 0 {
		s.rows = cp.Rows
	}
	if cp.Shell != "" {
		s.shell = cp.Shell
	}
	if cp.Cwd != "" {
		s.cwd = cp.Cwd
	}
	s.nextPaneID = 0
	if cp.IsCards {
		s.strip.SetStrategy(layout.CardStrategy{})
	}

	for _, pp := range cp.Panes {
		var p *Pane
		var err error
		if pp.Dashboard {
			p, err = s.spawnDashboardPaneWithWidthLocked(pp.Cols, 0)
		} else {
			p, err = s.spawnPaneWithSpecLocked(StartupPane{
				Dir:   pp.Cwd,
				Width: pp.Cols,
				Keep:  pp.Keep,
			}, 0)
		}
		if err != nil {
			return fmt.Errorf("restoring pane %d: %w", pp.ID, err)
		}
		if pp.Title != "" {
			p.SetCustomTitle(pp.Title)
		}
	}

	for _, col := range cp.Columns {
		s.strip.SetColumnWidth(col.PaneID, col.Width)
		if col.Pinned {
			s.strip.PinColumn(col.PaneID)
		}
		if col.Collapsed {
			s.strip.CollapseColumn(col.PaneID)
		}
	}
	if cp.LastFocusID != 0 && cp.LastFocusID != cp.FocusPaneID {
		s.strip.FocusPaneID(cp.LastFocusID)
	}
	if cp.FocusPaneID != 0 {
		s.strip.FocusPaneID(cp.FocusPaneID)
	}
	// Nothing left to launch: the layout exists, so handleAttachLocked's
	// "no panes yet, spawn the startup set" path must not run.
	s.startupLaunched = true
	if cp.NextPaneID > s.nextPaneID {
		s.nextPaneID = cp.NextPaneID
	}
	s.resizePanesLocked()
	return nil
}
