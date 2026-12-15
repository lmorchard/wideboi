package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/client"
	"github.com/lmorchard/wideboi/internal/client/compose"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server"
	"github.com/lmorchard/wideboi/internal/server/term"
	"github.com/lmorchard/wideboi/internal/transport"
)

// pauseHarnessScreen is the minimum host screen Client.Draw needs; it
// exists only so the draw path runs in the harness.
type pauseHarnessScreen struct {
	compose.Surface
}

func (s *pauseHarnessScreen) HideCursor()                {}
func (s *pauseHarnessScreen) ShowCursor()                {}
func (s *pauseHarnessScreen) SetCursorPosition(int, int) {}

// TestSustainedOutputFrameGaps drives continuous output through the same
// server render, patch, encode, client apply and draw path a session uses,
// and records frames that take longer than frameGapThreshold.
//
// The default run is a short smoke. Set WIDEBOI_PAUSE_FRAMES for a longer
// run, WIDEBOI_PAUSE_PANES for a multi-pane case, and
// WIDEBOI_CPUPROFILE / WIDEBOI_MEMPROFILE / WIDEBOI_MUTEXPROFILE to
// prefixes to write profiles next to the run (the same naming as
// cmd/wideboi/profile.go). Set GODEBUG=gctrace=1 in the environment to
// correlate a gap with a collection.
func TestSustainedOutputFrameGaps(t *testing.T) {
	frames := 30
	if v := os.Getenv("WIDEBOI_PAUSE_FRAMES"); v != "" {
		n, err := parsePositiveIntEnv(v)
		if err != nil {
			t.Fatalf("WIDEBOI_PAUSE_FRAMES=%q: %v", v, err)
		}
		frames = n
	}
	panes := 1
	if v := os.Getenv("WIDEBOI_PAUSE_PANES"); v != "" {
		n, err := parsePositiveIntEnv(v)
		if err != nil {
			t.Fatalf("WIDEBOI_PAUSE_PANES=%q: %v", v, err)
		}
		panes = n
	}

	stopProfiles := startHarnessProfiles(t)
	defer stopProfiles()

	run := func(t *testing.T, panes int) {
		const cols, rows = 160, 48
		const frameGapThreshold = 100 * time.Millisecond

		cli := client.NewClient(transport.NewInProcChannel(256), cols*panes+2, rows+2, "C-b")
		cli.SetLayoutMode(protocol.LayoutScroll)
		columns := make([]protocol.ColumnData, panes)
		for i := range columns {
			columns[i] = protocol.ColumnData{PaneID: i + 1, Width: cols, Height: rows}
		}
		cli.HandleServerMsg(protocol.MsgLayoutSnapshot{Columns: columns})
		screen := &pauseHarnessScreen{Surface: compose.NewSurface(cols*panes+2, rows+2)}

		grids := make([]term.Grid, panes)
		panesByID := make([]*server.Pane, panes)
		baselines := make([]protocol.MsgPaneUpdate, panes)
		for i := range grids {
			grid := term.NewVT(cols, rows)
			// Fill the screen so every frame renders a full grid: a pause
			// on an almost-empty screen hides the cost being measured.
			for line := range rows {
				_, _ = grid.Write([]byte(fmt.Sprintf(
					"previous output line %d %s\r\n", line, strings.Repeat("x", cols-40))))
			}
			grids[i] = grid
			panesByID[i] = server.NewCustomPane(i+1, grid, cols, rows)
			update, ok := panesByID[i].UpdateMessageForOffset(0, false)
			if !ok {
				t.Fatalf("pane %d produced no initial update", i+1)
			}
			update.Generation = 1
			baselines[i] = update
			cli.HandleServerMsg(update)
		}

		slowest, slowFrame, overThreshold := time.Duration(0), -1, 0
		start := time.Now()

		for frame := 0; frame < frames; frame++ {
			frameStart := time.Now()
			for i := range grids {
				_, _ = grids[i].Write([]byte(fmt.Sprintf(
					"frame %d pane %d: %s\r\n", frame, i+1, strings.Repeat("y", cols-60))))
				next, ok := panesByID[i].UpdateMessageForOffset(0, false)
				if !ok {
					t.Fatalf("pane %d produced no update", i+1)
				}
				// The render does not stamp the wire generation; the
				// server's broadcaster does. Without this, BuildPanePatch
				// refuses and every frame is a full update.
				next.Generation = baselines[i].Generation + 1
				var msg any = next
				if patch, ok := protocol.BuildPanePatch(baselines[i], next); ok {
					msg = patch
				}
				baselines[i] = next
				wire, err := protocol.MarshalServer(msg)
				if err != nil {
					t.Fatalf("encode pane %d: %v", i+1, err)
				}
				decoded, err := protocol.UnmarshalServer(wire)
				if err != nil {
					t.Fatalf("decode pane %d: %v", i+1, err)
				}
				cli.HandleServerMsg(decoded)
			}
			cli.Draw(screen)
			took := time.Since(frameStart)
			if took > slowest {
				slowest, slowFrame = took, frame
			}
			if took > frameGapThreshold {
				overThreshold++
			}
			// Pace at the server's frame interval so GC pressure is
			// sustained rather than a tight loop.
			if rest := 33*time.Millisecond - time.Since(frameStart); rest > 0 {
				time.Sleep(rest)
			}
		}

		t.Logf("panes=%d frames=%d elapsed=%s slowest=%s at frame %d; frames over %s: %d",
			panes, frames, time.Since(start), slowest, slowFrame, frameGapThreshold, overThreshold)
		// The smoke catches a hang, not a hitch; the report carries the
		// measured numbers.
		if slowest > 5*time.Second {
			t.Fatalf("a frame took %s: that is a hang, not a hitch", slowest)
		}
	}

	run(t, 1)
	if panes > 1 {
		run(t, panes)
	}
}

func parsePositiveIntEnv(v string) (int, error) {
	n := 0
	for i := range v {
		if v[i] < '0' || v[i] > '9' {
			return 0, fmt.Errorf("not a positive integer")
		}
		n = n*10 + int(v[i]-'0')
	}
	if n <= 0 {
		return 0, fmt.Errorf("not a positive integer")
	}
	return n, nil
}

// startHarnessProfiles writes CPU, heap, and mutex profiles when their
// prefixes are set, using the same file naming as the product's own
// profiling (cmd/wideboi/profile.go).
func startHarnessProfiles(t *testing.T) func() {
	t.Helper()
	pid := os.Getpid()

	var cpuFile *os.File
	if prefix := os.Getenv("WIDEBOI_CPUPROFILE"); prefix != "" {
		path := profilePath(prefix, "harness", "cpu", pid)
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create CPU profile: %v", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			t.Fatalf("start CPU profile: %v", err)
		}
		cpuFile = f
		t.Logf("CPU profile: %s", path)
	}

	if prefix := os.Getenv("WIDEBOI_MUTEXPROFILE"); prefix != "" {
		runtime.SetMutexProfileFraction(1)
		t.Logf("mutex profile prefix: %s", prefix)
	}

	return func() {
		if cpuFile != nil {
			pprof.StopCPUProfile()
			_ = cpuFile.Close()
		}
		if prefix := os.Getenv("WIDEBOI_MEMPROFILE"); prefix != "" {
			path := profilePath(prefix, "harness", "mem", pid)
			if f, err := os.Create(path); err != nil {
				t.Logf("create heap profile: %v", err)
			} else {
				_ = pprof.WriteHeapProfile(f)
				_ = f.Close()
				t.Logf("heap profile: %s", path)
			}
		}
		if prefix := os.Getenv("WIDEBOI_MUTEXPROFILE"); prefix != "" {
			path := profilePath(prefix, "harness", "mutex", pid)
			if f, err := os.Create(path); err != nil {
				t.Logf("create mutex profile: %v", err)
			} else {
				if p := pprof.Lookup("mutex"); p != nil {
					_ = p.WriteTo(f, 0)
				}
				_ = f.Close()
				t.Logf("mutex profile: %s", path)
			}
		}
	}
}
