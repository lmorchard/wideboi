package server

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/lmorchard/wideboi/internal/server/ptyx"
	"github.com/lmorchard/wideboi/internal/server/term"
)

// detachReaderWait bounds how long Detach waits for the pty reader to
// leave its Read. The deadline armed below is what releases it, so this
// is a wedge detector, not a timeout to tune.
const detachReaderWait = 2 * time.Second

// DetachedPane is a pane lifted out of a session with its child still
// running: the PTY master, the pid, and the state needed to rebuild the
// pane in another session or back in this one.
type DetachedPane struct {
	ID       int
	PID      int
	Cols     int
	Rows     int
	Keep     bool
	Snapshot *term.GridSnapshot

	title          string
	hasCustomTitle bool
	customTitle    string

	// master is the PTY master, open and owned by this value until the
	// receiver takes it. At least one of master and pty is set: pty is
	// the existing owner, kept so the reaper goroutine outlives a
	// detach that fails to send.
	master *os.File
	pty    *ptyx.Pane
}

// Master returns the PTY master for transfer. The caller does not close
// it; handing it to another process or back through Restore does.
func (d *DetachedPane) Master() *os.File { return d.master }

// Detach stops the pumps, serializes the screen, and releases the PTY
// master without closing it. The child is untouched: no SIGHUP, no
// signal, no wait. The reaper goroutine keeps waiting, because the child
// is still this process's child even after another server adopts the
// master.
//
// The pane must already be out of the layout. A pane that is still in
// the strip keeps broadcasting frames from a grid that Detach closes.
func (p *Pane) Detach() (*DetachedPane, error) {
	if p.pty == nil {
		return nil, errors.New("pane has no child process to move")
	}
	if p.detached.Swap(true) {
		return nil, errors.New("pane is already detached")
	}

	d := &DetachedPane{
		ID:    p.id,
		PID:   p.pty.PID(),
		Cols:  p.cols,
		Rows:  p.rows,
		Keep:  p.keep,
		pty:   p.pty,
		title: p.Title(),
	}
	d.hasCustomTitle = p.hasCustomTitle
	d.customTitle, _ = p.CustomTitle()

	// Release the reader first. It is parked in Read on the master, and
	// the snapshot below must describe a screen no one is writing to.
	// An expired deadline makes that Read return without closing the
	// descriptor, which is the one thing a hangup would do that this
	// must not.
	if err := p.pty.SetReadDeadline(time.Now()); err != nil {
		p.detached.Store(false)
		return nil, fmt.Errorf("releasing pty reader: %w", err)
	}
	if err := p.waitReader(detachReaderWait); err != nil {
		_ = p.pty.SetReadDeadline(time.Time{})
		p.detached.Store(false)
		return nil, err
	}

	p.renderMu.Lock()
	if sn, ok := p.grid.(term.Snapshotter); ok {
		d.Snapshot = sn.ExportSnapshot()
	}
	// Closing the grid is what ends the emulator writer: it is parked
	// in grid.Read, which returns an error once the grid is closed.
	// Nothing reads this grid again; a receiver restores the snapshot
	// into a fresh one.
	gridErr := p.grid.Close()
	p.renderMu.Unlock()

	p.closeTaps()
	p.closeOnce.Do(func() { close(p.closed) })

	master := p.pty.ReleaseMaster()
	if master == nil {
		return nil, errors.New("pty master was already released")
	}
	d.master = master

	if gridErr != nil && !errors.Is(gridErr, os.ErrClosed) {
		return d, fmt.Errorf("closing emulator: %w", gridErr)
	}
	return d, nil
}

// waitReader waits for the pty reader goroutine to leave Read.
func (p *Pane) waitReader(within time.Duration) error {
	// A pane whose pumps never started has no reader to release; the
	// deadline set by the caller still applies to the master.
	if p.readerDone == nil {
		return nil
	}
	select {
	case <-p.readerDone:
		return nil
	case <-time.After(within):
		return fmt.Errorf("pty reader did not stop within %s", within)
	}
}
