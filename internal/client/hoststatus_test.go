package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// twoPaneSnapshot builds a snapshot with two columns and the focused
// pane's status/activity/title as given. Pane 1 is focused.
func twoPaneSnapshot(activity map[int]protocol.PaneActivity, statuses map[int]protocol.PaneStatus, titles map[int]string) protocol.MsgLayoutSnapshot {
	return protocol.MsgLayoutSnapshot{
		Columns: []protocol.ColumnData{
			{PaneID: 1, Width: 40, Height: 10},
			{PaneID: 2, Width: 40, Height: 10},
		},
		PaneStatuses:   statuses,
		PaneActivities: activity,
		PaneTitles:     titles,
	}
}

func newHostStatusClient(t *testing.T) *Client {
	t.Helper()
	return NewClient(transport.NewInProcChannel(16), 100, 30, "C-b")
}

// parseHostStatus reads the envelope and pair list of one OSC 7501
// report, failing the test if the sequence is malformed.
func parseHostStatus(t *testing.T, seq string) map[string]string {
	t.Helper()
	if !strings.HasPrefix(seq, "\x1b]7501;") {
		t.Fatalf("sequence does not open with OSC 7501: %q", seq)
	}
	if !strings.HasSuffix(seq, "\x1b\\") {
		t.Fatalf("sequence does not end with ST: %q", seq)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b]7501;"), "\x1b\\")
	pairs := make(map[string]string)
	for _, part := range strings.Split(body, ":") {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			t.Fatalf("pair %q is not key=value", part)
		}
		pairs[key] = value
	}
	return pairs
}

func mustSync(t *testing.T, cli *Client, buf *bytes.Buffer) string {
	t.Helper()
	wrote, err := cli.SyncHostStatus(buf)
	if err != nil {
		t.Fatalf("SyncHostStatus: %v", err)
	}
	if !wrote {
		t.Fatal("SyncHostStatus wrote nothing, want a report")
	}
	return buf.String()
}

func TestHostStatusExactSequence(t *testing.T) {
	tests := []struct {
		name string
		snap protocol.MsgLayoutSnapshot
		want string
	}{
		{
			name: "working with progress, title and message",
			snap: twoPaneSnapshot(
				map[int]protocol.PaneActivity{1: {
					State: protocol.StatusWorking, Title: "Build",
					Msg: "half way", Progress: 42, HasProgress: true,
				}},
				map[int]protocol.PaneStatus{1: protocol.StatusWorking},
				nil,
			),
			want: "\x1b]7501;state=working:progress=42:app=wideboi:title=QnVpbGQ=:msg=aGFsZiB3YXk=\x1b\\",
		},
		{
			name: "blocked keeps its kind",
			snap: twoPaneSnapshot(
				map[int]protocol.PaneActivity{1: {
					State: protocol.StatusNeedsInput, Kind: "permission",
					Msg: "allow?",
				}},
				map[int]protocol.PaneStatus{1: protocol.StatusNeedsInput},
				nil,
			),
			want: "\x1b]7501;state=blocked:kind=permission:app=wideboi:msg=YWxsb3c/\x1b\\",
		},
		{
			name: "no record falls back to pane status and title",
			snap: twoPaneSnapshot(
				nil,
				map[int]protocol.PaneStatus{1: protocol.StatusNeedsInput},
				map[int]string{1: "npm test"},
			),
			want: "\x1b]7501;state=blocked:app=wideboi:title=bnBtIHRlc3Q=\x1b\\",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cli := newHostStatusClient(t)
			cli.HandleServerMsg(tc.snap)
			var buf bytes.Buffer
			got := mustSync(t, cli, &buf)
			if got != tc.want {
				t.Fatalf("sequence = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "7501;?") {
				t.Fatal("the client sent the feature-detection query")
			}
		})
	}
}

func TestHostStatusSanitisesAndLimitsText(t *testing.T) {
	cli := newHostStatusClient(t)
	title := "a\x01\x02b\x1bc"
	msg := "line\nbreak\x07end"
	cli.HandleServerMsg(twoPaneSnapshot(
		map[int]protocol.PaneActivity{1: {State: protocol.StatusWorking, Title: title, Msg: msg}},
		nil, nil,
	))
	var buf bytes.Buffer
	seq := mustSync(t, cli, &buf)

	// Envelope ESC plus the ST ESC: nothing else may be a control byte.
	if n := strings.Count(seq, "\x1b"); n != 2 {
		t.Fatalf("sequence carries %d ESC bytes, want 2 (OSC and ST): %q", n, seq)
	}
	for _, ctl := range []string{"\x07", "\n", "\r", "\x01"} {
		if strings.Contains(seq, ctl) {
			t.Fatalf("sequence carries raw %q: %q", ctl, seq)
		}
	}
	pairs := parseHostStatus(t, seq)
	gotTitle, err := base64.StdEncoding.DecodeString(pairs["title"])
	if err != nil {
		t.Fatalf("title is not base64: %v", err)
	}
	if string(gotTitle) != "a b c" {
		t.Fatalf("title decoded to %q, want %q", gotTitle, "a b c")
	}
	gotMsg, err := base64.StdEncoding.DecodeString(pairs["msg"])
	if err != nil {
		t.Fatalf("message is not base64: %v", err)
	}
	if string(gotMsg) != "line break end" {
		t.Fatalf("message decoded to %q, want %q", gotMsg, "line break end")
	}
}

func TestHostStatusTextRespectsProtocolLimits(t *testing.T) {
	cli := newHostStatusClient(t)
	cli.HandleServerMsg(twoPaneSnapshot(
		map[int]protocol.PaneActivity{1: {
			State: protocol.StatusWorking,
			Title: strings.Repeat("t", 300),
			Msg:   strings.Repeat("m", 3000),
		}},
		nil, nil,
	))
	var buf bytes.Buffer
	seq := mustSync(t, cli, &buf)
	if len(seq)+4 > 4096 {
		t.Fatalf("sequence is %d bytes, over the protocol's 4096-byte cap", len(seq))
	}
	pairs := parseHostStatus(t, seq)
	title, _ := base64.StdEncoding.DecodeString(pairs["title"])
	msg, _ := base64.StdEncoding.DecodeString(pairs["msg"])
	if len(title) != 192 {
		t.Fatalf("title decoded to %d bytes, want the 192-byte limit", len(title))
	}
	if len(msg) != 2048 {
		t.Fatalf("message decoded to %d bytes, want the 2048-byte limit", len(msg))
	}
}

func TestHostStatusEmitsOnEdgeChangesOnly(t *testing.T) {
	cli := newHostStatusClient(t)
	var buf bytes.Buffer

	// Before any snapshot there is no focused pane to report.
	if wrote, err := cli.SyncHostStatus(&buf); err != nil || wrote {
		t.Fatalf("SyncHostStatus before attach = (%v, %v), want no write", wrote, err)
	}

	// The first snapshot after attach reports once.
	cli.HandleServerMsg(twoPaneSnapshot(
		map[int]protocol.PaneActivity{1: {State: protocol.StatusWorking, Msg: "first"}},
		nil, nil,
	))
	first := mustSync(t, cli, &buf)
	if !strings.Contains(first, "msg=Zmlyc3Q=") {
		t.Fatalf("first report does not carry the first message: %q", first)
	}

	// An unchanged frame writes nothing...
	buf.Reset()
	if wrote, err := cli.SyncHostStatus(&buf); err != nil || wrote {
		t.Fatalf("unchanged SyncHostStatus = (%v, %v), want no write", wrote, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("unchanged SyncHostStatus wrote %q", buf.String())
	}

	// ...while a detail change writes exactly one report.
	cli.HandleServerMsg(twoPaneSnapshot(
		map[int]protocol.PaneActivity{1: {State: protocol.StatusWorking, Msg: "second"}},
		nil, nil,
	))
	second := mustSync(t, cli, &buf)
	if !strings.Contains(second, "msg=c2Vjb25k") {
		t.Fatalf("second report does not carry the new message: %q", second)
	}
	buf.Reset()
	if wrote, _ := cli.SyncHostStatus(&buf); wrote {
		t.Fatalf("the second snapshot's report was repeated: %q", buf.String())
	}

	// A focus move writes exactly one report for the new pane.
	cli.FocusColumn(context.Background(), 2)
	buf.Reset()
	moved := mustSync(t, cli, &buf)
	if !strings.Contains(moved, "state=idle") {
		t.Fatalf("focused pane 2 report = %q, want its idle state", moved)
	}
	buf.Reset()
	if wrote, _ := cli.SyncHostStatus(&buf); wrote {
		t.Fatalf("the focus report was repeated: %q", buf.String())
	}
}

// Two panes that report the same fields still produce a report when
// focus moves: the host tab follows the pane, not only the payload.
func TestHostStatusFocusMoveIsItsOwnEdge(t *testing.T) {
	cli := newHostStatusClient(t)
	cli.HandleServerMsg(twoPaneSnapshot(
		nil,
		map[int]protocol.PaneStatus{1: protocol.StatusIdle, 2: protocol.StatusIdle},
		map[int]string{1: "shell", 2: "shell"},
	))
	var buf bytes.Buffer
	first := mustSync(t, cli, &buf)

	buf.Reset()
	cli.FocusColumn(context.Background(), 2)
	second := mustSync(t, cli, &buf)
	if second != first {
		t.Fatalf("identical panes reported differently: %q then %q", first, second)
	}
	buf.Reset()
	if wrote, _ := cli.SyncHostStatus(&buf); wrote {
		t.Fatalf("the focus report was repeated: %q", buf.String())
	}
}

func TestHostStatusClearRemovesTheReport(t *testing.T) {
	cli := newHostStatusClient(t)
	cli.HandleServerMsg(twoPaneSnapshot(
		map[int]protocol.PaneActivity{1: {State: protocol.StatusDone, Msg: "done"}},
		nil, nil,
	))
	var buf bytes.Buffer
	mustSync(t, cli, &buf)

	buf.Reset()
	wrote, err := cli.ClearHostStatus(&buf)
	if err != nil || !wrote {
		t.Fatalf("ClearHostStatus = (%v, %v), want a write", wrote, err)
	}
	if got, want := buf.String(), "\x1b]7501;state=clear\x1b\\"; got != want {
		t.Fatalf("clear sequence = %q, want %q", got, want)
	}

	// A cleared report is forgotten, so the next frame reports again.
	buf.Reset()
	if got := mustSync(t, cli, &buf); !strings.Contains(got, "state=done") {
		t.Fatalf("report after clear = %q, want the pane's state again", got)
	}
}

func TestHostStatusOffWritesNothing(t *testing.T) {
	cli := newHostStatusClient(t)
	cli.SetHostStatus(HostStatusOff)
	cli.HandleServerMsg(twoPaneSnapshot(
		map[int]protocol.PaneActivity{1: {State: protocol.StatusWorking, Msg: "quiet"}},
		nil, nil,
	))
	var buf bytes.Buffer
	if wrote, err := cli.SyncHostStatus(&buf); err != nil || wrote {
		t.Fatalf("SyncHostStatus with host status off = (%v, %v), want no write", wrote, err)
	}
	if wrote, err := cli.ClearHostStatus(&buf); err != nil || wrote {
		t.Fatalf("ClearHostStatus with host status off = (%v, %v), want no write", wrote, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("host status off wrote %q", buf.String())
	}
}
