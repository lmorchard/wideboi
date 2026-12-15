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
	whole := strings.Join(scr.text(), "\n")
	if !strings.Contains(whole, "building") || !strings.Contains(whole, "42%") {
		t.Fatalf("activity detail missing from the frame:\n%s", whole)
	}
}
