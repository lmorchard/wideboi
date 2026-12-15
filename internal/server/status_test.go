package server

// White-box (package server, not server_test): these drive unexported
// server internals and build *Pane values with a fake Grid directly,
// which only this package can do. Same justification as
// pane_wedge_test.go.

import (
	"context"
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/lmorchard/wideboi/internal/layout"
	"github.com/lmorchard/wideboi/internal/protocol"

	"github.com/lmorchard/wideboi/internal/transport"
)

// TestPaneStatusStaleExplicitOverrideYieldsToScreen covers the one exception
// in issue #418: an override older than explicitStatusMaxAge loses to a screen
// that contradicts it, while a fresh override still wins outright.
func TestPaneStatusStaleExplicitOverrideYieldsToScreen(t *testing.T) {
	stale := explicitStatusMaxAge + time.Second
	tests := []struct {
		name     string
		explicit protocol.PaneStatus
		screen   protocol.PaneStatus
		age      time.Duration
		want     protocol.PaneStatus
	}{
		{
			name:     "fresh override beats a contradicting screen",
			explicit: protocol.StatusWorking,
			screen:   protocol.StatusNeedsInput,
			want:     protocol.StatusWorking,
		},
		{
			name:     "fresh override the screen agrees with",
			explicit: protocol.StatusNeedsInput,
			screen:   protocol.StatusNeedsInput,
			want:     protocol.StatusNeedsInput,
		},
		{
			name:     "stale input with no prompt reports the screen",
			explicit: protocol.StatusNeedsInput,
			screen:   protocol.StatusIdle,
			age:      stale,
			want:     protocol.StatusIdle,
		},
		{
			name:     "stale working with a blocking prompt reports needs_input",
			explicit: protocol.StatusWorking,
			screen:   protocol.StatusNeedsInput,
			age:      stale,
			want:     protocol.StatusNeedsInput,
		},
		{
			name:     "stale override the screen still supports stands",
			explicit: protocol.StatusNeedsInput,
			screen:   protocol.StatusNeedsInput,
			age:      stale,
			want:     protocol.StatusNeedsInput,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewCustomPane(1, newStatusGrid(tt.screen), 80, 24)
			p.SetExplicitStatus(tt.explicit)
			if tt.age > 0 {
				p.explicitStatusMu.Lock()
				p.explicitStatusAt = time.Now().Add(-tt.age)
				p.explicitStatusMu.Unlock()
			}
			if got := p.Status(); got != tt.want {
				t.Fatalf("status = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPaneStatusExitOutranksStaleOverride pins the ordering the issue keeps:
// a dead process is not asking anything, whatever the override says or how old
// it is.
func TestPaneStatusExitOutranksStaleOverride(t *testing.T) {
	p := NewCustomPane(1, newStatusGrid(protocol.StatusNeedsInput), 80, 24)
	p.SetExplicitStatus(protocol.StatusWorking)
	p.explicitStatusMu.Lock()
	p.explicitStatusAt = time.Now().Add(-time.Hour)
	p.explicitStatusMu.Unlock()

	p.markExited(0)
	if got := p.Status(); got != protocol.StatusDone {
		t.Fatalf("exit 0: status = %v, want done", got)
	}
	p.markExited(3)
	if got := p.Status(); got != protocol.StatusFailed {
		t.Fatalf("exit 3: status = %v, want failed", got)
	}
}

// TestClearExplicitStatusClearsAge keeps the timestamp from outliving the
// override it describes.
func TestClearExplicitStatusClearsAge(t *testing.T) {
	p := NewCustomPane(1, newStatusGrid(protocol.StatusIdle), 80, 24)
	p.SetExplicitStatus(protocol.StatusWorking)
	p.ClearExplicitStatus()

	p.explicitStatusMu.RLock()
	has, at := p.hasExplicitStatus, p.explicitStatusAt
	p.explicitStatusMu.RUnlock()
	if has || !at.IsZero() {
		t.Fatalf("after clear: hasExplicitStatus = %v, explicitStatusAt = %v; want false, zero", has, at)
	}
}

// statusGrid is a term.Grid that reports whatever status the test sets.
// Every other method is a cheap stub; these tests do not exercise them.
type statusGrid struct {
	status     atomic.Int32
	title      atomic.Pointer[string]
	cwd        atomic.Pointer[string]
	userVarsMu sync.Mutex
	userVars   map[string]string
	gen        atomic.Uint64
}

func newStatusGrid(st protocol.PaneStatus) *statusGrid {
	g := &statusGrid{}
	g.status.Store(int32(st))
	return g
}

func (g *statusGrid) set(st protocol.PaneStatus) { g.status.Store(int32(st)) }

func (g *statusGrid) setTitle(s string) { g.title.Store(&s) }

func (g *statusGrid) setCWD(cwd string) { g.cwd.Store(&cwd) }

func (g *statusGrid) setUserVar(k, v string) {
	g.userVarsMu.Lock()
	defer g.userVarsMu.Unlock()
	if g.userVars == nil {
		g.userVars = make(map[string]string)
	}
	if v == "" {
		delete(g.userVars, k)
	} else {
		g.userVars[k] = v
	}
}

// bump stands in for a write: anything that changes what a pane update
// would carry.
func (g *statusGrid) bump() { g.gen.Add(1) }

func (g *statusGrid) Generation() uint64 { return g.gen.Load() }
func (g *statusGrid) OutputGen() uint64  { return g.gen.Load() }

func (g *statusGrid) Title() string {
	if t := g.title.Load(); t != nil {
		return *t
	}
	return ""
}

func (g *statusGrid) CWD() string {
	if p := g.cwd.Load(); p != nil {
		return *p
	}
	return ""
}

func (g *statusGrid) UserVars() map[string]string {
	g.userVarsMu.Lock()
	defer g.userVarsMu.Unlock()
	if len(g.userVars) == 0 {
		return nil
	}
	out := make(map[string]string, len(g.userVars))
	for k, v := range g.userVars {
		out[k] = v
	}
	return out
}

func (g *statusGrid) Status() protocol.PaneStatus { return protocol.PaneStatus(g.status.Load()) }

func (g *statusGrid) Write(p []byte) (int, error)                      { return len(p), nil }
func (g *statusGrid) Read(p []byte) (int, error)                       { return 0, nil }
func (g *statusGrid) SendKey(uv.KeyEvent)                              {}
func (g *statusGrid) SendText(string)                                  {}
func (g *statusGrid) MouseTracking() bool                              { return false }
func (g *statusGrid) BracketedPaste() bool                             { return false }
func (g *statusGrid) OnBell(func())                                    {}
func (g *statusGrid) OnClipboard(func(string))                         {}
func (g *statusGrid) SendMouse(uv.MouseEvent)                          {}
func (g *statusGrid) CursorPosition() image.Point                      { return image.Point{} }
func (g *statusGrid) CursorVisible() bool                              { return false }
func (g *statusGrid) ScrollbackLen() int                               { return 0 }
func (g *statusGrid) HistoryRows() (int, []string)                     { return 0, nil }
func (g *statusGrid) ScrollOffset() int                                { return 0 }
func (g *statusGrid) SetScrollOffset(int)                              {}
func (g *statusGrid) Draw(uv.Screen, image.Rectangle)                  {}
func (g *statusGrid) DrawAt(uv.Screen, image.Rectangle, int)           {}
func (g *statusGrid) CellAt(x, y int) *uv.Cell                         { return nil }
func (g *statusGrid) CaptureText(bool, int) string                     { return "" }
func (g *statusGrid) DumpText(bool, int, int, int, bool) (string, int) { return "", 0 }
func (g *statusGrid) Size() (int, int)                                 { return 10, 10 }
func (g *statusGrid) Resize(cols, rows int)                            {}
func (g *statusGrid) Close() error                                     { return nil }

// serverWithStatuses builds a server holding one pane per entry, with
// pane IDs taken from the map keys.
func serverWithStatuses(t *testing.T, statuses map[int]protocol.PaneStatus) (*Server, map[int]*statusGrid) {
	t.Helper()
	s := &Server{
		strip:      layout.NewStrip(),
		panes:      make(map[int]*Pane),
		cols:       80,
		rows:       24,
		stopCh:     make(chan struct{}),
		transports: []transport.Transport{transport.NewInProcChannel(64)},
	}
	grids := make(map[int]*statusGrid, len(statuses))
	for id, st := range statuses {
		g := newStatusGrid(st)
		grids[id] = g
		s.panes[id] = &Pane{id: id, grid: g, cols: 40, rows: 22}
		s.strip.AddColumn(id, 40, 22, 0)
	}
	return s, grids
}

// PaneStatuses rides on MsgLayoutSnapshot, which is otherwise only sent
// for verbs, spawns and kills. Without a status-driven broadcast, a
// glyph change from OSC 133 sits invisible until the user happens to
// press a verb key -- which is exactly what happened when the handler
// was first fixed: unit tests green, nothing on the wire.
func TestStatusChangeTriggersALayoutBroadcast(t *testing.T) {
	s, grids := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	ctx := context.Background()

	// First call always reports a change: lastStatuses starts nil.
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Fatal("first call did not broadcast; it should establish the baseline")
	}
	// Nothing moved, so nothing should be sent.
	if s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("broadcast fired with no status change")
	}

	grids[1].set(protocol.StatusFailed)
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("broadcast did not fire after a status change")
	}
	if s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("broadcast fired twice for one status change")
	}
}

// An idle session must stay quiet: the frame ticker runs at 33ms, and a
// snapshot on every tick would be 30 full layout messages a second per
// client for no reason.
func TestUnchangedStatusesDoNotBroadcast(t *testing.T) {
	s, _ := serverWithStatuses(t, map[int]protocol.PaneStatus{
		1: protocol.StatusWorking,
		2: protocol.StatusIdle,
	})
	ctx := context.Background()
	s.broadcastLayoutIfStatusChanged(ctx) // baseline

	for i := 0; i < 20; i++ {
		if s.broadcastLayoutIfStatusChanged(ctx) {
			t.Fatalf("broadcast fired on tick %d with no status change", i)
		}
	}
}

// A status broadcast is edge-triggered: unlike the 33ms pane updates it
// does not repeat, so a dropped snapshot would leave the client stale
// until some later, unrelated status change. Marking the glyph set
// delivered before the send succeeds is what would cause that.
func TestUndeliveredStatusBroadcastIsRetried(t *testing.T) {
	s, grids := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	ctx := context.Background()

	// Drain nothing and fill the buffer, so SendServer's non-blocking
	// send fails for every attempt.
	tp := s.transports[0].(*transport.InProcChannel)
	for len(tp.ServerSend) < cap(tp.ServerSend) {
		tp.ServerSend <- struct{}{}
	}

	grids[1].set(protocol.StatusFailed)
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Fatal("no broadcast attempted after a status change")
	}

	// Undelivered, so the next tick must try again rather than treat
	// the change as sent.
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("status change was marked delivered despite every send failing")
	}

	// Once the client drains, the retry lands and the set goes clean.
	for len(tp.ServerSend) > 0 {
		<-tp.ServerSend
	}
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Fatal("expected the retry to fire")
	}
	if s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("kept broadcasting after a successful delivery")
	}
}

// Layout is client-local since #92. An older client can still send the
// reserved verb; it must change nothing -- above all not a column
// width, which is the no-shrink premise.
func TestReservedToggleVerbChangesNothing(t *testing.T) {
	s, _ := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle, 2: protocol.StatusIdle, 3: protocol.StatusIdle})
	ctx := context.Background()

	before := map[int]int{}
	for _, id := range s.strip.PaneIDs() {
		w, ok := s.strip.ColumnWidth(id)
		if !ok {
			t.Fatalf("no width for pane %d", id)
		}
		before[id] = w
	}
	focus := s.strip.FocusedPaneID()

	s.handleClientMsg(ctx, nil, protocol.MsgVerb{Verb: protocol.VerbToggleCards})

	// Nor may it broadcast: a snapshot is followed by a forced resend
	// of every pane to every client, so an old client's C-b c would
	// otherwise cost a full-session repaint for nothing.
	select {
	case msg := <-s.transports[0].(*transport.InProcChannel).ServerSend:
		t.Errorf("the reserved toggle verb sent %T to a client; it must send nothing", msg)
	default:
	}
	if got := s.strip.FocusedPaneID(); got != focus {
		t.Errorf("focus %d -> %d across the reserved toggle verb", focus, got)
	}
	for id, want := range before {
		got, ok := s.strip.ColumnWidth(id)
		if !ok || got != want {
			t.Errorf("pane %d width %d -> %d (ok=%v) across the reserved toggle verb; "+
				"presentation must not resize", id, want, got, ok)
		}
	}
}

// Titles ride the same change-detected broadcast as status glyphs:
// they are the other thing a card sliver renders, and they change on
// their own schedule (an agent harness rewrites its title mid-turn).
// A title change with no status change must still reach the client.
func TestTitleChangeTriggersALayoutBroadcast(t *testing.T) {
	s, grids := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	ctx := context.Background()

	s.broadcastLayoutIfStatusChanged(ctx) // baseline
	if s.broadcastLayoutIfStatusChanged(ctx) {
		t.Fatal("broadcast fired with nothing changed")
	}

	grids[1].setTitle("building")
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("a title change did not trigger a broadcast")
	}
	if s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("kept broadcasting after the title change was delivered")
	}
}

// The title has to survive the trip, not just trigger a send.
func TestPaneTitlesReachTheSnapshot(t *testing.T) {
	s, grids := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	grids[1].setTitle("◑ Pong reply")

	s.broadcastLayout(context.Background())

	tp := s.transports[0].(*transport.InProcChannel)
	var snap protocol.MsgLayoutSnapshot
	for len(tp.ServerSend) > 0 {
		if m, ok := (<-tp.ServerSend).(protocol.MsgLayoutSnapshot); ok {
			snap = m
		}
	}
	if got := snap.PaneTitles[1]; got != "◑ Pong reply" {
		t.Errorf("snapshot PaneTitles[1] = %q, want %q", got, "◑ Pong reply")
	}
}

// The snapshot counts attached clients -- what `wideboi ls` reports --
// and not connections that only asked a question, like ls itself.
func TestSnapshotCountsOnlyAttachedClients(t *testing.T) {
	s, _ := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	attached := s.transports[0]
	asker := transport.NewInProcChannel(64)
	s.transports = append(s.transports, asker)
	s.clientLocked(attached).attached = true
	s.clientLocked(asker)

	s.broadcastLayout(context.Background())

	var snap protocol.MsgLayoutSnapshot
	for len(asker.ServerSend) > 0 {
		if m, ok := (<-asker.ServerSend).(protocol.MsgLayoutSnapshot); ok {
			snap = m
		}
	}
	if snap.AttachedClients != 1 {
		t.Errorf("snapshot AttachedClients = %d, want 1 (the unattached asker must not count)", snap.AttachedClients)
	}
}

// A status query -- `wideboi status`, and `wideboi ls` probing every
// session -- is answered to the asker alone. Broadcasting it nudged
// every attached client into a layout and pane-update round (#300).
func TestStatusRequestAnswersOnlyTheAsker(t *testing.T) {
	s, _ := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	attached := s.transports[0].(*transport.InProcChannel)
	asker := transport.NewInProcChannel(64)
	s.transports = append(s.transports, asker)
	s.clientLocked(attached).attached = true
	s.clientLocked(asker)

	s.handleClientMsg(context.Background(), asker, protocol.MsgStatusRequest{})

	askerGotSnapshot := false
	for len(asker.ServerSend) > 0 {
		if _, ok := (<-asker.ServerSend).(protocol.MsgLayoutSnapshot); ok {
			askerGotSnapshot = true
		}
	}
	if !askerGotSnapshot {
		t.Error("the asker got no layout snapshot")
	}
	for len(attached.ServerSend) > 0 {
		if m := <-attached.ServerSend; m != nil {
			t.Errorf("an attached bystander was sent %T by someone else's status query", m)
		}
	}
}

// "Delivered" has to mean every attached client got it, not any one.
// A status or title broadcast is edge-triggered, so a client whose
// buffer was full when it fired never sees that change again -- the
// session goes inconsistent between clients and nothing retries.
func TestUndeliveredToOneOfTwoClientsIsRetried(t *testing.T) {
	s, grids := serverWithStatuses(t, map[int]protocol.PaneStatus{1: protocol.StatusIdle})
	ctx := context.Background()

	healthy := s.transports[0].(*transport.InProcChannel)
	wedged := transport.NewInProcChannel(4)
	s.transports = append(s.transports, wedged)
	for len(wedged.ServerSend) < cap(wedged.ServerSend) {
		wedged.ServerSend <- struct{}{}
	}

	grids[1].set(protocol.StatusFailed)
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Fatal("no broadcast attempted after a status change")
	}
	// The healthy client got it; the wedged one did not, so the
	// change is not done.
	for len(healthy.ServerSend) > 0 {
		<-healthy.ServerSend
	}
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("marked delivered while one attached client never received it")
	}

	// Once it drains, the retry lands and the set finally goes clean.
	for len(wedged.ServerSend) > 0 {
		<-wedged.ServerSend
	}
	if !s.broadcastLayoutIfStatusChanged(ctx) {
		t.Fatal("expected the retry to fire")
	}
	if s.broadcastLayoutIfStatusChanged(ctx) {
		t.Error("kept broadcasting after every client accepted")
	}
}
