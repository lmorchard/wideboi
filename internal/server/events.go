package server

import (
	"context"
	"slices"
	"sync/atomic"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// eventQueueSize bounds each subscriber's pending events. A publisher
// never waits on a slow reader: when the queue is full the oldest event
// is dropped and counted, and the subscriber's pump reports the count in
// an EventGap before the next event it delivers (#407).
const eventQueueSize = 1024

// eventSubscriber is one connection in event-stream mode.
type eventSubscriber struct {
	tp     transport.Transport
	cancel context.CancelFunc
	// panes limits delivery to these pane IDs; nil means every pane.
	panes   map[int]bool
	queue   chan protocol.MsgEvent
	dropped atomic.Int64
}

// accepts reports whether ev belongs to this subscriber. A gap event is
// not pane-scoped and always belongs.
func (sub *eventSubscriber) accepts(ev protocol.MsgEvent) bool {
	if ev.Type == protocol.EventGap || sub.panes == nil {
		return true
	}
	return sub.panes[ev.PaneID]
}

// enqueue never blocks the caller. A full queue loses its oldest event
// to make room, and the loss is counted for a later gap report.
func (sub *eventSubscriber) enqueue(ev protocol.MsgEvent) {
	if !sub.accepts(ev) {
		return
	}
	for {
		select {
		case sub.queue <- ev:
			return
		default:
		}
		select {
		case <-sub.queue:
			sub.dropped.Add(1)
		default:
		}
	}
}

// eventSinkLocked fans ev out to every current subscriber. eventsMu must
// be held.
func (s *Server) eventSinkLocked(ev protocol.MsgEvent) {
	for _, sub := range s.eventSubs {
		sub.enqueue(ev)
	}
}

// publishEvent delivers ev to every subscriber in its pane filter. It is
// safe from any goroutine, never takes s.mu, and never waits on a client.
func (s *Server) publishEvent(ev protocol.MsgEvent) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	s.eventSinkLocked(ev)
}

// publishPaneClosed announces that a pane left the session, after any
// exited event for the same pane.
func (s *Server) publishPaneClosed(id int) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	delete(s.eventExited, id)
	delete(s.eventCreated, id)
	s.eventSinkLocked(protocol.MsgEvent{Type: protocol.EventPaneClosed, PaneID: id})
}

// publishPaneCreatedIfUnknown announces a pane that left the session
// before any layout broadcast could report it -- a split that exits
// immediately. Without this a subscriber would see pane-closed for a pane
// it never saw created. A pane that existed when the stream started is
// not re-announced: that would be history, not an event.
func (s *Server) publishPaneCreatedIfUnknown(id int, title string) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if s.eventCreated[id] {
		return
	}
	if s.eventCreated == nil {
		s.eventCreated = make(map[int]bool)
	}
	s.eventCreated[id] = true
	s.eventSinkLocked(protocol.MsgEvent{Type: protocol.EventPaneCreated, PaneID: id, Title: title})
}

// publishExited announces a process exit once per pane. A kept pane's
// exit and the close that follows it are two different lifecycle steps;
// the close must not report the same exit again.
func (s *Server) publishExited(id, code int) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if s.eventExited == nil {
		s.eventExited = make(map[int]bool)
	}
	if s.eventExited[id] {
		return
	}
	s.eventExited[id] = true
	s.eventSinkLocked(protocol.MsgEvent{Type: protocol.EventExited, PaneID: id, ExitCode: code})
}

// publishLayoutEvents diffs the state a layout broadcast is about to
// send against the state it last sent, and emits pane-created, status and
// title events for the difference.
//
// The baseline is tracked here rather than reusing lastStatuses and
// lastTitles: those record what was delivered to clients and deliberately
// stay stale after a dropped send so the next tick retries. Event
// subscribers need the transition once, whether or not any client
// accepted the snapshot. Pane removal is not a diff here: pane-closed is
// emitted by the close path, after the exit it may have caused.
//
// statuses and titles must exclude the dashboard pane; the caller builds
// them under s.mu.
func (s *Server) publishLayoutEvents(statuses map[int]protocol.PaneStatus, titles map[int]string) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()

	// A bare Server (tests build one without NewServer) has no baseline
	// yet. Seed it from what exists now instead of reporting the whole
	// session as newly created.
	if s.eventPanes == nil {
		s.eventPanes = make(map[int]string, len(titles))
		if s.eventCreated == nil {
			s.eventCreated = make(map[int]bool, len(titles))
		}
		for id, title := range titles {
			s.eventPanes[id] = title
			s.eventCreated[id] = true
		}
		s.eventStatuses = make(map[int]protocol.PaneStatus, len(statuses))
		for id, st := range statuses {
			s.eventStatuses[id] = st
		}
		return
	}

	for _, id := range sortedIDs(titles) {
		if _, known := s.eventPanes[id]; !known {
			s.eventSinkLocked(protocol.MsgEvent{
				Type:   protocol.EventPaneCreated,
				PaneID: id,
				Title:  titles[id],
			})
			s.eventPanes[id] = titles[id]
			s.eventStatuses[id] = statuses[id]
			if s.eventCreated == nil {
				s.eventCreated = make(map[int]bool)
			}
			s.eventCreated[id] = true
			continue
		}
		if old := s.eventPanes[id]; old != titles[id] {
			s.eventSinkLocked(protocol.MsgEvent{
				Type:   protocol.EventTitle,
				PaneID: id,
				Title:  titles[id],
			})
			s.eventPanes[id] = titles[id]
		}
		if old, known := s.eventStatuses[id]; known && old != statuses[id] {
			s.eventSinkLocked(protocol.MsgEvent{
				Type:   protocol.EventStatus,
				PaneID: id,
				Status: statuses[id],
			})
			s.eventStatuses[id] = statuses[id]
		}
	}
	for id := range s.eventPanes {
		if _, present := titles[id]; !present {
			delete(s.eventPanes, id)
		}
	}
	for id := range s.eventStatuses {
		if _, present := statuses[id]; !present {
			delete(s.eventStatuses, id)
		}
	}
}

// sortedIDs returns m's keys in order, so a multi-pane change reaches a
// subscriber deterministically. Cross-pane order is best effort, not a
// guarantee; per-pane order is.
func sortedIDs[V any](m map[int]V) []int {
	ids := make([]int, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// handleSubscribe puts tp into event-stream mode. Events already queued
// for it as an ordinary transport are not replayed; this stream starts at
// subscription.
func (s *Server) handleSubscribe(ctx context.Context, tp transport.Transport, m protocol.MsgSubscribe) bool {
	sub := &eventSubscriber{
		tp:    tp,
		panes: paneFilter(m.Panes),
		queue: make(chan protocol.MsgEvent, eventQueueSize),
	}
	subCtx, cancel := context.WithCancel(ctx)
	sub.cancel = cancel

	// layoutSendMu orders the mode switch against a layout broadcast in
	// flight, so no snapshot is delivered after the subscription begins.
	s.layoutSendMu.Lock()
	s.mu.Lock()
	s.clientLocked(tp).subscribed = true
	s.mu.Unlock()

	s.eventsMu.Lock()
	if s.eventSubs == nil {
		s.eventSubs = make(map[transport.Transport]*eventSubscriber)
	}
	old := s.eventSubs[tp]
	s.eventSubs[tp] = sub
	s.eventsMu.Unlock()
	s.layoutSendMu.Unlock()

	if old != nil {
		old.cancel()
	}
	go s.runEventSubscriber(subCtx, sub)
	return false
}

// paneFilter turns a subscribe request's pane list into a lookup, or nil
// when the subscriber wants every pane.
func paneFilter(panes []int) map[int]bool {
	if len(panes) == 0 {
		return nil
	}
	out := make(map[int]bool, len(panes))
	for _, id := range panes {
		out[id] = true
	}
	return out
}

// runEventSubscriber drains one subscriber's queue to its transport. It
// reports a gap before the first event that survived a full queue.
func (s *Server) runEventSubscriber(ctx context.Context, sub *eventSubscriber) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-sub.queue:
			if n := sub.dropped.Swap(0); n > 0 {
				if !sub.tp.SendServer(ctx, protocol.MsgEvent{Type: protocol.EventGap, Dropped: int(n)}) {
					return
				}
			}
			if !sub.tp.SendServer(ctx, ev) {
				return
			}
		}
	}
}

// removeEventSubscriberLocked drops tp's subscription and stops its pump.
// s.mu must be held; eventsMu is a leaf lock taken after it.
func (s *Server) removeEventSubscriberLocked(tp transport.Transport) {
	s.eventsMu.Lock()
	sub := s.eventSubs[tp]
	delete(s.eventSubs, tp)
	s.eventsMu.Unlock()
	if sub != nil {
		sub.cancel()
	}
}

// broadcastTargetsLocked snapshots the transports that take ordinary
// client traffic. Event subscribers are excluded: they asked for events,
// not cell updates, and an unbounded cell feed would crowd their stream.
// s.mu must be held.
func (s *Server) broadcastTargetsLocked() []transport.Transport {
	out := make([]transport.Transport, 0, len(s.transports))
	for _, tp := range s.transports {
		if cs := s.clients[tp]; cs != nil && cs.subscribed {
			continue
		}
		out = append(out, tp)
	}
	return out
}
