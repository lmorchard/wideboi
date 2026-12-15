package client

import (
	"strings"
	"testing"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

func TestPaneActivityAppearsInHeaderAndStatus(t *testing.T) {
	cli := NewClient(transport.NewInProcChannel(16), 100, 30, "C-b")
	cli.HandleServerMsg(protocol.MsgLayoutSnapshot{
		Columns: []protocol.ColumnData{{PaneID: 1, Width: 60, Height: 10}},
		PaneActivities: map[int]protocol.PaneActivity{
			1: {State: protocol.StatusWorking, Msg: "building", HasProgress: true, Progress: 42},
		},
	})
	scr := newFakeHostScreen(100, 30)
	cli.Draw(scr)
	lines := scr.text()
	header, status := lines[0], lines[len(lines)-1]
	if !strings.Contains(header, "building") || !strings.Contains(header, "42%") {
		t.Fatalf("activity detail missing from header: %q", header)
	}
	if !strings.Contains(status, "building") || !strings.Contains(status, "42%") {
		t.Fatalf("activity detail missing from status bar: %q", status)
	}
}
