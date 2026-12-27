package client

import (
	"context"
	"testing"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// sentClientMessages drains everything the client has queued for the
// server.
func sentClientMessages(t *testing.T, ch *transport.InProcChannel) []transport.ClientMessage {
	t.Helper()
	var out []transport.ClientMessage
	for {
		select {
		case msg := <-ch.ClientSendChan():
			out = append(out, msg)
		default:
			return out
		}
	}
}

func TestFollowStateFocusesLeaderPane(t *testing.T) {
	cli, _ := outOfOrderClient(t, 100, 5, 2, 9)
	cli.HandleServerMsg(protocol.MsgFollowState{LeaderID: 7, LeaderPane: 9})

	leader, readOnly := cli.Following()
	if leader != 7 || readOnly {
		t.Fatalf("Following() = (%d, %v), want (7, false)", leader, readOnly)
	}
	if got := cli.FocusedPaneID(); got != 9 {
		t.Fatalf("focused pane = %d, want the leader's pane 9", got)
	}
}

func TestFollowErrorLeavesNoFollow(t *testing.T) {
	cli, _ := outOfOrderClient(t, 100, 5)
	cli.HandleServerMsg(protocol.MsgFollowState{Error: "no such client"})

	if leader, _ := cli.Following(); leader != 0 {
		t.Fatalf("Following() = %d after an error, want 0", leader)
	}
	cli.mu.Lock()
	flash := cli.statusFlash
	cli.mu.Unlock()
	if flash == "" {
		t.Fatal("a refused follow said nothing in the status bar")
	}
}

func TestReadOnlyFollowerDropsInput(t *testing.T) {
	ctx := context.Background()
	cli, ch := outOfOrderClient(t, 100, 5)
	cli.Follow(ctx, 7, true)
	cli.HandleServerMsg(protocol.MsgFollowState{LeaderID: 7, LeaderPane: 5})
	sentClientMessages(t, ch)

	cli.SendInput(ctx, []byte("ls\n"))
	cli.SendScroll(ctx, 3)
	cli.SendSplit(ctx, "/bin/sh", "", 0, false)

	for _, msg := range sentClientMessages(t, ch) {
		switch msg.(type) {
		case protocol.MsgInput, protocol.MsgScroll, protocol.MsgSplitRequest:
			t.Fatalf("read-only follower sent %T", msg)
		}
	}
	if leader, readOnly := cli.Following(); leader != 7 || !readOnly {
		t.Fatalf("Following() = (%d, %v), want (7, true): input was dropped without breaking the follow", leader, readOnly)
	}
}

func TestManualFocusBreaksFollow(t *testing.T) {
	ctx := context.Background()
	cli, ch := outOfOrderClient(t, 100, 5, 2)
	cli.Follow(ctx, 7, false)
	cli.HandleServerMsg(protocol.MsgFollowState{LeaderID: 7, LeaderPane: 5})
	sentClientMessages(t, ch)

	cli.FocusColumn(ctx, 2)

	if leader, _ := cli.Following(); leader != 0 {
		t.Fatalf("Following() = %d after a manual focus change, want 0", leader)
	}
	var sawUnfollow bool
	for _, msg := range sentClientMessages(t, ch) {
		if f, ok := msg.(protocol.MsgFollow); ok && f.LeaderID == 0 {
			sawUnfollow = true
		}
	}
	if !sawUnfollow {
		t.Fatal("manual navigation did not tell the server to stop following")
	}
}

func TestLeaderReportsFocusAndScroll(t *testing.T) {
	cli, ch := outOfOrderClient(t, 100, 5)
	cli.HandleServerMsg(protocol.MsgFollowInfo{Followers: 1})
	sentClientMessages(t, ch)

	cli.HandleServerMsg(protocol.MsgPaneUpdate{PaneID: 5, Cols: 40, Rows: 3, ScrollOffset: 3, ScrollbackLen: 10})

	var report *protocol.MsgFollowReport
	for _, msg := range sentClientMessages(t, ch) {
		if r, ok := msg.(protocol.MsgFollowReport); ok {
			report = &r
		}
	}
	if report == nil {
		t.Fatal("a leader with a follower sent no report")
	}
	if report.PaneID != 5 || report.ScrollOffset != 3 || !report.ScrollSet {
		t.Fatalf("report = %+v, want pane 5 offset 3 set", *report)
	}
}

func TestLeaderWithoutFollowersReportsNothing(t *testing.T) {
	cli, ch := outOfOrderClient(t, 100, 5)
	sentClientMessages(t, ch)

	cli.HandleServerMsg(protocol.MsgPaneUpdate{PaneID: 5, Cols: 40, Rows: 3, ScrollOffset: 3, ScrollbackLen: 10})

	for _, msg := range sentClientMessages(t, ch) {
		if r, ok := msg.(protocol.MsgFollowReport); ok {
			t.Fatalf("a leader with no followers sent %+v", r)
		}
	}
}

func TestRunLocalCommandFollowAndUnfollow(t *testing.T) {
	ctx := context.Background()
	cli, ch := outOfOrderClient(t, 100, 5)
	sentClientMessages(t, ch)

	handled, err := cli.RunLocalCommand(ctx, "follow 12 --read-only")
	if !handled || err != nil {
		t.Fatalf("RunLocalCommand(follow) = (%v, %v)", handled, err)
	}
	var start *protocol.MsgFollow
	for _, msg := range sentClientMessages(t, ch) {
		if f, ok := msg.(protocol.MsgFollow); ok {
			start = &f
		}
	}
	if start == nil || start.LeaderID != 12 {
		t.Fatalf("follow sent %+v, want LeaderID 12", start)
	}

	if handled, err = cli.RunLocalCommand(ctx, "unfollow"); !handled || err != nil {
		t.Fatalf("RunLocalCommand(unfollow) = (%v, %v)", handled, err)
	}
	for _, msg := range sentClientMessages(t, ch) {
		if f, ok := msg.(protocol.MsgFollow); ok && f.LeaderID == 0 {
			return
		}
	}
	t.Fatal("unfollow sent no MsgFollow{0}")
}

func TestRunLocalCommandIgnoresOtherCommands(t *testing.T) {
	cli, _ := outOfOrderClient(t, 100, 5)
	handled, err := cli.RunLocalCommand(context.Background(), "split")
	if handled || err != nil {
		t.Fatalf("RunLocalCommand(split) = (%v, %v), want it left to the registry", handled, err)
	}
}
