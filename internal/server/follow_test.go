package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/layout"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server/term"
	"github.com/lmorchard/wideboi/internal/transport"
)

// followFixture builds a server with a scrollback pane and two attached
// clients, A (the leader) and B (the follower). It reports A's and B's
// reported client ids.
func followFixture(t *testing.T) (s *Server, tpA, tpB *transport.InProcChannel, idA, idB int) {
	t.Helper()
	grid := term.NewVT(40, 5)
	t.Cleanup(func() { _ = grid.Close() })
	for i := range 20 {
		fmt.Fprintf(grid, "line %02d\r\n", i)
	}
	strip := layout.NewStrip()
	strip.AddColumn(1, 40, 5, 0)
	strip.AddColumn(1, 40, 5, 0)
	s = &Server{
		panes:  map[int]*Pane{1: {id: 1, grid: grid, cols: 40, rows: 5}},
		strip:  strip,
		cols:   80,
		rows:   20,
		stopCh: make(chan struct{}),
	}
	tpA = transport.NewInProcChannel(64)
	tpB = transport.NewInProcChannel(64)
	s.transports = []transport.Transport{tpA, tpB}
	s.mu.Lock()
	s.markAttachedLocked(tpA)
	s.markAttachedLocked(tpB)
	s.mu.Unlock()
	drainServerMessages(tpA)
	drainServerMessages(tpB)
	return s, tpA, tpB, s.followClientIDLocked(tpA), s.followClientIDLocked(tpB)
}

// followServerMessages returns tp's queued server messages of type T.
func followServerMessages[T any](tp *transport.InProcChannel) []T {
	var out []T
	for {
		select {
		case msg := <-tp.ServerSend:
			if v, ok := msg.(T); ok {
				out = append(out, v)
			}
		default:
			return out
		}
	}
}

func TestFollowMirrorsFocusAndScroll(t *testing.T) {
	ctx := context.Background()
	s, tpA, tpB, idA, _ := followFixture(t)

	s.handleClientMsg(ctx, tpB, protocol.MsgFollow{LeaderID: idA})
	if got := followServerMessages[protocol.MsgFollowState](tpB); len(got) != 1 || got[0].LeaderID != idA || got[0].Error != "" {
		t.Fatalf("follower got %+v, want one MsgFollowState for leader %d", got, idA)
	}
	if got := followServerMessages[protocol.MsgFollowInfo](tpA); len(got) != 1 || got[0].Followers != 1 {
		t.Fatalf("leader got %+v, want one MsgFollowInfo{1}", got)
	}

	s.handleClientMsg(ctx, tpA, protocol.MsgFollowReport{PaneID: 1, ScrollOffset: 5, ScrollSet: true})

	if got := followServerMessages[protocol.MsgFocusPane](tpB); len(got) != 1 || got[0].PaneID != 1 {
		t.Fatalf("follower got focus %+v, want pane 1", got)
	}
	s.mu.Lock()
	off := s.clientLocked(tpB).clientScrollOffsets[1]
	s.mu.Unlock()
	if off != 5 {
		t.Fatalf("follower scroll offset = %d, want 5", off)
	}
	// The pane broadcast runs on its own goroutine, so poll for the
	// update rather than assuming it is already queued.
	var sawUpdate bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sawUpdate {
		for _, u := range followServerMessages[protocol.MsgPaneUpdate](tpB) {
			if u.PaneID == 1 && u.ScrollOffset == 5 {
				sawUpdate = true
			}
		}
		if !sawUpdate {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !sawUpdate {
		t.Fatal("follower received no pane update carrying offset 5")
	}
	// The leader's own offset is untouched: mirroring is one-directional.
	s.mu.Lock()
	leaderOff := s.clientLocked(tpA).clientScrollOffsets[1]
	s.mu.Unlock()
	if leaderOff != 0 {
		t.Fatalf("leader scroll offset = %d, want 0 (its own view)", leaderOff)
	}
}

func TestFollowRejectsSelfAndUnknownClients(t *testing.T) {
	ctx := context.Background()
	s, tpA, _, idA, _ := followFixture(t)

	s.handleClientMsg(ctx, tpA, protocol.MsgFollow{LeaderID: idA})
	got := followServerMessages[protocol.MsgFollowState](tpA)
	if len(got) != 1 || got[0].Error == "" {
		t.Fatalf("self-follow got %+v, want one error state", got)
	}

	s.handleClientMsg(ctx, tpA, protocol.MsgFollow{LeaderID: 999})
	got = followServerMessages[protocol.MsgFollowState](tpA)
	if len(got) != 1 || got[0].Error == "" {
		t.Fatalf("unknown leader got %+v, want one error state", got)
	}
	s.mu.Lock()
	following := s.follows[tpA]
	s.mu.Unlock()
	if following != nil {
		t.Fatal("a refused request still recorded a follow")
	}
}

func TestFollowFallsBackToFirstOtherClient(t *testing.T) {
	ctx := context.Background()
	s, tpA, tpB, idA, _ := followFixture(t)

	// B asks for "the first other client": A attached first, so A.
	s.handleClientMsg(ctx, tpB, protocol.MsgFollow{LeaderID: protocol.FollowFirstActive})
	got := followServerMessages[protocol.MsgFollowState](tpB)
	if len(got) != 1 || got[0].LeaderID != idA {
		t.Fatalf("first-active picked %+v, want leader %d", got, idA)
	}
	_ = tpA
}

func TestFollowClearsWhenLeaderLeaves(t *testing.T) {
	ctx := context.Background()
	s, tpA, tpB, idA, idB := followFixture(t)
	s.handleClientMsg(ctx, tpB, protocol.MsgFollow{LeaderID: idA})
	drainServerMessages(tpB)
	drainServerMessages(tpA)

	s.dropClient(ctx, tpA)

	got := followServerMessages[protocol.MsgFollowState](tpB)
	if len(got) != 1 || got[0].Error == "" || got[0].LeaderID != 0 {
		t.Fatalf("follower got %+v after the leader left, want one error state", got)
	}
	s.mu.Lock()
	following := s.follows[tpB]
	leaderFollowers := len(s.followers[tpA])
	s.mu.Unlock()
	if following != nil {
		t.Fatal("follow survived the leader leaving")
	}
	if leaderFollowers != 0 {
		t.Fatalf("departed leader still has %d followers", leaderFollowers)
	}
	_ = idB
}

func TestFollowDropFollowerNotifiesLeader(t *testing.T) {
	ctx := context.Background()
	s, tpA, tpB, idA, _ := followFixture(t)
	s.handleClientMsg(ctx, tpB, protocol.MsgFollow{LeaderID: idA})
	drainServerMessages(tpA)

	s.dropClient(ctx, tpB)

	got := followServerMessages[protocol.MsgFollowInfo](tpA)
	if len(got) != 1 || got[0].Followers != 0 {
		t.Fatalf("leader got %+v after the follower left, want one MsgFollowInfo{0}", got)
	}
}
