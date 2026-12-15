package client

import (
	"strings"
	"testing"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

func TestPinnedColumnHeaderAndStatusHint(t *testing.T) {
	cli := NewClient(transport.NewInProcChannel(16), 100, 30, "C-b")
	cli.HandleServerMsg(protocol.MsgLayoutSnapshot{
		Columns: []protocol.ColumnData{{PaneID: 1, Width: 40, Height: 10, Pinned: true}},
	})

	scr := newFakeHostScreen(100, 30)
	cli.Draw(scr)
	if !strings.Contains(strings.Join(scr.text(), "\n"), "⚑") {
		t.Fatalf("pinned column header lacks the flag:\n%s", strings.Join(scr.text(), "\n"))
	}
	if got := renderNormalStatusRow(cli, 99); !strings.Contains(got, "pinned") {
		t.Errorf("status row %q does not name the pinned column", got)
	}

	cli.HandleServerMsg(protocol.MsgLayoutSnapshot{
		Columns: []protocol.ColumnData{{PaneID: 1, Width: 40, Height: 10}},
	})
	scr = newFakeHostScreen(100, 30)
	cli.Draw(scr)
	if strings.Contains(strings.Join(scr.text(), "\n"), "⚑") {
		t.Errorf("unpinned column still shows the flag:\n%s", strings.Join(scr.text(), "\n"))
	}
	if got := renderNormalStatusRow(cli, 99); strings.Contains(got, "pinned") {
		t.Errorf("unpinned status row still says pinned: %q", got)
	}
}
