package server

import (
	"context"
	"io"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// clientState aggregates all state tracked per connected transport.
type clientState struct {
	attached bool
	started  bool
	remote   bool
	// subscribed means this connection receives the event stream instead
	// of ordinary client broadcasts; see events.go.
	subscribed              bool
	size                    protocol.MsgResize
	peerPID                 uint32
	pendingPaneCreated      []int
	pendingCreationSnapshot bool

	paneGens            map[int]uint64
	paneFrames          map[int]protocol.MsgPaneUpdate
	paneUnderlyingGens  map[int]uint64
	paneOutputGens      map[int]uint64
	clientScrollOffsets map[int]int
	paneOffsets         map[int]int
	clientUnreadOutput  map[int]bool
	paneUnreads         map[int]bool
	clientScrollGens    map[int]uint64
	paneSbLens          map[int]int

	// followPane, followOffset and followSet are this client's last
	// follow report: the pane it focuses and that pane's scroll offset.
	// Used only while it has followers; see follow.go.
	followPane   int
	followOffset int
	followSet    bool
}

// newClientState constructs an initialized clientState with allocated maps.
func newClientState() *clientState {
	return &clientState{
		paneGens:            make(map[int]uint64),
		paneFrames:          make(map[int]protocol.MsgPaneUpdate),
		paneUnderlyingGens:  make(map[int]uint64),
		paneOutputGens:      make(map[int]uint64),
		clientScrollOffsets: make(map[int]int),
		paneOffsets:         make(map[int]int),
		clientUnreadOutput:  make(map[int]bool),
		paneUnreads:         make(map[int]bool),
		clientScrollGens:    make(map[int]uint64),
		paneSbLens:          make(map[int]int),
	}
}

// clientLocked returns the clientState for tp, creating it if it does not exist.
// Must be called with s.mu held.
func (s *Server) clientLocked(tp transport.Transport) *clientState {
	if s.clients == nil {
		s.clients = make(map[transport.Transport]*clientState)
	}
	cs := s.clients[tp]
	if cs == nil {
		cs = newClientState()
		s.clients[tp] = cs
	}
	return cs
}

// isAttachedLocked reports whether tp has sent MsgAttach or has client sizing.
func (s *Server) isAttachedLocked(tp transport.Transport) bool {
	if s.clients == nil || tp == nil {
		return false
	}
	cs := s.clients[tp]
	return cs != nil && (cs.attached || cs.size.Cols > 0)
}

// attachedCountLocked returns the number of currently attached clients.
func (s *Server) attachedCountLocked() int {
	count := 0
	for _, cs := range s.clients {
		if cs.attached {
			count++
		}
	}
	return count
}

func (s *Server) startTransportLoopLocked(ctx context.Context, tp transport.Transport) {
	if s.startedTransports == nil {
		s.startedTransports = make(map[transport.Transport]bool)
	}
	if s.startedTransports[tp] {
		return
	}
	s.startedTransports[tp] = true
	cs := s.clientLocked(tp)
	cs.started = true
	go s.handleClientConnLoop(ctx, tp)
}

// IsRemoteTransport reports whether tp is marked as a remote transport.
func (s *Server) IsRemoteTransport(tp transport.Transport) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remoteTransports != nil && s.remoteTransports[tp]
}

// SetRemoteTransport marks or unmarks tp as a remote transport.
func (s *Server) SetRemoteTransport(tp transport.Transport, remote bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteTransports == nil {
		s.remoteTransports = make(map[transport.Transport]bool)
	}
	if remote {
		s.remoteTransports[tp] = true
	} else {
		delete(s.remoteTransports, tp)
	}
	s.clientLocked(tp).remote = remote
}

// removeTransportLocked removes tp from the broadcast set and deletes its per-client state.
// It returns the follow-mode notices the caller must send once s.mu is
// released: a follower's leader hears its count drop, and a leader's
// followers hear that it left.
func (s *Server) removeTransportLocked(tp transport.Transport) []followMsg {
	s.removeEventSubscriberLocked(tp)
	followOut := s.dropFollowLocked(tp)
	out := make([]transport.Transport, 0, len(s.transports))
	for _, t := range s.transports {
		if t != tp {
			out = append(out, t)
		}
	}
	s.transports = out
	delete(s.clients, tp)
	delete(s.startedTransports, tp)
	for paneID, last := range s.lastInput {
		if last == tp {
			delete(s.lastInput, paneID)
		}
	}
	delete(s.remoteTransports, tp)
	s.forgetTrafficLocked(tp)
	if s.sizeOwner == tp {
		s.sizeOwner = nil
	}
	for paneID, ws := range s.waiters {
		filtered := ws[:0]
		for _, w := range ws {
			if w != tp {
				filtered = append(filtered, w)
			}
		}
		if len(filtered) == 0 {
			delete(s.waiters, paneID)
		} else {
			s.waiters[paneID] = filtered
		}
	}
	for paneID, ws := range s.outputWaiters {
		filtered := ws[:0]
		for _, w := range ws {
			if w.tp != tp {
				filtered = append(filtered, w)
			}
		}
		if len(filtered) == 0 {
			delete(s.outputWaiters, paneID)
		} else {
			s.outputWaiters[paneID] = filtered
		}
	}
	for paneID, ws := range s.statusWaiters {
		filtered := ws[:0]
		for _, w := range ws {
			if w.tp != tp {
				filtered = append(filtered, w)
			}
		}
		if len(filtered) == 0 {
			delete(s.statusWaiters, paneID)
		} else {
			s.statusWaiters[paneID] = filtered
		}
	}
	return followOut
}

// dropClient removes tp from the broadcast set and closes it. It reports
// whether tp was the owner, and clears ownership under the same lock.
func (s *Server) dropClient(ctx context.Context, tp transport.Transport) (wasOwner bool) {
	s.mu.Lock()
	attached := s.isAttachedLocked(tp)
	followOut := s.removeTransportLocked(tp)
	if tp == s.owner {
		s.owner = nil
		wasOwner = true
	}
	s.mu.Unlock()
	for _, fm := range followOut {
		if fm.tp != nil {
			fm.tp.SendServer(ctx, fm.msg)
		}
	}
	// Broadcast layout outside the lock to push the resized panes to remaining clients,
	// but only if the disconnected peer had attached (not a status query or probe).
	if attached {
		s.broadcastLayout(ctx)
	}
	// Close outside s.mu. Close can block, and
	// Issue #43 records holding s.mu across a
	// blocking call as the shape behind the server that
	// cannot be shut down. Close is not on the Transport
	// interface -- only the socket implementations have
	// it, InProcChannel does not -- so this is a type
	// assertion rather than a call. Without it every
	// detach leaked an fd and the socket's reader
	// goroutine on a server built to outlive its clients.
	if cl, ok := tp.(io.Closer); ok {
		_ = cl.Close()
	}
	return wasOwner
}
