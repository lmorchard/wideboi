package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server"
	"github.com/lmorchard/wideboi/internal/transport"
)

func TestDecideHookStatus(t *testing.T) {
	tests := []struct {
		name    string
		in      hookStatusInput
		want    string
		wantErr string
	}{
		{
			name: "waiting tool on PreToolUse asks for input",
			in: hookStatusInput{
				Event:        "PreToolUse",
				Default:      "working",
				WaitingTools: []string{"AskUserQuestion"},
				Payload:      hookPayload{ToolName: "AskUserQuestion"},
			},
			want: "input",
		},
		{
			name: "other tool on PreToolUse keeps the default",
			in: hookStatusInput{
				Event:        "PreToolUse",
				Default:      "working",
				WaitingTools: []string{"AskUserQuestion"},
				Payload:      hookPayload{ToolName: "Bash"},
			},
			want: "working",
		},
		{
			name: "PostToolUse restores the default even for a waiting tool",
			in: hookStatusInput{
				Event:        "PostToolUse",
				Default:      "working",
				WaitingTools: []string{"AskUserQuestion"},
				Payload:      hookPayload{ToolName: "AskUserQuestion"},
			},
			want: "working",
		},
		{
			name: "empty waiting list behaves as before",
			in: hookStatusInput{
				Event:   "PreToolUse",
				Default: "done",
				Payload: hookPayload{ToolName: "AskUserQuestion"},
			},
			want: "done",
		},
		{
			name: "event falls back to the payload",
			in: hookStatusInput{
				Default:      "working",
				WaitingTools: []string{"AskUserQuestion"},
				Payload:      hookPayload{HookEventName: "PreToolUse", ToolName: "AskUserQuestion"},
			},
			want: "input",
		},
		{
			name:    "missing event is an error",
			in:      hookStatusInput{Default: "working", Payload: hookPayload{ToolName: "Bash"}},
			wantErr: "no event name",
		},
		{
			name:    "empty default is an error",
			in:      hookStatusInput{Event: "Stop"},
			wantErr: "--default is empty",
		},
		{
			name:    "unknown event is an error",
			in:      hookStatusInput{Event: "BeforeEverything", Default: "working"},
			wantErr: `unknown event "BeforeEverything"`,
		},
		{
			name:    "unknown default status is an error",
			in:      hookStatusInput{Event: "Stop", Default: "dancing"},
			wantErr: "unknown status",
		},
		{
			name: "clear default clears instead of writing a status",
			in: hookStatusInput{
				Event:   "Stop",
				Default: "clear",
			},
			want: "clear",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decideHookStatus(tt.in)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// startHookStatusServer starts a server with one attached shell pane and
// returns the config plus that pane's ID.
func startHookStatusServer(t *testing.T) (config.Config, int) {
	t.Helper()
	return startHookStatusServerCmd(t, "/bin/sh")
}

// startHookStatusServerCmd is startHookStatusServer with an explicit pane
// command. A silent command such as "/bin/cat" keeps the heuristic status
// stable, so a test can assert that a rejected hook never wrote to the pane
// without racing the shell's own prompt.
func startHookStatusServerCmd(t *testing.T, cmd string) (config.Config, int) {
	t.Helper()

	dir := t.TempDir()
	sockPath := filepath.Join(dir, "hook.sock")

	sl, err := transport.NewSocketListener(sockPath)
	if err != nil {
		t.Fatalf("NewSocketListener failed: %v", err)
	}
	t.Cleanup(func() { sl.Close() })

	srv := server.NewServer(nil, cmd, "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv.ListenSocket(ctx, sl)
	go func() { _ = srv.Run(ctx) }()

	clientConn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial client: %v", err)
	}
	t.Cleanup(func() { clientConn.Close() })
	if _, err := transport.Handshake(clientConn); err != nil {
		t.Fatalf("handshake client: %v", err)
	}
	if err := transport.WriteClientFrame(clientConn, protocol.MsgAttach{Cols: 80, Rows: 24}); err != nil {
		t.Fatalf("write attach: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = clientConn.SetReadDeadline(deadline)
		msg, err := transport.ReadServerFrame(clientConn)
		if err != nil {
			t.Fatalf("reading initial server frame: %v", err)
		}
		if snap, ok := msg.(protocol.MsgLayoutSnapshot); ok && len(snap.Columns) > 0 {
			return config.Config{Socket: sockPath}, snap.Columns[0].PaneID
		}
	}
	t.Fatal("timed out waiting for the initial layout snapshot")
	return config.Config{}, 0
}

// paneStatus reads the pane's current status through the status request path.
func paneStatus(t *testing.T, cfg config.Config, paneID int) protocol.PaneStatus {
	t.Helper()
	snap, err := rpcQuery[protocol.MsgLayoutSnapshot](cfg, protocol.MsgStatusRequest{}, 2*time.Second)
	if err != nil {
		t.Fatalf("status query: %v", err)
	}
	status, ok := snap.PaneStatuses[paneID]
	if !ok {
		t.Fatalf("pane %d missing from status snapshot %v", paneID, snap.PaneStatuses)
	}
	return status
}

func TestHookStatusWritesPaneStatus(t *testing.T) {
	cfg, paneID := startHookStatusServer(t)
	t.Setenv("WIDEBOI_PANE_ID", fmt.Sprintf("%d", paneID))
	base := []string{"--event", "PreToolUse", "--default", "working", "--waiting-tool", "AskUserQuestion"}

	// A declared waiting tool on PreToolUse writes input.
	var stderr bytes.Buffer
	if err := runHookStatus(cfg, base, strings.NewReader(`{"tool_name":"AskUserQuestion"}`), &stderr); err != nil {
		t.Fatalf("waiting-tool PreToolUse: %v, stderr: %s", err, stderr.String())
	}
	if got := paneStatus(t, cfg, paneID); got != protocol.StatusNeedsInput {
		t.Fatalf("after waiting-tool PreToolUse: status = %v, want needs_input", got)
	}

	// The paired PostToolUse restores the default, so the override does not stick.
	stderr.Reset()
	post := []string{"--event", "PostToolUse", "--default", "working", "--waiting-tool", "AskUserQuestion"}
	if err := runHookStatus(cfg, post, strings.NewReader(`{"tool_name":"AskUserQuestion"}`), &stderr); err != nil {
		t.Fatalf("PostToolUse: %v, stderr: %s", err, stderr.String())
	}
	if got := paneStatus(t, cfg, paneID); got != protocol.StatusWorking {
		t.Fatalf("after PostToolUse: status = %v, want working", got)
	}

	// A non-declared tool keeps the event's default.
	stderr.Reset()
	if err := runHookStatus(cfg, base, strings.NewReader(`{"tool_name":"Bash"}`), &stderr); err != nil {
		t.Fatalf("other-tool PreToolUse: %v, stderr: %s", err, stderr.String())
	}
	if got := paneStatus(t, cfg, paneID); got != protocol.StatusWorking {
		t.Fatalf("after other-tool PreToolUse: status = %v, want working", got)
	}

	// An empty waiting list behaves exactly like set-pane-status with that status.
	stderr.Reset()
	noWaiting := []string{"--event", "Stop", "--default", "done"}
	if err := runHookStatus(cfg, noWaiting, strings.NewReader(`{"hook_event_name":"Stop"}`), &stderr); err != nil {
		t.Fatalf("Stop: %v, stderr: %s", err, stderr.String())
	}
	if got := paneStatus(t, cfg, paneID); got != protocol.StatusDone {
		t.Fatalf("after Stop: status = %v, want done", got)
	}

	// --pane targets an explicit pane instead of $WIDEBOI_PANE_ID.
	t.Setenv("WIDEBOI_PANE_ID", "")
	stderr.Reset()
	explicit := append(append([]string{}, base...), "--pane", "1")
	if err := runHookStatus(cfg, explicit, strings.NewReader(`{"tool_name":"AskUserQuestion"}`), &stderr); err != nil {
		t.Fatalf("explicit --pane: %v, stderr: %s", err, stderr.String())
	}
	if got := paneStatus(t, cfg, paneID); got != protocol.StatusNeedsInput {
		t.Fatalf("after explicit --pane: status = %v, want needs_input", got)
	}
}

// A hook must never fail the agent it observes. When the status cannot be
// delivered at all, hook-status writes nothing and exits 0; --strict reports
// the reason for someone wiring the hooks up.
func TestHookStatusFailsSoftWhenUndeliverable(t *testing.T) {
	absent := config.Config{Socket: filepath.Join(t.TempDir(), "absent.sock")}
	mismatch := config.Config{Socket: fakeServer(t, otherVersionHello(4242))}
	payload := `{"hook_event_name":"Stop"}`
	args := []string{"--event", "Stop", "--default", "done"}

	// silent runs the command and requires no error and no stderr output.
	silent := func(t *testing.T, cfg config.Config, args []string, wantPane string) {
		t.Helper()
		t.Setenv("WIDEBOI_PANE_ID", wantPane)
		var stderr bytes.Buffer
		if err := runHookStatus(cfg, args, strings.NewReader(payload), &stderr); err != nil {
			t.Fatalf("want silent success, got %v", err)
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	}

	// loud runs --strict and requires the named reason.
	loud := func(t *testing.T, cfg config.Config, args []string, wantPane, wantErr string) {
		t.Helper()
		t.Setenv("WIDEBOI_PANE_ID", wantPane)
		var stderr bytes.Buffer
		err := runHookStatus(cfg, append(args, "--strict"), strings.NewReader(payload), &stderr)
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("want error containing %q, got %v", wantErr, err)
		}
	}

	t.Run("absent server", func(t *testing.T) {
		silent(t, absent, args, "1")
		loud(t, absent, args, "1", "no wideboi server running")
	})

	t.Run("server speaks another protocol", func(t *testing.T) {
		silent(t, mismatch, args, "1")
		loud(t, mismatch, args, "1", "speaks protocol")
	})

	t.Run("no caller pane", func(t *testing.T) {
		silent(t, absent, args, "")
		loud(t, absent, args, "", "pane-id required")
	})
}

func TestHookStatusRejectsBadInputBeforeWriting(t *testing.T) {
	// A silent pane keeps its heuristic status fixed without racing a prompt.
	cfg, paneID := startHookStatusServerCmd(t, "/bin/cat")
	// Point the caller-pane lookup at the real pane so a validation miss would
	// reach the dead socket and fail with a dial error, which the cases below
	// treat as a write attempt.
	t.Setenv("WIDEBOI_PANE_ID", fmt.Sprintf("%d", paneID))
	bad := config.Config{Socket: filepath.Join(t.TempDir(), "absent.sock")}

	// The pane is a live shell, so its heuristic status depends on what the
	// shell just wrote. Take it as observed: the invariant is that nothing
	// below changes it, not that it holds some particular value.
	before := paneStatus(t, cfg, paneID)

	// The socket above does not exist, so any attempt to write fails with a
	// dial error. Each case below must fail earlier, which proves the command
	// rejected the input before touching the session.
	tests := []struct {
		name    string
		cfg     config.Config
		args    []string
		stdin   string
		wantErr string
	}{
		{
			name:    "no payload",
			cfg:     bad,
			args:    []string{"--event", "PreToolUse", "--default", "working"},
			stdin:   "",
			wantErr: "no payload on stdin",
		},
		{
			name:    "malformed JSON",
			cfg:     bad,
			args:    []string{"--event", "PreToolUse", "--default", "working"},
			stdin:   `{"tool_name":`,
			wantErr: "parsing payload",
		},
		{
			name:    "unknown event",
			cfg:     bad,
			args:    []string{"--event", "BeforeEverything", "--default", "working"},
			stdin:   `{"tool_name":"Bash"}`,
			wantErr: "unknown event",
		},
		{
			name:    "unknown default status",
			cfg:     bad,
			args:    []string{"--event", "Stop", "--default", "dancing"},
			stdin:   `{}`,
			wantErr: "unknown status",
		},
		{
			name:    "stray positional argument",
			cfg:     bad,
			args:    []string{"--event", "Stop", "extra"},
			stdin:   `{}`,
			wantErr: "unexpected argument",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			err := runHookStatus(tt.cfg, tt.args, strings.NewReader(tt.stdin), &stderr)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
			}
			if strings.Contains(err.Error(), "connect") || strings.Contains(err.Error(), "dial") {
				t.Fatalf("error came from a write attempt, not input validation: %v", err)
			}
		})
	}

	// The rejected cases above never ran against the real pane.
	if got := paneStatus(t, cfg, paneID); got != before {
		t.Fatalf("real pane changed while bad input was rejected: status %v -> %v", before, got)
	}
}
