package client

import (
	"io"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/lmorchard/wideboi/internal/protocol"
)

// Host status modes accepted by --host-status and the host_status
// configuration key.
const (
	// HostStatusAuto reports the focused pane's status to the host
	// terminal whenever it changes.
	HostStatusAuto = "auto"
	// HostStatusOff writes nothing to the host terminal.
	HostStatusOff = "off"
)

// normalizeHostStatus maps anything unrecognised to auto. config.Load
// validates the value, so this only guards direct callers.
func normalizeHostStatus(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), HostStatusOff) {
		return HostStatusOff
	}
	return HostStatusAuto
}

// hostStatusState is the edge-detection state for host status output.
// last is the exact sequence last written, so a frame that produces the
// same report writes nothing. pane is the pane it described: a focus
// move is its own edge, even when two panes report identically. wrote
// distinguishes "never reported" from a sequence that happens to be
// empty.
type hostStatusState struct {
	mode  string
	last  string
	pane  int
	wrote bool
}

// SetHostStatus configures OSC 7501 output to the host terminal: auto
// (the default) or off. Turning it off forgets the last report, so
// turning it back on reports the current pane again.
func (c *Client) SetHostStatus(mode string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hostStatus = hostStatusState{mode: normalizeHostStatus(mode)}
}

// SyncHostStatus writes the focused pane's report to w when it differs
// from the last one written, and reports whether it wrote.
//
// The caller must hold whatever lock serialises the renderer: the frame
// loop calls this right after Draw/present, so the sequence never lands
// inside a frame. It takes c.mu itself.
func (c *Client) SyncHostStatus(w io.Writer) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hostStatus.mode == HostStatusOff {
		return false, nil
	}
	seq, pane, ok := c.hostStatusSequenceLocked()
	if !ok {
		return false, nil
	}
	if c.hostStatus.wrote && pane == c.hostStatus.pane && seq == c.hostStatus.last {
		return false, nil
	}
	if _, err := io.WriteString(w, seq); err != nil {
		return false, err
	}
	c.hostStatus.last = seq
	c.hostStatus.pane = pane
	c.hostStatus.wrote = true
	return true, nil
}

// ClearHostStatus removes every program status record from the host
// terminal with OSC 7501;state=clear. Every client teardown path calls
// it before restoring the terminal, so a rich tab does not keep showing
// a report for a session that is gone. It reports whether it wrote.
func (c *Client) ClearHostStatus(w io.Writer) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hostStatus.last = ""
	c.hostStatus.pane = 0
	c.hostStatus.wrote = false
	if c.hostStatus.mode == HostStatusOff {
		return false, nil
	}
	if _, err := io.WriteString(w, hostStatusClear); err != nil {
		return false, err
	}
	return true, nil
}

// hostStatusSequenceLocked builds the report for the focused pane and
// names the pane it describes. The false return means there is no
// focused pane to report. c.mu must be held.
func (c *Client) hostStatusSequenceLocked() (string, int, bool) {
	id := c.focusPaneID
	if id == 0 {
		return "", 0, false
	}
	activity, hasRecord := c.paneActivities[id]
	ps := ansi.ProgramStatus{App: "wideboi"}
	if hasRecord {
		ps.State = programStateFor(activity.State)
		ps.Kind = ansi.ProgramStatusKind(activity.Kind)
		ps.Progress = activity.Progress
		ps.HasProgress = activity.HasProgress
		ps.Title = activity.Title
		ps.Message = activity.Msg
	} else {
		// No OSC 7501 record: report what pane status wideboi already
		// derived, under the pane's terminal title.
		ps.State = programStateFor(c.displayStatusLocked(id))
	}
	if ps.Title == "" {
		ps.Title = c.paneTitles[id]
	}
	return programStatusSequenceST(ps), id, true
}

// programStateFor maps wideboi's pane status onto a Program Status
// Protocol state. Interrupted has no protocol counterpart; error is the
// closest: the work stopped without finishing.
func programStateFor(status protocol.PaneStatus) ansi.ProgramState {
	switch status {
	case protocol.StatusWorking:
		return ansi.ProgramStateWorking
	case protocol.StatusNeedsInput:
		return ansi.ProgramStateBlocked
	case protocol.StatusDone:
		return ansi.ProgramStateDone
	case protocol.StatusFailed, protocol.StatusInterrupted:
		return ansi.ProgramStateError
	default:
		return ansi.ProgramStateIdle
	}
}

// hostStatusClear removes every record on the host terminal. Built from
// the same encoder as a report so it shares the ST terminator.
var hostStatusClear = programStatusSequenceST(ansi.ProgramStatus{State: ansi.ProgramStateClear})

// programStatusSequenceST renders a report terminated with ST rather
// than BEL.
//
// x/ansi's SetProgramStatus ends its sequence with BEL. The Program
// Status Protocol allows either, and wideboi's own parser accepts both,
// but the protocol's examples and its OSC 7501 support reply use ST; a
// stray BEL would also ring a bell on terminals that offer no bell
// suppression. SetProgramStatus is still worth using: it sanitises and
// truncates title and message and base64-encodes them, which is exactly
// the escaping this output needs.
func programStatusSequenceST(s ansi.ProgramStatus) string {
	seq := ansi.SetProgramStatus(s)
	if seq == "" || !strings.HasSuffix(seq, "\x07") {
		return seq
	}
	return seq[:len(seq)-1] + "\x1b\\"
}
