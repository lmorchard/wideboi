package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// waitForSubscription waits until tp has been registered as an event
// subscriber.
func waitForSubscription(t *testing.T, s *Server, tp transport.Transport) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.eventsMu.Lock()
		_, ok := s.eventSubs[tp]
		s.eventsMu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for event subscription")
		}
		time.Sleep(time.Millisecond)
	}
}

// nextEvent reads one event from a subscriber, asserting that no ordinary
// client traffic reached it.
func nextEvent(t *testing.T, ch <-chan transport.ServerMessage, timeout time.Duration) protocol.MsgEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				t.Fatal("subscriber channel closed while waiting for an event")
			}
			ev, ok := msg.(protocol.MsgEvent)
			if !ok {
				t.Fatalf("subscriber received ordinary client traffic %T", msg)
			}
			return ev
		case <-deadline:
			t.Fatal("timed out waiting for event")
		}
	}
}

// TestEventsFollowPaneLifecycle is the two-shell acceptance path: a
// subscriber opens the stream, another connection spawns a kept pane, sets
// its status, lets it exit with code 3, and closes it. The subscriber must
// see pane-created, status, exited with that code, and pane-closed, in
// per-pane order, without knowing the pane ID in advance.
func TestEventsFollowPaneLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := NewServer(nil, "/bin/sh", t.TempDir())
	s.nextPaneID = 1
	// A second, idle pane keeps the session alive when the test pane
	// closes, so the close event is not raced by session shutdown.
	s.panes[1] = &Pane{id: 1, grid: newStatusGrid(protocol.StatusIdle), cols: 40, rows: 20, closed: make(chan struct{})}
	s.strip.AddColumn(1, 40, 20, 0)
	s.broadcastLayout(ctx)

	sub := transport.NewInProcChannel(256)
	s.AddClientForTest(ctx, sub)
	if !sub.SendClient(ctx, protocol.MsgSubscribe{}) {
		t.Fatal("sending subscribe request")
	}
	waitForSubscription(t, s, sub)

	marker := filepath.Join(t.TempDir(), "exit")
	command := fmt.Sprintf("while [ ! -f %q ]; do sleep 0.02; done; exit 3", marker)
	s.mu.Lock()
	p, err := s.spawnPaneWithSpecLocked(StartupPane{Command: command, Keep: true}, 0)
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("spawnPaneWithSpecLocked: %v", err)
	}
	id := p.ID()
	p.SetCustomTitle("tests")
	s.broadcastLayout(ctx)

	created := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if created.Type != protocol.EventPaneCreated || created.PaneID != id || created.Title != "tests" {
		t.Fatalf("first event = %+v, want pane-created pane %d titled tests", created, id)
	}

	ctl := transport.NewInProcChannel(16)
	s.AddClientForTest(ctx, ctl)
	if !ctl.SendClient(ctx, protocol.MsgRenamePaneRequest{PaneID: id, Title: "build"}) {
		t.Fatal("sending rename-pane request")
	}

	retitled := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if retitled.Type != protocol.EventTitle || retitled.PaneID != id || retitled.Title != "build" {
		t.Fatalf("second event = %+v, want title build on pane %d", retitled, id)
	}

	if !ctl.SendClient(ctx, protocol.MsgSetPaneStatusRequest{PaneID: id, Status: protocol.StatusWorking}) {
		t.Fatal("sending set-pane-status request")
	}

	working := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if working.Type != protocol.EventStatus || working.PaneID != id || working.Status != protocol.StatusWorking {
		t.Fatalf("third event = %+v, want status working on pane %d", working, id)
	}

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatalf("writing exit marker: %v", err)
	}

	failed := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if failed.Type != protocol.EventStatus || failed.PaneID != id || failed.Status != protocol.StatusFailed {
		t.Fatalf("fourth event = %+v, want status failed on pane %d", failed, id)
	}
	exited := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if exited.Type != protocol.EventExited || exited.PaneID != id || exited.ExitCode != 3 {
		t.Fatalf("fifth event = %+v, want exited 3 on pane %d", exited, id)
	}

	if !ctl.SendClient(ctx, protocol.MsgClosePaneRequest{PaneID: id}) {
		t.Fatal("sending close request")
	}
	closed := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if closed.Type != protocol.EventPaneClosed || closed.PaneID != id {
		t.Fatalf("sixth event = %+v, want pane-closed on pane %d", closed, id)
	}
}

// TestEventPaneCreatedSurvivesAnImmediateExit covers a pane that dies
// before any layout broadcast can report it: the stream must still open
// its life with pane-created, not with pane-closed for a pane the
// subscriber never saw.
func TestEventPaneCreatedSurvivesAnImmediateExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := NewServer(nil, "/bin/sh", t.TempDir())
	s.nextPaneID = 1
	s.panes[1] = &Pane{id: 1, grid: newStatusGrid(protocol.StatusIdle), cols: 40, rows: 20, closed: make(chan struct{})}
	s.strip.AddColumn(1, 40, 20, 0)
	s.broadcastLayout(ctx)

	sub := transport.NewInProcChannel(64)
	s.AddClientForTest(ctx, sub)
	if !sub.SendClient(ctx, protocol.MsgSubscribe{}) {
		t.Fatal("sending subscribe request")
	}
	waitForSubscription(t, s, sub)

	s.mu.Lock()
	p, err := s.spawnPaneWithSpecLocked(StartupPane{Command: "exit 0"}, 0)
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("spawnPaneWithSpecLocked: %v", err)
	}
	id := p.ID()

	created := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if created.Type != protocol.EventPaneCreated || created.PaneID != id {
		t.Fatalf("first event = %+v, want pane-created for pane %d", created, id)
	}
	exited := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if exited.Type != protocol.EventExited || exited.PaneID != id || exited.ExitCode != 0 {
		t.Fatalf("second event = %+v, want exited 0 for pane %d", exited, id)
	}
	closed := nextEvent(t, sub.ServerSendChan(), 5*time.Second)
	if closed.Type != protocol.EventPaneClosed || closed.PaneID != id {
		t.Fatalf("third event = %+v, want pane-closed for pane %d", closed, id)
	}
}

// TestEventSubscriptionFiltersPanes checks the optional pane filter on
// MsgSubscribe.
func TestEventSubscriptionFiltersPanes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := NewServer(nil, "/bin/sh", t.TempDir())
	sub := transport.NewInProcChannel(16)
	s.AddClientForTest(ctx, sub)
	if !sub.SendClient(ctx, protocol.MsgSubscribe{Panes: []int{7}}) {
		t.Fatal("sending filtered subscribe request")
	}
	waitForSubscription(t, s, sub)

	s.publishEvent(protocol.MsgEvent{Type: protocol.EventStatus, PaneID: 6, Status: protocol.StatusWorking})
	s.publishEvent(protocol.MsgEvent{Type: protocol.EventStatus, PaneID: 7, Status: protocol.StatusDone})

	ev := nextEvent(t, sub.ServerSendChan(), 2*time.Second)
	if ev.PaneID != 7 || ev.Type != protocol.EventStatus || ev.Status != protocol.StatusDone {
		t.Fatalf("filtered subscriber got %+v, want status for pane 7", ev)
	}
}

// blockingEventTransport stalls the first event it is asked to send, as a
// subscriber that stopped reading does, and can later be released.
type blockingEventTransport struct {
	*transport.InProcChannel
	release chan struct{}
	blocked chan struct{}
}

func newBlockingEventTransport() *blockingEventTransport {
	return &blockingEventTransport{
		InProcChannel: transport.NewInProcChannel(256),
		release:       make(chan struct{}),
		blocked:       make(chan struct{}, 1),
	}
}

func (b *blockingEventTransport) SendServer(ctx context.Context, msg transport.ServerMessage) bool {
	if _, ok := msg.(protocol.MsgEvent); ok {
		select {
		case b.blocked <- struct{}{}:
		default:
		}
		select {
		case <-b.release:
		case <-ctx.Done():
			return false
		}
	}
	// InProcChannel.SendServer drops on a full buffer; a real socket
	// blocks instead, and that is the shape this test must exercise.
	select {
	case b.ServerSend <- msg:
		return true
	case <-ctx.Done():
		return false
	}
}

// TestEventBackpressureDropsOldestAndReportsGap fills a stalled
// subscriber's queue past its bound. The publish path must not block, the
// queue must stay capped at eventQueueSize, and every event must be
// delivered or accounted for in a gap report.
func TestEventBackpressureDropsOldestAndReportsGap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := NewServer(nil, "/bin/sh", t.TempDir())
	sub := newBlockingEventTransport()
	s.AddClientForTest(ctx, sub)
	if !sub.SendClient(ctx, protocol.MsgSubscribe{}) {
		t.Fatal("sending subscribe request")
	}
	waitForSubscription(t, s, sub)

	const total = eventQueueSize + 2048
	published := make(chan struct{})
	go func() {
		defer close(published)
		for range total {
			s.publishEvent(protocol.MsgEvent{
				Type:   protocol.EventStatus,
				PaneID: 1,
				Status: protocol.StatusWorking,
			})
		}
	}()

	select {
	case <-sub.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber pump never started delivering")
	}
	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("publishing blocked on a stalled subscriber")
	}

	s.eventsMu.Lock()
	hub := s.eventSubs[sub]
	s.eventsMu.Unlock()
	if hub == nil {
		t.Fatal("subscriber is not registered")
	}
	if got := cap(hub.queue); got != eventQueueSize {
		t.Fatalf("subscriber queue capacity = %d, want %d", got, eventQueueSize)
	}
	if got := len(hub.queue); got > eventQueueSize {
		t.Fatalf("subscriber queue holds %d events, over its %d cap", got, eventQueueSize)
	}

	close(sub.release)

	delivered, dropped, gaps := 0, 0, 0
	deadline := time.After(10 * time.Second)
	for delivered+dropped < total {
		select {
		case msg := <-sub.ServerSendChan():
			ev, ok := msg.(protocol.MsgEvent)
			if !ok {
				t.Fatalf("subscriber received ordinary client traffic %T", msg)
			}
			if ev.Type == protocol.EventGap {
				if ev.Dropped <= 0 {
					t.Fatalf("gap event reports %d dropped", ev.Dropped)
				}
				gaps++
				dropped += ev.Dropped
				continue
			}
			delivered++
		case <-deadline:
			t.Fatalf("after release delivered %d and reported %d dropped, want %d total", delivered, dropped, total)
		}
	}
	if delivered+dropped != total {
		t.Fatalf("delivered %d + dropped %d = %d, want %d", delivered, dropped, delivered+dropped, total)
	}
	if gaps == 0 {
		t.Fatal("no gap event reported events dropped behind the stalled subscriber")
	}

	cancel()
	s.mu.Lock()
	_ = s.removeTransportLocked(sub)
	s.mu.Unlock()
}
