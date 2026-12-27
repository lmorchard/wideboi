// Package protocol defines codec-neutral message types for communication
// between client and server across the transport boundary.
package protocol

import (
	"fmt"
	"image"
	"time"
)

type VerbType int

const (
	VerbFocusLeft VerbType = iota + 1
	VerbFocusRight
	VerbNewColumn
	VerbCycleWidth
	VerbKillPane
	VerbSmartJump
	// VerbToggleCards is reserved. Layout is client-local since #92, so
	// no client sends it and the server ignores it; the slot stays so
	// the verbs after it keep their wire values.
	VerbToggleCards
	VerbGrowWidth
	VerbShrinkWidth
	VerbMoveLeft
	VerbMoveRight
	VerbFocusLast
	VerbToggleStatus
	VerbClaimSize
	VerbTogglePin
	VerbPinPane
	VerbUnpinPane
	VerbToggleCollapse
	VerbCollapsePane
	VerbUncollapsePane
)

// PaneStatus represents the current state of a pane's process.
type PaneStatus int

const (
	StatusIdle PaneStatus = iota
	StatusWorking
	StatusNeedsInput
	StatusDone
	StatusFailed
	StatusInterrupted
)

var paneStatusNames = [...]string{
	StatusIdle:        "idle",
	StatusWorking:     "working",
	StatusNeedsInput:  "needs_input",
	StatusDone:        "done",
	StatusFailed:      "failed",
	StatusInterrupted: "interrupted",
}

// String returns the status's name, as status --json and the status
// table show it.
func (s PaneStatus) String() string {
	if s >= 0 && int(s) < len(paneStatusNames) {
		return paneStatusNames[s]
	}
	return "idle"
}

// MarshalText makes JSON carry the name rather than the enum's integer.
func (s PaneStatus) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText is MarshalText's inverse; an unknown name is an error.
func (s *PaneStatus) UnmarshalText(b []byte) error {
	for i, name := range paneStatusNames {
		if name == string(b) {
			*s = PaneStatus(i)
			return nil
		}
	}
	return fmt.Errorf("unknown pane status %q", b)
}

// Glyph returns a single-character representation of the status for display.
func (s PaneStatus) Glyph() string {
	switch s {
	case StatusWorking:
		return "»"
	case StatusNeedsInput:
		return "!"
	case StatusDone:
		return "✓"
	case StatusFailed:
		return "✗"
	case StatusInterrupted:
		return "?"
	default:
		return " "
	}
}

// ColumnData describes a column's logical width and height.
type ColumnData struct {
	PaneID    int  `json:"pane_id"`
	Width     int  `json:"width"`
	Height    int  `json:"height"`
	Pinned    bool `json:"pinned,omitempty"`
	Collapsed bool `json:"collapsed,omitempty"`
}

// CellData carries one cell's text content, width, and style across transport.
//
// Style is protocol.StyleData, not uv.Style: see wire.go for why an
// upstream style cannot cross this boundary.
type CellData struct {
	Content string
	Width   int
	Style   StyleData
	LinkID  uint32
}

// LineData represents a horizontal row indexed by terminal column. A wide
// glyph occupies its starting cell and a continuation cell at the next
// index; renderers must advance by one index, not by CellData.Width.
type LineData []CellData

// MsgPaneUpdate carries a pane's rendered cell buffer and cursor state.
type MsgPaneUpdate struct {
	PaneID        int
	Generation    uint64
	Cols          int
	Rows          int
	Lines         []LineData
	CursorX       int
	CursorY       int
	CursorVisible bool
	// MouseTracking is true while the pane's child has asked for mouse
	// events. It rides on the pane update rather than the layout
	// snapshot because it changes when the child writes bytes, and
	// writing bytes is what sends a pane update.
	MouseTracking bool
	ScrollOffset  int
	ScrollbackLen int
	UnreadOutput  bool
	Links         []string
	WrappedLines  []bool
}

// PaneRow replaces one complete row. Complete rows keep wide glyph
// continuation cells and all style fields together.
type PaneRow struct {
	Y       int
	Cells   LineData
	Wrapped bool
}

// MsgPanePatch changes a pane relative to an exact client baseline.
// Rows may be empty for cursor or mouse-mode-only changes.
type MsgPanePatch struct {
	PaneID         int
	Cols, Rows     int
	BaseGeneration uint64
	Generation     uint64
	// ShiftRows moves retained rows down when positive, up when negative.
	// ChangedRows supplies the edge replacement band after the shift.
	ShiftRows     int
	ChangedRows   []PaneRow
	CursorX       int
	CursorY       int
	CursorVisible bool
	MouseTracking bool
	ScrollOffset  int
	ScrollbackLen int
	UnreadOutput  bool
	Links         []string
}

// MsgPaneResync asks for a full snapshot after a missing or stale patch.
type MsgPaneResync struct{ PaneID int }

// MsgPaneNotification carries an alert/notification for a specific pane.
type MsgPaneNotification struct {
	PaneID  int
	Title   string
	Message string
}

// MsgPaneClipboard carries text a pane wrote to the clipboard with OSC 52.
type MsgPaneClipboard struct {
	PaneID int
	Title  string
	Text   string
}

// MsgShowClipboardRequest asks for the most recent pane clipboard write.
type MsgShowClipboardRequest struct{}

// MsgShowClipboardResponse returns the most recent pane clipboard write,
// or an error if no pane has made one.
type MsgShowClipboardResponse struct {
	PaneID    int    `json:"pane_id"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	UnixMilli int64  `json:"unix_milli"`
	Error     string `json:"error,omitempty"`
}

// PlacementKind says what a placement represents, which the renderer
// cannot infer from geometry: a card sliver and a pane clipped by the
// viewport edge are both a narrow Dst over a cropped Src, and Z does
// not separate them either -- ScrollStrategy emits Z=0 for everything.
//
// Without this the client would paint chrome over the visible edge of a
// legitimately clipped pane, which is exactly what smoke.py's
// case_partly_clipped_pane_keeps_full_width exists to prevent.
type PlacementKind int

const (
	// PlacementFull is a pane rendering its own content, whether or not
	// the viewport clips it. Clipping is not occlusion.
	PlacementFull PlacementKind = iota
	// PlacementSliver is an occluded card, drawn as chrome rather than
	// as a peek at its content.
	PlacementSliver
)

// PlacementData describes where a pane's content buffer is cropped from (Src)
// and where on the host screen surface it blits (Dst), plus layer depth Z.
type PlacementData struct {
	PaneID int
	Src    image.Rectangle
	Dst    image.Rectangle
	Frame  image.Rectangle
	Z      int
	Kind   PlacementKind
}

// MsgAttach is sent by the client upon connecting to report viewport geometry.
type MsgAttach struct {
	Cols int
	Rows int
}

// MsgVerb is sent by the client to request a layout navigation or action.
type MsgVerb struct {
	Verb   VerbType
	PaneID int
	// Widths is the claiming client's desired PTY width for each live pane.
	// Only VerbClaimSize uses it; omitted panes keep their current width.
	Widths map[int]int
}

// MsgSetPaneWidth applies an exact width only when sent by the size owner.
// Viewers edit their own viewport without changing session PTYs.
type MsgSetPaneWidth struct {
	PaneID int
	Width  int
}

// MouseKind identifies the kind of mouse event forwarded to a pane.
type MouseKind int

const (
	MousePress MouseKind = iota
	MouseRelease
	MouseMotion
	MouseWheel
)

// MsgMouse forwards a mouse event to a pane whose child has enabled
// mouse tracking. X and Y are pane-local cells, already translated from
// the screen by the client.
//
// Concrete fields rather than uv.MouseEvent: that is an interface, and
// interfaces cannot cross the wire (TestWireTypesCarryNoInterfaces).
type MsgMouse struct {
	PaneID int
	Kind   MouseKind
	X, Y   int
	Button int
	Mod    int
}

// MsgInput carries decoded key events or pasted text destined for a
// specific pane's PTY. Data wins when it is non-empty; otherwise Key is
// replayed into the pane's emulator.
//
// Key is protocol.KeyData, not uv.KeyEvent: see wire.go.
type MsgInput struct {
	PaneID int
	Key    KeyData
	Data   []byte
	Paste  bool
}

// MsgResize reports a change in host terminal window dimensions.
type MsgResize struct {
	Cols int
	Rows int
}

// MsgScroll requests a change in scrollback offset for a pane.
type MsgScroll struct {
	PaneID int
	Delta  int
	// SetAbsolute makes Offset the desired per-client view offset. Search
	// uses this because new output may pin a scrolled view between requests.
	SetAbsolute bool
	Offset      int
	// AnchorHistory adjusts an absolute offset for rows appended since
	// HistoryLen was copied. Search uses it to keep a match in view.
	AnchorHistory bool
	HistoryLen    int
}

// MsgHistoryRequest asks for the focused pane's current physical text rows.
type MsgHistoryRequest struct{ PaneID int }

// MsgHistorySnapshot is an atomic copy of scrollback followed by the screen.
type MsgHistorySnapshot struct {
	PaneID        int
	ScrollbackLen int
	Rows          []string
}

// MsgDetach tells the server this client is leaving and the session is
// not. The server hangs up on the sender; for the client that owns the
// session it also gives the ownership up, for good.
type MsgDetach struct{}

// MsgShutdown asks the server to end the session: hang up every pane,
// hang up on every client, and exit. The client hang-up is the
// acknowledgement, and it happens only after every pane has been hung
// up.
type MsgShutdown struct{}

// LayoutMode is which Strategy a client is presenting. It is per-client
// presentation, not session state, and does not cross the wire (#92):
// each client resolves its own from config and toggles it locally. The
// type lives here because both config and layout name it.
type LayoutMode int

const (
	// LayoutScroll is the horizontal strip: columns scroll out of view.
	LayoutScroll LayoutMode = iota
	// LayoutCards fans off-screen columns into overlapping cards.
	LayoutCards
)

// String is the mode's name as config spells it and the status line
// shows it (#91).
func (m LayoutMode) String() string {
	switch m {
	case LayoutScroll:
		return "scroll"
	case LayoutCards:
		return "cards"
	}
	return fmt.Sprintf("LayoutMode(%d)", int(m))
}

// MsgStatusRequest is sent by a client to request a MsgLayoutSnapshot without altering layout or panes.
type MsgStatusRequest struct{}

// MsgSubscribe switches the calling connection from request/response mode
// to an event stream. Panes, when non-empty, limits the stream to those
// pane IDs. An empty or nil filter subscribes to every pane.
type MsgSubscribe struct {
	Panes []int `json:"panes,omitempty"`
}

// EventType names one event in a subscription stream.
type EventType string

const (
	// EventPaneCreated is a pane that has appeared since the last event,
	// carrying its current title.
	EventPaneCreated EventType = "pane-created"
	// EventPaneClosed is a pane that has left the session.
	EventPaneClosed EventType = "pane-closed"
	// EventStatus is a status transition on an existing pane.
	EventStatus EventType = "status"
	// EventTitle is a title change on an existing pane.
	EventTitle EventType = "title"
	// EventExited reports a process exit and its exit code.
	EventExited EventType = "exited"
	// EventGap reports events dropped behind a slow subscriber. It is not
	// scoped to a pane.
	EventGap EventType = "gap"
)

// MsgEvent is one entry in a subscription stream. Which fields apply
// depends on Type: pane-created has Title, status has Status, title has
// Title, exited has ExitCode, gap has Dropped.
type MsgEvent struct {
	Type     EventType
	PaneID   int
	Title    string
	Status   PaneStatus
	ExitCode int
	Dropped  int
}

// MsgLayoutSnapshot broadcasts shared columns and statuses. Focus, placements,
// and layout mode belong to each client.
type MsgLayoutSnapshot struct {
	Columns      []ColumnData
	PaneStatuses map[int]PaneStatus
	// SessionCWD is the directory in which this session started. Pane CWDs
	// may change independently after a shell runs cd.
	SessionCWD string
	// PaneTitles is each pane's terminal title, for chrome that wants
	// to say what a pane is doing rather than show a sliver of it.
	PaneTitles map[int]string
	// AttachedClients is how many clients are attached to the session,
	// not counting connections that only query it, so `wideboi ls` can
	// tell a detached session from one in use.
	AttachedClients int
	// PaneActivities is the most urgent OSC 7501 record on each pane.
	PaneActivities map[int]PaneActivity
	// PaneScreenHashes is a digest of each pane's visible screen, so a
	// caller can make a send conditional on the screen it read. Snapshots
	// are only built when something changed, so the cost is per change,
	// not per frame tick.
	PaneScreenHashes map[int]string
}

// PaneActivity is the most urgent OSC 7501 program-status record on a
// pane. Title and Msg are decoded UTF-8, never the base64 wire form.
type PaneActivity struct {
	State       PaneStatus
	Kind        string
	App         string
	Title       string
	Msg         string
	Progress    int
	HasProgress bool
	Children    int
}

// MsgPaneCreated tells only the requesting client which pane its new-column
// verb created. That client can focus it when the next snapshot arrives.
type MsgPaneCreated struct {
	PaneID int
}

// MsgPaneClosed notifies the client that a pane's process died or was reaped.
type MsgPaneClosed struct {
	PaneID   int
	ExitCode int
}

// MsgPaneMetadata carries out-of-band pane metadata (CWD from OSC 7 and
// user variables from OSC 1337 SetUserVar).
type MsgPaneMetadata struct {
	PaneID   int               `json:"pane_id"`
	CWD      string            `json:"cwd"`
	UserVars map[string]string `json:"user_vars"`
	// Exited is true once a kept pane's process has exited (split --keep);
	// ExitCode is meaningful only then.
	Exited   bool `json:"exited"`
	ExitCode int  `json:"exit_code"`
}

// MsgFocusPane instructs the client to switch focus to a specific pane.
type MsgFocusPane struct {
	PaneID int `json:"pane_id"`
}

// MsgTrafficRequest asks the server for a MsgTrafficStats reply, sent only
// to the requester (#179). It changes nothing.
type MsgTrafficRequest struct{}

// TimingStat accumulates wall-clock durations for one measured step.
type TimingStat struct {
	Count      uint64 `json:"count"`
	TotalNanos uint64 `json:"total_nanos"`
	MaxNanos   uint64 `json:"max_nanos"`
}

// Add records one duration.
func (t *TimingStat) Add(d time.Duration) {
	n := uint64(max(d, 0))
	t.Count++
	t.TotalNanos += n
	t.MaxNanos = max(t.MaxNanos, n)
}

// Merge folds o into t.
func (t *TimingStat) Merge(o TimingStat) {
	t.Count += o.Count
	t.TotalNanos += o.TotalNanos
	t.MaxNanos = max(t.MaxNanos, o.MaxNanos)
}

// ClientTraffic is one attached client's traffic since it attached.
// Counts only: nothing here says what a pane contained.
type ClientTraffic struct {
	ClientID        int    `json:"client_id"`
	Transport       string `json:"transport"` // "socket", "websocket", "inproc"
	ConnectedMillis int64  `json:"connected_millis"`
	// Pane deliveries the client accepted, by kind. ChangedRows sums
	// the rows carried by row and shift patches.
	FullUpdates  uint64 `json:"full_updates"`
	RowPatches   uint64 `json:"row_patches"`
	ShiftPatches uint64 `json:"shift_patches"`
	ChangedRows  uint64 `json:"changed_rows"`
	// ResyncRequests counts MsgPaneResync received; each is answered by
	// a full update, also counted above. SendFailures counts pane
	// deliveries the transport refused.
	ResyncRequests uint64 `json:"resync_requests"`
	SendFailures   uint64 `json:"send_failures"`
	// Byte counts come from the transport: PayloadBytes is protobuf
	// envelopes of every message, PanePayloadBytes those of pane
	// updates and patches, WireBytes what was written to the net.Conn.
	Messages         uint64     `json:"messages"`
	PayloadBytes     uint64     `json:"payload_bytes"`
	PanePayloadBytes uint64     `json:"pane_payload_bytes"`
	WireBytes        uint64     `json:"wire_bytes"`
	Encode           TimingStat `json:"encode"`
}

// Merge sums o's counters into c. ClientID, Transport and
// ConnectedMillis describe one client and are left alone.
func (c *ClientTraffic) Merge(o ClientTraffic) {
	c.FullUpdates += o.FullUpdates
	c.RowPatches += o.RowPatches
	c.ShiftPatches += o.ShiftPatches
	c.ChangedRows += o.ChangedRows
	c.ResyncRequests += o.ResyncRequests
	c.SendFailures += o.SendFailures
	c.Messages += o.Messages
	c.PayloadBytes += o.PayloadBytes
	c.PanePayloadBytes += o.PanePayloadBytes
	c.WireBytes += o.WireBytes
	c.Encode.Merge(o.Encode)
}

// MsgTrafficStats answers MsgTrafficRequest. Clients are the attached
// connections, in attach order; Departed sums attached clients that have
// since left. Render and BuildPatch are zero unless TimingEnabled.
type MsgTrafficStats struct {
	UptimeMillis  int64           `json:"uptime_millis"`
	TimingEnabled bool            `json:"timing_enabled"`
	Clients       []ClientTraffic `json:"clients"`
	Departed      ClientTraffic   `json:"departed"`
	Render        TimingStat      `json:"render"`
	BuildPatch    TimingStat      `json:"build_patch"`
}

// MsgSplitRequest asks the server to create a new pane and column.
type MsgSplitRequest struct {
	Command     string `json:"command"`
	Cwd         string `json:"cwd"`
	AfterPaneID int    `json:"after_pane_id"`
	// Keep retains the pane, screen and exit code intact, after its
	// process exits, until it is closed.
	Keep bool `json:"keep"`
	// Label names the pane (its custom title) so headless callers can
	// address it by name instead of carrying the ID split prints.
	Label string `json:"label,omitempty"`
}

// MsgSplitResponse returns the ID of the created pane or an error.
type MsgSplitResponse struct {
	PaneID int    `json:"pane_id"`
	Error  string `json:"error,omitempty"`
}

// MsgSendInputRequest delivers input data to a specific pane.
type MsgSendInputRequest struct {
	PaneID int    `json:"pane_id"`
	Data   []byte `json:"data"`
	// ExpectScreenHash refuses the send unless the pane's current screen
	// hash matches. The caller formed its keys against that exact screen.
	ExpectScreenHash string `json:"expect_screen_hash,omitempty"`
}

// MsgSendInputResponse acknowledges MsgSendInputRequest or reports an error.
type MsgSendInputResponse struct {
	PaneID int    `json:"pane_id"`
	Error  string `json:"error,omitempty"`
	// ScreenHash is the pane's screen hash when the server answered.
	ScreenHash string `json:"screen_hash,omitempty"`
	// Changed reports whether the screen moved during the send's settle
	// window. It is only settled when the request carried an expected
	// hash; otherwise it compares immediately and says little.
	Changed bool `json:"changed,omitempty"`
	// Tail carries the last lines of the pane on a hash mismatch, so the
	// caller can re-read and decide again.
	Tail string `json:"tail,omitempty"`
}

// MsgCaptureRequest requests terminal text output from a specific pane.
type MsgCaptureRequest struct {
	PaneID     int  `json:"pane_id"`
	Scrollback bool `json:"scrollback"`
	Lines      int  `json:"lines"`
}

// MsgCaptureResponse returns the captured text or an error.
type MsgCaptureResponse struct {
	PaneID int    `json:"pane_id"`
	Text   string `json:"text"`
	Error  string `json:"error,omitempty"`
}

// MsgClosePaneRequest asks the server to close a specific pane.
type MsgClosePaneRequest struct {
	PaneID int `json:"pane_id"`
}

// MsgClosePaneResponse acknowledges MsgClosePaneRequest or reports an error.
type MsgClosePaneResponse struct {
	PaneID int    `json:"pane_id"`
	Error  string `json:"error,omitempty"`
}

// MsgRenamePaneRequest asks the server to set or clear a custom pane title.
type MsgRenamePaneRequest struct {
	PaneID int    `json:"pane_id"`
	Title  string `json:"title,omitempty"`
	Clear  bool   `json:"clear,omitempty"`
}

// MsgRenamePaneResponse acknowledges MsgRenamePaneRequest or reports an error.
type MsgRenamePaneResponse struct {
	PaneID int    `json:"pane_id"`
	Error  string `json:"error,omitempty"`
}

// MsgDumpPaneRequest requests terminal text output from a specific pane with pagination and formatting.
type MsgDumpPaneRequest struct {
	PaneID     int  `json:"pane_id"`
	Scrollback bool `json:"scrollback"`
	Offset     int  `json:"offset"`
	Limit      int  `json:"limit"`
	TailLines  int  `json:"tail_lines"`
	ANSI       bool `json:"ansi"`
	CountOnly  bool `json:"count_only"`
}

// MsgDumpPaneResponse returns the dumped text or an error, along with line counts.
type MsgDumpPaneResponse struct {
	PaneID     int    `json:"pane_id"`
	Text       string `json:"text"`
	Error      string `json:"error,omitempty"`
	TotalLines int    `json:"total_lines"`
	Offset     int    `json:"offset"`
	Lines      int    `json:"lines"`
	// ScreenHash is a digest of the visible screen at the moment of the
	// read, so a caller can make a later send conditional on it.
	ScreenHash string `json:"screen_hash,omitempty"`
}

// MsgPipePaneRequest requests a raw PTY byte stream tap of a pane.
type MsgPipePaneRequest struct {
	PaneID int `json:"pane_id"`
}

// MsgPipePaneResponse carries raw PTY chunks, closure status, or errors from a tap.
type MsgPipePaneResponse struct {
	PaneID int    `json:"pane_id"`
	Data   []byte `json:"data,omitempty"`
	Closed bool   `json:"closed,omitempty"`
	Error  string `json:"error,omitempty"`
}

// MsgMovePaneRequest asks the server to move a pane into another
// session, which is addressed by name. AfterPaneID places it after that
// pane in the target; zero means the end of the strip.
type MsgMovePaneRequest struct {
	PaneID        int    `json:"pane_id"`
	TargetSession string `json:"target_session"`
	AfterPaneID   int    `json:"after_pane_id,omitempty"`
}

// MsgMovePaneResponse reports the pane's new id in the target session, or
// why the move did not happen. A failure means the pane is still here.
type MsgMovePaneResponse struct {
	PaneID       int    `json:"pane_id"`
	TargetPaneID int    `json:"target_pane_id,omitempty"`
	Error        string `json:"error,omitempty"`
}

// FollowFirstActive is the LeaderID that asks the server to follow the
// first attached client other than the requester, for `attach --follow`
// with no id. It is distinct from 0, which stops following.
const FollowFirstActive = -1

// MsgFollow asks the server to mirror another client's focus and scroll.
// LeaderID 0 stops following; FollowFirstActive asks for the first
// attached client other than the requester (#329).
type MsgFollow struct {
	LeaderID int `json:"leader_id,omitempty"`
}

// MsgFollowState tells a follower which client it mirrors. LeaderID 0
// means it is not following. LeaderPane is the leader's last reported
// focused pane, or 0 when unknown. Error explains why a request did not
// start a follow.
type MsgFollowState struct {
	LeaderID   int    `json:"leader_id,omitempty"`
	LeaderPane int    `json:"leader_pane,omitempty"`
	Error      string `json:"error,omitempty"`
}

// MsgFollowInfo tells a client how many clients follow it. A client
// reports its focus and scroll only while this is above zero, so a
// session with no followers carries no follow traffic.
type MsgFollowInfo struct {
	Followers int `json:"followers"`
}

// MsgFollowReport carries a leader's focused pane and that pane's scroll
// offset to its followers. ScrollSet separates offset 0 from "no offset
// to report".
type MsgFollowReport struct {
	PaneID       int  `json:"pane_id"`
	ScrollOffset int  `json:"scroll_offset,omitempty"`
	ScrollSet    bool `json:"scroll_set,omitempty"`
}

// MsgSetPaneStatusRequest asks the server to set or clear an explicit status override on a pane.
type MsgSetPaneStatusRequest struct {
	PaneID int        `json:"pane_id"`
	Status PaneStatus `json:"status"`
	Clear  bool       `json:"clear,omitempty"`
}

// MsgSetPaneStatusResponse acknowledges MsgSetPaneStatusRequest or reports an error.
type MsgSetPaneStatusResponse struct {
	PaneID int    `json:"pane_id"`
	Error  string `json:"error,omitempty"`
}

// MsgWaitOutputRequest asks the server to block until matching output appears in a pane.
type MsgWaitOutputRequest struct {
	PaneID int    `json:"pane_id"`
	Match  string `json:"match,omitempty"`
	Regex  string `json:"regex,omitempty"`
	Lines  int    `json:"lines,omitempty"`
}

// MsgWaitOutputResponse returns the matched line or an error.
type MsgWaitOutputResponse struct {
	PaneID      int    `json:"pane_id"`
	MatchedLine string `json:"matched_line,omitempty"`
	Error       string `json:"error,omitempty"`
}

// MsgWaitStatusRequest asks the server to block until a pane transitions to one of the target statuses.
type MsgWaitStatusRequest struct {
	PaneID int          `json:"pane_id"`
	Until  []PaneStatus `json:"until"`
}

// MsgWaitStatusResponse returns the achieved status or an error.
type MsgWaitStatusResponse struct {
	PaneID int        `json:"pane_id"`
	Status PaneStatus `json:"status"`
	Error  string     `json:"error,omitempty"`
}

// MsgWaitRequest asks to be told when a pane's process exits. The server
// answers once, with MsgWaitResponse, when that happens.
type MsgWaitRequest struct {
	PaneID int `json:"pane_id"`
}

// MsgWaitResponse carries the exit code of the pane's process (128+signal
// for a signal death), or an error if it cannot be known.
type MsgWaitResponse struct {
	PaneID   int    `json:"pane_id"`
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

type MsgUpgradeRequest struct {
	BinPath string `json:"bin_path"`
}

type MsgUpgradeResponse struct {
	Error string `json:"error,omitempty"`
}

// MacroStep defines a single text or key event in an input macro.
type MacroStep struct {
	Text  string `json:"text,omitempty" toml:"text,omitempty"`
	Key   string `json:"key,omitempty" toml:"key,omitempty"`
	Code  string `json:"code,omitempty" toml:"code,omitempty"`
	Ctrl  bool   `json:"ctrl,omitempty" toml:"ctrl,omitempty"`
	Alt   bool   `json:"alt,omitempty" toml:"alt,omitempty"`
	Shift bool   `json:"shift,omitempty" toml:"shift,omitempty"`
}

// Macro represents a named sequence of input steps.
type Macro struct {
	Name  string      `json:"name" toml:"name"`
	Steps []MacroStep `json:"steps" toml:"steps"`
}

// MsgMacrosSnapshot is sent by the server to inform clients of available macros.
type MsgMacrosSnapshot struct {
	Macros []Macro `json:"macros"`
}

// MsgSaveMacros is sent by a client to update and persist macro configurations.
type MsgSaveMacros struct {
	Macros []Macro `json:"macros"`
}

// WebServerAction specifies the desired action in MsgWebServerControlRequest.
type WebServerAction int

const (
	WebServerActionUnspecified WebServerAction = 0
	WebServerActionStatus      WebServerAction = 1
	WebServerActionStart       WebServerAction = 2
	WebServerActionStop        WebServerAction = 3
)

// MsgWebServerControlRequest controls or queries the session's web server.
type MsgWebServerControlRequest struct {
	Action      WebServerAction `json:"action"`
	Addr        string          `json:"addr,omitempty"`
	Token       string          `json:"token,omitempty"`
	RotateToken bool            `json:"rotate_token,omitempty"`
	DisableTLS  bool            `json:"disable_tls,omitempty"`
	EnableTLS   bool            `json:"enable_tls,omitempty"`
}

// MsgWebServerControlResponse reports the web server's state after a query or control action.
type MsgWebServerControlResponse struct {
	Running    bool   `json:"running"`
	Addr       string `json:"addr,omitempty"`
	URL        string `json:"url,omitempty"`
	TLSEnabled bool   `json:"tls_enabled"`
	Token      string `json:"token,omitempty"`
	Error      string `json:"error,omitempty"`
	Warning    string `json:"warning,omitempty"`
}

// KeyBinding describes a control-mode binding shipped from server to client.
type KeyBinding struct {
	ActionName  string   `json:"action_name"`
	Key         string   `json:"key"`
	Aliases     []string `json:"aliases,omitempty"`
	Action      int      `json:"action"`
	Verb        VerbType `json:"verb,omitempty"`
	Scroll      int      `json:"scroll,omitempty"`
	Pan         int      `json:"pan,omitempty"`
	Column      int      `json:"column,omitempty"`
	BarGroup    string   `json:"bar_group,omitempty"`
	Long        string   `json:"long,omitempty"`
	HelpGroup   string   `json:"help_group,omitempty"`
	HelpKey     string   `json:"help_key,omitempty"`
	NeedsDetach bool     `json:"needs_detach,omitempty"`
	Essential   bool     `json:"essential,omitempty"`
	NoRepeat    bool     `json:"no_repeat,omitempty"`
}

// MsgConfigSnapshot is sent by the server to inform clients of server configuration
// including key bindings and column width presets/limits.
type MsgConfigSnapshot struct {
	WidthPresets   []int        `json:"width_presets,omitempty"`
	MinColumnWidth int          `json:"min_column_width,omitempty"`
	MaxColumnWidth int          `json:"max_column_width,omitempty"`
	Bindings       []KeyBinding `json:"bindings,omitempty"`
}
