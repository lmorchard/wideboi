// Package server manages multiplexer state, PTY sessions, and layout calculation.
package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server/ptyx"
	"github.com/lmorchard/wideboi/internal/server/term"
)

const CloseGrace = 2 * time.Second
const keyQueueDepth = 256
const ptyWriteTimeout = 50 * time.Millisecond

// Pane is the server-side owner of a PTY-backed process and VT emulator.
type Pane struct {
	id   int
	pty  *ptyx.Pane
	grid term.Grid
	cols int
	rows int
	// dir is the directory the process was started in. The grid's CWD
	// follows OSC 7 and is the better answer whenever a shell reports
	// one; this is what a checkpoint can say for a shell that does not.
	dir string

	// resizeMu serializes Resize against itself and against Close. Before
	// resizePanesLocked released s.mu around its resize calls, s.mu did
	// this job for free. Now two goroutines can be in that unlocked window
	// at once -- the Run loop handling a MsgResize/verb, and a pty-reader
	// goroutine calling onPaneExit for a *different* pane that also
	// resizes every survivor -- and both can reach the same pane's Resize
	// concurrently. p.cols/p.rows are plain ints and term.Grid.Resize does
	// an unlocked read-out/reflow/write-back of the cell buffer, so that
	// race is real, not theoretical.
	resizeMu             sync.Mutex
	lastResizeGeneration uint64
	// renderBuf is the scratch screen UpdateMessageForOffset renders into.
	// It is reused frame to frame when the geometry is unchanged, which
	// keeps the per-frame cell grid out of the allocator (40% of this
	// path's bytes in the #402 profile). UpdateMessageForOffset runs under
	// resizeMu, so no two renders share it, and it is never handed to a
	// caller: the wire rows are copied out of it into a fresh message.
	// Reuse is only safe because the live path overwrites every cell; see
	// the offset > 0 clear in UpdateMessageForOffset.
	renderBuf     uv.ScreenBuffer
	renderBufCols int
	renderBufRows int
	// linkMap and links provide stable LinkID assignments across consecutive frames
	// so shift detection in BuildPanePatch remains effective during scrolling.
	linkMap map[string]uint32
	links   []string
	// renderMu keeps grid.Close from overlapping a pane snapshot. Renderers
	// acquire resizeMu first, so a renderer waiting behind a wedged Resize
	// cannot prevent Close from reaching grid.Close to break that wedge.
	renderMu sync.RWMutex

	// input is keys and mouse events for the child, in one queue so
	// they reach it in the order the user produced them.
	input   chan uv.Event
	dropped atomic.Uint64

	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error

	// detached marks a pane whose master has left this process without
	// the child being hung up. The pty reader consults it on the way out
	// so a released descriptor is not mistaken for a child that exited.
	// readerDone closes when that goroutine has left Read.
	detached   atomic.Bool
	readerDone chan struct{}

	// closeGrace overrides CloseGrace for this pane. Zero means the
	// default; see graceOrDefault.
	closeGrace time.Duration

	// ptyWritten, if set, is called by the pty-writer after each write to
	// the pty with the byte count. Tests use it to slow that hop down and
	// to see when bytes have really left the process.
	ptyWritten func(n int)
	onOutput   func()

	dead atomic.Bool

	queryTheme  atomic.Pointer[QueryTheme]
	keep        bool
	isDashboard bool

	// exited and exitCode record a kept pane's exit (split --keep); see
	// Server.watchKeptPane.
	exitMu   sync.Mutex
	exited   bool
	exitCode int

	failMu   sync.Mutex
	failures []error

	titleMu        sync.RWMutex
	customTitle    string
	hasCustomTitle bool

	explicitStatusMu  sync.RWMutex
	explicitStatus    protocol.PaneStatus
	hasExplicitStatus bool
	explicitStatusAt  time.Time

	tapMu      sync.RWMutex
	taps       map[uint64]chan []byte
	tapsClosed bool
	nextTapID  uint64
}

// graceOrDefault resolves the hangup grace for this pane.
//
// The resolution happens here, at the point of use, rather than in a
// constructor: the white-box fixtures in this package build &Pane{}
// literals directly (status_test.go, transport_close_test.go,
// pane_wedge_test.go), and a constructor cannot reach those. Zero
// therefore has to mean the default, or those fixtures would tear down
// with no grace at all and quietly stop exercising the real path.
func (p *Pane) graceOrDefault() time.Duration {
	if p.closeGrace <= 0 {
		return CloseGrace
	}
	return p.closeGrace
}

// NewPane spawns argv on a PTY sized cols x rows for the given pane id.
func NewPane(id int, argv []string, cols, rows int, dir string, env ...string) (*Pane, error) {
	p, err := ptyx.Spawn(argv, cols, rows, dir, env...)
	if err != nil {
		return nil, err
	}
	return &Pane{
		id:     id,
		pty:    p,
		grid:   term.NewVT(cols, rows),
		cols:   cols,
		rows:   rows,
		dir:    dir,
		input:  make(chan uv.Event, keyQueueDepth),
		closed: make(chan struct{}),
	}, nil
}

// NewCustomPane creates a non-PTY pane backed by an explicit term.Grid.
func NewCustomPane(id int, grid term.Grid, cols, rows int) *Pane {
	return &Pane{
		id:     id,
		grid:   grid,
		cols:   cols,
		rows:   rows,
		input:  make(chan uv.Event, keyQueueDepth),
		closed: make(chan struct{}),
	}
}

// AdoptPane creates a pane from an adopted PTY and restored grid.
func AdoptPane(id int, pty *ptyx.Pane, grid term.Grid, cols, rows int, keep bool) *Pane {
	return &Pane{
		id:     id,
		pty:    pty,
		grid:   grid,
		cols:   cols,
		rows:   rows,
		keep:   keep,
		input:  make(chan uv.Event, keyQueueDepth),
		closed: make(chan struct{}),
	}
}

// ID returns the pane's unique identifier.
func (p *Pane) ID() int { return p.id }

// RawBytes represents unencoded bytes (such as pasted text) destined for
// the child process, queued alongside key and mouse events.
type RawBytes []byte

// Start begins pumping bytes between the child and the emulator.
func (p *Pane) Start(onExit func()) {
	p.readerDone = make(chan struct{})
	if p.pty == nil {
		go func() {
			<-p.closed
			onExit()
		}()
		return
	}

	// PTY output -> emulator.
	go func() {
		defer func() {
			if p.readerDone != nil {
				close(p.readerDone)
			}
			if r := recover(); r != nil {
				p.panicked("pty-reader", r)
				return
			}
			// A detached pane's reader was released on purpose. Its
			// master is still open in another process, so this is not
			// an exit and must not tear anything down.
			if p.detached.Load() {
				return
			}
			onExit()
		}()
		buf := make([]byte, 4096)
		qs := newQueryScanner()
		for {
			n, err := p.pty.Master.Read(buf)
			if n > 0 {
				p.broadcastRawBytes(buf[:n])
				if t := p.queryTheme.Load(); t != nil {
					qs.SetTheme(*t)
				}
				cols, rows := p.Size()
				cleaned, replies := qs.process(buf[:n], cols, rows)
				if len(replies) > 0 {
					_, _ = p.pty.WriteBounded(replies, ptyWriteTimeout)
				}
				if len(cleaned) > 0 {
					_, _ = p.grid.Write(cleaned)
					if p.onOutput != nil {
						p.onOutput()
					}
				}
			}
			if err != nil {
				p.closeTaps()
				return
			}
		}
	}()

	// Emulator output (keys, replies) -> PTY.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				p.panicked("pty-writer", r)
			}
			if p.grid != nil {
				_ = p.grid.Close()
			}
		}()
		buf := make([]byte, 4096)
		for {
			n, err := p.grid.Read(buf)
			if n > 0 {
				_, werr := p.pty.WriteBounded(buf[:n], ptyWriteTimeout)
				if p.ptyWritten != nil {
					p.ptyWritten(n)
				}
				if werr != nil {
					if errors.Is(werr, os.ErrDeadlineExceeded) {
						p.dropped.Add(uint64(n))
						continue
					}
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// Queued key events -> emulator.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				p.panicked("key-writer", r)
			}
		}()
		for {
			select {
			case ev := <-p.input:
				switch ev := ev.(type) {
				case uv.KeyEvent:
					p.grid.SendKey(ev)
				case uv.MouseEvent:
					p.grid.SendMouse(ev)
				case RawBytes:
					if p.grid != nil {
						p.grid.SendText(string(ev))
					} else {
						_, _ = p.Write(ev)
					}
				case inputFlush:
					// Everything queued before this is with vt or the
					// pty. An empty send still waits for the pty-writer's
					// next Read (io.Pipe), which it makes only once its
					// previous pty write has returned.
					p.grid.SendText("")
					close(ev)
				}
			case <-p.closed:
				return
			}
		}
	}()
}

// SendKey queues a decoded key event for the pane's child.
func (p *Pane) SendKey(k uv.KeyEvent) {
	select {
	case p.input <- k:
	default:
		p.dropped.Add(1)
	}
}

// SendBytes queues raw input bytes (e.g. paste) for the pane's child.
// Like SendKey, it queues into p.input so calling it never blocks under s.mu.
func (p *Pane) SendBytes(b []byte) {
	if len(b) == 0 {
		return
	}
	cp := append([]byte(nil), b...)
	select {
	case p.input <- RawBytes(cp):
	default:
		p.dropped.Add(uint64(len(b)))
	}
}

// SendMouse queues a mouse event for the pane's child. It rides the key
// writer's goroutine because vt's SendMouse, like SendKey, writes to an
// io.Pipe and blocks until the pty-writer reads -- calling it inline
// under s.mu would stall the server behind a slow child.
//
// Motion is dropped once the queue is half full. It is the one event
// that is safe to lose -- the next motion supersedes it -- and a fast
// drag produces a flood of it, which must not crowd out the release
// that ends the drag. A child that never sees button-up believes the
// button is still held.
func (p *Pane) SendMouse(m uv.MouseEvent) {
	if _, ok := m.(uv.MouseMotionEvent); ok && len(p.input) >= cap(p.input)/2 {
		p.dropped.Add(1)
		return
	}
	select {
	case p.input <- m:
	default:
		p.dropped.Add(1)
	}
}

// SendText forwards text directly to the emulator.
func (p *Pane) SendText(text string) {
	p.grid.SendText(text)
}

// Dead reports whether a pump goroutine panicked.
func (p *Pane) Dead() bool { return p.dead.Load() }

// Draw renders the pane's current cell state onto dst inside area.
func (p *Pane) Draw(dst uv.Screen, area image.Rectangle) {
	p.grid.Draw(dst, area)
}

// DrawAt renders the pane's cell state at the given scroll offset onto dst inside area.
func (p *Pane) DrawAt(dst uv.Screen, area image.Rectangle, offset int) {
	p.grid.DrawAt(dst, area, offset)
}

// Resize changes the pane's logical size: the emulator's grid and the
// child's PTY window, in that order.
//
// The emulator first because term.Reflow reads its cells out, reflows
// them and writes them back, so the grid must be consistent before the
// child is told to redraw against it. The child second because
// TIOCSWINSZ raises SIGWINCH, and a well-behaved full-screen app repaints
// immediately.
//
// Held under resizeMu for its whole body, including the no-op check: two
// callers racing on the same pane could otherwise both read stale
// p.cols/p.rows, both decide a resize is needed, and both run
// term.Reflow's read-out/write-back concurrently against the same buffer.
func (p *Pane) Resize(cols, rows int) error {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	return p.resizeLocked(cols, rows)
}

// ResizeOrdered ignores a geometry snapshot superseded while the server lock
// was released. Generation is assigned under Server.mu before that release.
func (p *Pane) ResizeOrdered(cols, rows int, generation uint64) error {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	if generation <= p.lastResizeGeneration {
		return nil
	}
	p.lastResizeGeneration = generation
	return p.resizeLocked(cols, rows)
}

func (p *Pane) resizeLocked(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return fmt.Errorf("pane %d: refusing resize to %dx%d", p.id, cols, rows)
	}
	if cols == p.cols && rows == p.rows {
		return nil
	}
	p.cols, p.rows = cols, rows
	p.grid.Resize(cols, rows)
	// An exited kept pane still reflows its screen, but there is no
	// child left to tell.
	if _, exited := p.ExitStatus(); p.pty != nil && !exited {
		return p.pty.Resize(cols, rows)
	}
	return nil
}

// Write forwards raw bytes to the child process.
//
// Uses ptyWriteTimeout so a child that has stopped reading its stdin
// cannot hold callers (including Server.handleClientMsg under s.mu)
// indefinitely.
func (p *Pane) Write(b []byte) (int, error) {
	if p.pty == nil {
		return len(b), nil
	}
	n, err := p.pty.WriteBounded(b, ptyWriteTimeout)
	if p.ptyWritten != nil && n > 0 {
		p.ptyWritten(n)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) && n < len(b) {
		p.dropped.Add(uint64(len(b) - n))
	}
	return n, err
}

// Size reports logical dimensions.
//
// Locked under resizeMu, the same lock Resize holds while writing
// p.cols/p.rows: Resize no longer runs under s.mu (resizePanesLocked
// releases it around the resize calls), so a caller reading Size only
// under s.mu -- as Server.PaneSize does -- would otherwise race a
// concurrent Resize on the same plain, unguarded ints.
func (p *Pane) Size() (cols, rows int) {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	return p.cols, p.rows
}

// CursorPosition reports the cell coordinates of the cursor relative to origin.
func (p *Pane) CursorPosition() image.Point { return p.grid.CursorPosition() }

// CursorVisible reports whether DECTCEM cursor visibility is enabled.
func (p *Pane) CursorVisible() bool { return p.grid.CursorVisible() }

// SetCustomTitle sets a user-defined title that overrides the child terminal title.
func (p *Pane) SetCustomTitle(title string) {
	p.titleMu.Lock()
	p.customTitle = title
	p.hasCustomTitle = true
	p.titleMu.Unlock()
}

// ClearCustomTitle removes the user-defined title override, restoring child terminal title tracking.
func (p *Pane) ClearCustomTitle() {
	p.titleMu.Lock()
	p.customTitle = ""
	p.hasCustomTitle = false
	p.titleMu.Unlock()
}

// CustomTitle reports the user-defined title, if one has been set.
func (p *Pane) CustomTitle() (title string, ok bool) {
	p.titleMu.RLock()
	defer p.titleMu.RUnlock()
	return p.customTitle, p.hasCustomTitle
}

// Title reports the pane's terminal title. If a custom title has been set by the user,
// it returns the custom title. Otherwise, it reports the child's terminal title,
// or "" if never set.
// ProgramStatus reports the pane's most urgent OSC 7501 record.
func (p *Pane) ProgramStatus() protocol.PaneActivity {
	type programStatuser interface {
		ProgramStatus() protocol.PaneActivity
	}
	if g, ok := p.grid.(programStatuser); ok {
		return g.ProgramStatus()
	}
	return protocol.PaneActivity{}
}

func (p *Pane) Title() string {
	p.titleMu.RLock()
	if p.hasCustomTitle {
		title := p.customTitle
		p.titleMu.RUnlock()
		return title
	}
	p.titleMu.RUnlock()
	return p.grid.Title()
}

// CWD reports the pane's current working directory, or "" if not set.
func (p *Pane) CWD() string { return p.grid.CWD() }

// SpawnDir is the directory the pane's process was started in. A shell
// that never reported its working directory with OSC 7 still has this,
// which is what a session checkpoint falls back to.
func (p *Pane) SpawnDir() string { return p.dir }

// UserVars reports the pane's agent metadata set via OSC 1337.
func (p *Pane) UserVars() map[string]string { return p.grid.UserVars() }

// explicitStatusMaxAge bounds how long an explicit status outranks the live
// screen. A hook writer refreshes the override on every lifecycle event, so a
// live agent keeps it fresh. Past the bound the override is a statement about
// the past, and only a screen that still agrees with it can uphold the claim;
// otherwise the pane reports what its screen says. This is one exception, not
// a precedence table: exit status still outranks everything, and no other
// source exists yet (see issue #418).
const explicitStatusMaxAge = 2 * time.Minute

// Status reports the current agent status of the pane. A kept pane whose
// process has exited reports done or failed by its exit code, whatever
// its output last said. A recent explicit status set via set-pane-status
// overrides PTY output heuristics; a stale one yields to the screen.
func (p *Pane) Status() protocol.PaneStatus {
	if code, exited := p.ExitStatus(); exited {
		if code == 0 {
			return protocol.StatusDone
		}
		return protocol.StatusFailed
	}
	p.explicitStatusMu.RLock()
	explicit := p.explicitStatus
	hasExplicit := p.hasExplicitStatus
	explicitAt := p.explicitStatusAt
	p.explicitStatusMu.RUnlock()

	if hasExplicit && time.Since(explicitAt) < explicitStatusMaxAge {
		return explicit
	}

	screen := p.grid.Status()
	if hasExplicit && screen == explicit {
		return explicit
	}
	return screen
}

// ScreenHash returns a short stable digest of the pane's visible screen
// text. The server computes it in both the read and the send paths, so a
// caller never has to reproduce the serialization to compare.
func (p *Pane) ScreenHash() string {
	if p.grid == nil {
		return ""
	}
	text, _ := p.DumpText(false, 0, 0, 0, false)
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// ScreenTail returns the last lines of the pane's visible screen, for a
// caller that needs to re-read after a refused send.
func (p *Pane) ScreenTail(lines int) string {
	if p.grid == nil {
		return ""
	}
	text, _ := p.DumpText(false, 0, 0, lines, false)
	return text
}

// SetExplicitStatus sets an authoritative agent status override on the pane,
// taking precedence over PTY output heuristics.
func (p *Pane) SetExplicitStatus(st protocol.PaneStatus) {
	p.explicitStatusMu.Lock()
	p.explicitStatus = st
	p.hasExplicitStatus = true
	p.explicitStatusAt = time.Now()
	p.explicitStatusMu.Unlock()
}

// ClearExplicitStatus removes the authoritative status override,
// allowing the pane to resume heuristic and OSC tracking.
func (p *Pane) ClearExplicitStatus() {
	p.explicitStatusMu.Lock()
	p.hasExplicitStatus = false
	p.explicitStatusAt = time.Time{}
	p.explicitStatusMu.Unlock()
}

// ExitStatus reports whether a kept pane's process has exited, and its
// exit code. Unkept panes never report exited: they are removed instead.
func (p *Pane) ExitStatus() (code int, exited bool) {
	p.exitMu.Lock()
	defer p.exitMu.Unlock()
	return p.exitCode, p.exited
}

// ExitSummary is the pane's process and how it ended, for logs: the
// reaped status in words, "not reaped" while it runs (or outlived the
// hangup grace), "no process" for a pane with no pty behind it.
func (p *Pane) ExitSummary() (pid int, status string) {
	if p.pty == nil {
		return 0, "no process"
	}
	desc, reaped := p.pty.ExitDescription()
	if !reaped {
		return p.pty.PID(), "not reaped"
	}
	return p.pty.PID(), desc
}

func (p *Pane) markExited(code int) {
	p.exitMu.Lock()
	p.exited, p.exitCode = true, code
	p.exitMu.Unlock()
}

// SetOnBell configures a callback for terminal BEL characters.
func (p *Pane) SetOnBell(fn func()) {
	if p.grid != nil {
		p.grid.OnBell(fn)
	}
}

// SetOnClipboard configures a callback for OSC 52 clipboard writes.
func (p *Pane) SetOnClipboard(fn func(text string)) {
	if p.grid != nil {
		p.grid.OnClipboard(fn)
	}
}

// SetOnOutput registers a callback invoked when new PTY bytes are written to the terminal grid.
func (p *Pane) SetOnOutput(fn func()) {
	p.onOutput = fn
}

// SetQueryTheme configures synthesized colors for environment queries.
func (p *Pane) SetQueryTheme(t QueryTheme) {
	p.queryTheme.Store(&t)
}

// reapedExitCode is the child's exit status if it has been reaped.
// Custom panes have no child and so no status.
func (p *Pane) reapedExitCode() (int, bool) {
	if p.pty == nil {
		return 0, false
	}
	return p.pty.ExitCode()
}

// UpdateMessageForOffset constructs a protocol.MsgPaneUpdate for wire transport
// at a specific scroll offset. When offset > 0, cursor visibility is suppressed.
// It returns false if the pane began closing before rendering could start.
func (p *Pane) UpdateMessageForOffset(offset int, unreadOutput bool) (protocol.MsgPaneUpdate, bool) {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	p.renderMu.RLock()
	defer p.renderMu.RUnlock()
	select {
	case <-p.closed:
		return protocol.MsgPaneUpdate{}, false
	default:
	}
	cols, rows := p.cols, p.rows

	if p.renderBuf.RenderBuffer == nil || p.renderBufCols != cols || p.renderBufRows != rows {
		p.renderBuf = uv.NewScreenBuffer(cols, rows)
		p.renderBufCols, p.renderBufRows = cols, rows
	} else if offset > 0 {
		// The live path (offset <= 0) fills the whole area with the pane's
		// background before drawing, so nothing stale survives. The
		// scrollback path only writes cells that exist, so a reused buffer
		// needs clearing or a hole shows the previous frame's cell.
		p.renderBuf.Clear()
	}
	buf := p.renderBuf
	p.DrawAt(buf, image.Rect(0, 0, cols, rows), offset)

	lines := make([]protocol.LineData, rows)
	if len(p.links) > 1000 {
		p.linkMap = nil
		p.links = nil
	}
	if p.linkMap == nil {
		p.linkMap = make(map[string]uint32)
	}
	linksOnScreen := 0

	for y := 0; y < rows; y++ {
		line := make(protocol.LineData, cols)
		for x := 0; x < cols; x++ {
			c := buf.CellAt(x, y)
			if c == nil {
				line[x] = protocol.CellData{Content: " ", Width: 1}
				continue
			}
			content := c.Content
			if content == "" {
				content = " "
			}
			w := c.Width
			if w <= 0 {
				w = 1
			}
			var linkID uint32
			if c.Link.URL != "" {
				linksOnScreen++
				if id, ok := p.linkMap[c.Link.URL]; ok {
					linkID = id
				} else {
					linkID = uint32(len(p.links) + 1)
					p.linkMap[c.Link.URL] = linkID
					p.links = append(p.links, c.Link.URL)
				}
			}
			line[x] = protocol.CellData{
				Content: content,
				Width:   w,
				Style:   protocol.EncodeStyle(c.Style),
				LinkID:  linkID,
			}
		}
		lines[y] = line
	}

	if linksOnScreen == 0 && len(p.links) > 0 {
		p.linkMap = nil
		p.links = nil
	}

	wrappedLines := make([]bool, rows)
	for y := 0; y < rows-1; y++ {
		lastCell := buf.CellAt(cols-1, y)
		isOccupied := lastCell != nil && lastCell.Content != "" && lastCell.Content != " "
		if !isOccupied && cols >= 2 {
			prevCell := buf.CellAt(cols-2, y)
			if prevCell != nil && prevCell.Width > 1 {
				isOccupied = true
			}
		}
		if isOccupied {
			nextHasContent := false
			for nx := 0; nx < cols; nx++ {
				nc := buf.CellAt(nx, y+1)
				if nc != nil && nc.Content != "" && nc.Content != " " {
					nextHasContent = true
					break
				}
			}
			wrappedLines[y] = nextHasContent
		}
	}

	cp := p.CursorPosition()
	cursorVisible := p.CursorVisible()
	if offset > 0 {
		cursorVisible = false
	}
	return protocol.MsgPaneUpdate{
		PaneID:        p.id,
		Cols:          cols,
		Rows:          rows,
		Lines:         lines,
		CursorX:       cp.X,
		CursorY:       cp.Y,
		CursorVisible: cursorVisible,
		MouseTracking: p.grid.MouseTracking(),
		ScrollOffset:  offset,
		ScrollbackLen: p.ScrollbackLen(),
		UnreadOutput:  unreadOutput,
		Links:         append([]string(nil), p.links...),
		WrappedLines:  wrappedLines,
	}, true
}

// Generation reports the grid's change counter; see term.Grid.Generation.
func (p *Pane) Generation() uint64 { return p.grid.Generation() }

// OutputGen reports the child terminal output counter; see term.Grid.OutputGen.
func (p *Pane) OutputGen() uint64 { return p.grid.OutputGen() }

func (p *Pane) ScrollbackLen() int { return p.grid.ScrollbackLen() }
func (p *Pane) HistoryRows() protocol.MsgHistorySnapshot {
	p.renderMu.RLock()
	defer p.renderMu.RUnlock()
	length, rows := p.grid.HistoryRows()
	return protocol.MsgHistorySnapshot{PaneID: p.id, ScrollbackLen: length, Rows: rows}
}
func (p *Pane) ScrollOffset() int          { return p.grid.ScrollOffset() }
func (p *Pane) SetScrollOffset(offset int) { p.grid.SetScrollOffset(offset) }

// CaptureText extracts the text of the pane's terminal buffer.
func (p *Pane) CaptureText(scrollback bool, maxLines int) string {
	p.renderMu.RLock()
	defer p.renderMu.RUnlock()

	select {
	case <-p.closed:
		return ""
	default:
	}
	return p.grid.CaptureText(scrollback, maxLines)
}

// DumpText extracts text from the pane's terminal buffer with pagination and formatting.
func (p *Pane) DumpText(scrollback bool, offset int, limit int, tailLines int, ansi bool) (string, int) {
	p.renderMu.RLock()
	defer p.renderMu.RUnlock()

	select {
	case <-p.closed:
		return "", 0
	default:
	}
	return p.grid.DumpText(scrollback, offset, limit, tailLines, ansi)
}

// Close hangs up the pane's pty and closes its emulator.
//
// pty.Hangup and grid.Close run BEFORE resizeMu is taken, not after. They
// are the only two things that can unblock a Resize wedged mid-flight: the
// pinned x/vt writes an in-band resize notification into the emulator's
// own reply pipe during Resize when that mode is enabled, that pipe is
// unbuffered, and its only drainer is the pane's pty-writer pump -- which
// can itself be blocked in Master.Write against a child that has stopped
// reading its stdin. Hangup closes Master, unparking the pump so it drains
// the pipe; grid.Close unblocks the pipe directly. An earlier version of
// this fix took resizeMu first, which meant Close waited on the very lock
// a wedged Resize was holding, and only Close's own Hangup/grid.Close could
// ever release that Resize -- an unrecoverable hang on quit, not a race.
//
// This does reopen a window: Hangup/grid.Close can now run concurrently with
// a Resize that is not wedged, merely still in flight. That used to be a
// real race on the underlying pty fd -- ptyx.Pane.Hangup's Master.Close vs.
// ptyx.Pane.Resize's Setsize ioctl, confirmed under -race -- because
// pty.Setsize calls f.Fd() and hands the raw descriptor to the ioctl
// syscall with no reference held on the underlying poll.FD, so a
// concurrent Close could leave it pointed at a stale, reused descriptor.
// ptyx.Pane.Resize now issues that ioctl through the master's
// SyscallConn instead (see ptyx/ioctl.go's setsize), which increfs the
// poll.FD for the call and errors once the file is closed rather than
// racing it, so this window is merely concurrent, not racy: accepted,
// because no design with a single pane-level mutex can give both "Close
// never blocks on a wedged Resize" and "Close never overlaps an
// in-flight one" at once -- the pipe an unwedge depends on is exactly
// what a concurrently-running Resize is also touching. resizeMu is still
// taken for the bookkeeping that follows, once any wedge still in
// progress has had its chance to break.
//
// The whole body runs inside closeOnce, caching its result in closeErr.
// Only wrapping the `close(p.closed)` line, as this used to, left the
// teardown and grid.Close unprotected against a second concurrent Close
// call reaching them at the same time. Unreachable today -- every caller
// removes the pane from s.panes under s.mu before closing it -- but
// Close is public API this
// package cannot fully control, and enforcing the precondition here
// costs nothing: a second concurrent caller now simply waits for the
// first's teardown and gets the same cached result.
func (p *Pane) Close() error {
	// A detached pane has no master to hang up on and no grid to close;
	// whoever adopted the descriptor owns the teardown now.
	if p.detached.Load() {
		return nil
	}
	p.closeOnce.Do(func() {
		close(p.closed)
		p.closeTaps()

		if p.pty != nil {
			p.pty.Hangup(p.graceOrDefault())
		}
		p.renderMu.Lock()
		gridErr := p.grid.Close()
		p.renderMu.Unlock()

		p.resizeMu.Lock()
		defer p.resizeMu.Unlock()

		var errs []error
		if gridErr != nil {
			errs = append(errs, fmt.Errorf("close emulator: %w", gridErr))
		}
		if n := p.dropped.Load(); n > 0 {
			errs = append(errs, fmt.Errorf("dropped %d keystroke(s): the child stopped reading its stdin", n))
		}

		p.failMu.Lock()
		errs = append(errs, p.failures...)
		p.failMu.Unlock()

		p.closeErr = errors.Join(errs...)
	})
	return p.closeErr
}

func (p *Pane) panicked(where string, r any) {
	err := fmt.Errorf("%s goroutine panicked: %v\n%s", where, r, debug.Stack())
	p.dead.Store(true)
	p.failMu.Lock()
	p.failures = append(p.failures, err)
	p.failMu.Unlock()
}

// recordFailure appends an operational error (e.g. a failed TIOCSWINSZ
// during resize) to be surfaced the next time the pane closes, alongside
// pump-goroutine panics. This exists so a failure can be collected without
// logging it: log.Printf writes to stderr, which is live alt-screen real
// estate while wideboi is running.
func (p *Pane) recordFailure(err error) {
	p.failMu.Lock()
	p.failures = append(p.failures, err)
	p.failMu.Unlock()
}

var _ io.Writer = (*Pane)(nil)

// inputFlush is queued behind pending input by drainInput, and closed
// by the key-writer once everything ahead of it has reached the pty.
type inputFlush chan struct{}

// drainInput waits until every queued key, mouse event and paste has
// been written to the pty, or ceiling passes, and reports whether it
// finished. A pane without a pty has no writer and drains trivially. The
// in-place upgrade calls it before exec, which would otherwise take
// whatever is still queued with it.
func (p *Pane) drainInput(ceiling time.Duration) bool {
	if p.pty == nil {
		return true
	}
	timer := time.NewTimer(ceiling)
	defer timer.Stop()
	done := make(inputFlush)
	select {
	case p.input <- done:
	case <-p.closed:
		return true
	case <-timer.C:
		return false
	}
	select {
	case <-done:
		return true
	case <-p.closed:
		return true
	case <-timer.C:
		return false
	}
}

// AddTap registers a channel to receive raw, unparsed bytes read from the pane's PTY.
// Returns the tap ID and true, or (0, false) if the pane is already closed or its PTY EOF'd.
func (p *Pane) AddTap(ch chan []byte) (uint64, bool) {
	p.tapMu.Lock()
	defer p.tapMu.Unlock()
	if p.tapsClosed {
		return 0, false
	}
	select {
	case <-p.closed:
		return 0, false
	default:
	}
	if p.taps == nil {
		p.taps = make(map[uint64]chan []byte)
	}
	p.nextTapID++
	id := p.nextTapID
	p.taps[id] = ch
	return id, true
}

// RemoveTap unregisters an active raw byte tap.
func (p *Pane) RemoveTap(id uint64) {
	p.tapMu.Lock()
	defer p.tapMu.Unlock()
	delete(p.taps, id)
}

// broadcastRawBytes non-blockingly delivers a copy of chunk to all registered taps.
func (p *Pane) broadcastRawBytes(chunk []byte) {
	p.tapMu.RLock()
	defer p.tapMu.RUnlock()
	if len(p.taps) == 0 {
		return
	}
	cp := append([]byte(nil), chunk...)
	for _, ch := range p.taps {
		select {
		case ch <- cp:
		default:
			// drop on slow consumer to protect live pane
		}
	}
}

// closeTaps closes all active tap channels and marks taps as permanently closed.
func (p *Pane) closeTaps() {
	p.tapMu.Lock()
	defer p.tapMu.Unlock()
	p.tapsClosed = true
	for id, ch := range p.taps {
		close(ch)
		delete(p.taps, id)
	}
}
