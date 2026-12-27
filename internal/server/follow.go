package server

import (
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// Follow mode (#329) mirrors one client's focus and scroll onto others.
// The server keeps placements client-local: all it stores is which
// transport follows which, plus each leader's last reported pane and
// offset. A leader does not report at all until it has a follower, so a
// session nobody follows carries no follow traffic.
//
// A follow is one-directional and one-level: the server never forwards a
// follower's focus, so a chain of followers cannot form. Manual
// navigation on the follower sends MsgFollow{LeaderID: 0}, and a leader
// that detaches clears its followers with an explanation.

// followMsg is one server message to send after s.mu is released.
type followMsg struct {
	tp  transport.Transport
	msg transport.ServerMessage
}

// followLocked returns tp's leader and its followers, allocating both
// maps on first use. s.mu held.
func (s *Server) followLocked(tp transport.Transport) (leader transport.Transport, followers map[transport.Transport]struct{}) {
	if s.follows == nil {
		s.follows = make(map[transport.Transport]transport.Transport)
	}
	if s.followers == nil {
		s.followers = make(map[transport.Transport]map[transport.Transport]struct{})
	}
	return s.follows[tp], s.followers[tp]
}

// followClientIDLocked returns the reported client id of tp, or 0 for a
// connection that never attached. s.mu held.
func (s *Server) followClientIDLocked(tp transport.Transport) int {
	if tp == nil {
		return 0
	}
	if t := s.traffic[tp]; t != nil {
		return t.id
	}
	return 0
}

// followLeaderByIDLocked finds the attached transport with client id id.
// s.mu held.
func (s *Server) followLeaderByIDLocked(id int) transport.Transport {
	if id <= 0 {
		return nil
	}
	for tp, t := range s.traffic {
		if t.id == id && t.attached.IsZero() == false && s.clients[tp] != nil && s.clients[tp].attached {
			return tp
		}
	}
	return nil
}

// firstAttachedOtherLocked picks the attached client with the lowest id
// that is not tp, for `attach --follow` with no leader named. Ties go to
// the earliest attach, so two clients that both say "follow" agree on
// the leader. s.mu held.
func (s *Server) firstAttachedOtherLocked(tp transport.Transport) transport.Transport {
	var best transport.Transport
	bestID := 0
	for cand, t := range s.traffic {
		if cand == tp || t.attached.IsZero() || s.clients[cand] == nil || !s.clients[cand].attached {
			continue
		}
		if best == nil || t.id < bestID {
			best, bestID = cand, t.id
		}
	}
	return best
}

// unfollowLocked clears tp's follow relationship and builds the notices
// both sides need: the follower learns it stopped, the former leader
// hears its follower count dropped. s.mu held.
func (s *Server) unfollowLocked(tp transport.Transport) []followMsg {
	var out []followMsg
	leader, _ := s.followLocked(tp)
	if leader == nil {
		return out
	}
	delete(s.follows, tp)
	if fs := s.followers[leader]; fs != nil {
		delete(fs, tp)
		if len(fs) == 0 {
			delete(s.followers, leader)
		}
		out = append(out, followMsg{tp: leader, msg: protocol.MsgFollowInfo{Followers: len(fs)}})
	}
	return out
}

// handleFollowLocked starts or stops mirroring. A request with LeaderID 0
// stops following; -1 asks for the first attached client other than the
// requester, which is what `attach --follow` with no id sends.
func (s *Server) handleFollowLocked(tp transport.Transport, m protocol.MsgFollow) msgEffects {
	var eff msgEffects
	if tp == nil {
		return eff
	}
	if !s.isAttachedLocked(tp) {
		eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFollowState{Error: "attach before following"}})
		return eff
	}
	if m.LeaderID == 0 {
		eff.followMsgs = append(eff.followMsgs, s.unfollowLocked(tp)...)
		eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFollowState{}})
		return eff
	}
	if m.LeaderID < protocol.FollowFirstActive {
		eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFollowState{
			Error: "client id must be positive, or omit it to follow the first other client",
		}})
		return eff
	}

	var leader transport.Transport
	if m.LeaderID == protocol.FollowFirstActive {
		leader = s.firstAttachedOtherLocked(tp)
		if leader == nil {
			eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFollowState{Error: "no other client is attached to follow"}})
			return eff
		}
	} else {
		leader = s.followLeaderByIDLocked(m.LeaderID)
		if leader == nil {
			eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFollowState{
				Error: "no attached client with that id; run `wideboi status` to list them",
			}})
			return eff
		}
	}
	if leader == tp {
		eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFollowState{Error: "a client cannot follow itself"}})
		return eff
	}

	// Switching leaders drops the old relationship first, so a follower
	// is never counted twice.
	eff.followMsgs = append(eff.followMsgs, s.unfollowLocked(tp)...)
	if s.follows == nil {
		s.follows = make(map[transport.Transport]transport.Transport)
	}
	if s.followers == nil {
		s.followers = make(map[transport.Transport]map[transport.Transport]struct{})
	}
	s.follows[tp] = leader
	if s.followers[leader] == nil {
		s.followers[leader] = make(map[transport.Transport]struct{})
	}
	s.followers[leader][tp] = struct{}{}

	cs := s.clientLocked(leader)
	eff.followMsgs = append(eff.followMsgs,
		followMsg{leader, protocol.MsgFollowInfo{Followers: len(s.followers[leader])}},
		followMsg{tp, protocol.MsgFollowState{
			LeaderID:   s.followClientIDLocked(leader),
			LeaderPane: cs.followPane,
		}},
	)
	if cs.followPane != 0 {
		eff.followMsgs = append(eff.followMsgs, followMsg{tp, protocol.MsgFocusPane{PaneID: cs.followPane}})
		if cs.followSet && s.mirrorScrollLocked(tp, cs.followPane, cs.followOffset) {
			eff.needPaneBroadcast = true
		}
	}
	return eff
}

// mirrorScrollLocked gives follower the leader's scroll offset for
// paneID, clamped to what is there now. It reports whether the offset
// moved, which needs a pane broadcast to deliver. s.mu held.
func (s *Server) mirrorScrollLocked(follower transport.Transport, paneID, offset int) bool {
	p, ok := s.panes[paneID]
	if !ok {
		return false
	}
	if offset < 0 {
		offset = 0
	}
	if max := p.ScrollbackLen(); offset > max {
		offset = max
	}
	fcs := s.clientLocked(follower)
	if fcs.clientScrollOffsets[paneID] == offset {
		return false
	}
	fcs.clientScrollOffsets[paneID] = offset
	fcs.clientScrollGens[paneID]++
	if offset == 0 {
		delete(fcs.clientUnreadOutput, paneID)
	}
	return true
}

// handleFollowReportLocked records a leader's focus and scroll, then
// mirrors it onto every follower. The leader reports only while it has
// followers, so this path is idle in an ordinary session.
func (s *Server) handleFollowReportLocked(tp transport.Transport, m protocol.MsgFollowReport) msgEffects {
	var eff msgEffects
	if tp == nil {
		return eff
	}
	cs := s.clientLocked(tp)
	cs.followPane = m.PaneID
	cs.followOffset = m.ScrollOffset
	cs.followSet = m.ScrollSet

	_, followers := s.followLocked(tp)
	if len(followers) == 0 {
		return eff
	}
	if !m.ScrollSet {
		for f := range followers {
			eff.followMsgs = append(eff.followMsgs, followMsg{f, protocol.MsgFocusPane{PaneID: m.PaneID}})
		}
		return eff
	}
	for f := range followers {
		eff.followMsgs = append(eff.followMsgs, followMsg{f, protocol.MsgFocusPane{PaneID: m.PaneID}})
		if s.mirrorScrollLocked(f, m.PaneID, m.ScrollOffset) {
			eff.needPaneBroadcast = true
		}
	}
	return eff
}

// dropFollowLocked detaches tp from both sides of follow mode: a
// departing follower stops counting toward its leader, and a departing
// leader releases its followers with a message that says why. s.mu held.
func (s *Server) dropFollowLocked(tp transport.Transport) []followMsg {
	out := s.unfollowLocked(tp)
	if fs := s.followers[tp]; len(fs) > 0 {
		for f := range fs {
			delete(s.follows, f)
			out = append(out, followMsg{f, protocol.MsgFollowState{Error: "the client you were following left"}})
		}
		delete(s.followers, tp)
	}
	return out
}
