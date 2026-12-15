package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// eventServer serves one handshaken connection: it records the subscribe
// request, pushes events, and then closes, ending the stream.
func eventServer(t *testing.T, wantPanes []int, events ...protocol.MsgEvent) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "events.sock")
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := transport.Handshake(conn); err != nil {
			return
		}
		sc := transport.NewServerSocketConn(conn, 16)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sc.RunPumps(ctx)

		select {
		case msg := <-sc.ClientSendChan():
			sub, ok := msg.(protocol.MsgSubscribe)
			if !ok {
				t.Errorf("server got %T, want MsgSubscribe", msg)
				return
			}
			if len(sub.Panes) != len(wantPanes) {
				t.Errorf("subscribe panes = %v, want %v", sub.Panes, wantPanes)
				return
			}
			for i := range wantPanes {
				if sub.Panes[i] != wantPanes[i] {
					t.Errorf("subscribe panes = %v, want %v", sub.Panes, wantPanes)
					return
				}
			}
			for _, ev := range events {
				if !sc.SendServer(ctx, ev) {
					return
				}
			}
			// Let the write pump flush before the deferred Close.
			sc.Drain(500 * time.Millisecond)
		case <-ctx.Done():
		}
	}()

	return sockPath
}

func TestRunEventsJSON(t *testing.T) {
	sockPath := eventServer(t, nil,
		protocol.MsgEvent{Type: protocol.EventPaneCreated, PaneID: 3, Title: "tests"},
		protocol.MsgEvent{Type: protocol.EventStatus, PaneID: 3, Status: protocol.StatusWorking},
		protocol.MsgEvent{Type: protocol.EventExited, PaneID: 3, ExitCode: 0},
		protocol.MsgEvent{Type: protocol.EventGap, Dropped: 37},
	)
	cfg := config.Config{Socket: sockPath}

	var out bytes.Buffer
	if err := runEvents(cfg, true, nil, &out, &out); err != nil {
		t.Fatalf("runEvents: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4:\n%s", len(lines), out.String())
	}
	want := []map[string]any{
		{"type": "pane-created", "pane": float64(3), "title": "tests"},
		{"type": "status", "pane": float64(3), "status": "working"},
		{"type": "exited", "pane": float64(3), "exit": float64(0)},
		{"type": "gap", "dropped": float64(37)},
	}
	for i, line := range lines {
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("line %d is not JSON: %v (%q)", i, err, line)
		}
		if len(got) != len(want[i]) {
			t.Errorf("line %d = %v, want %v", i, got, want[i])
			continue
		}
		for k, v := range want[i] {
			if got[k] != v {
				t.Errorf("line %d %q = %v, want %v", i, k, got[k], v)
			}
		}
	}
}

func TestRunEventsPaneFilter(t *testing.T) {
	sockPath := eventServer(t, []int{3, 5},
		protocol.MsgEvent{Type: protocol.EventStatus, PaneID: 5, Status: protocol.StatusDone},
	)
	cfg := config.Config{Socket: sockPath}

	var out bytes.Buffer
	if err := runEvents(cfg, true, []string{"3", "5"}, &out, &out); err != nil {
		t.Fatalf("runEvents: %v", err)
	}
	if !strings.Contains(out.String(), `"pane":5`) {
		t.Errorf("filtered stream = %q, want pane 5 status", out.String())
	}
}
