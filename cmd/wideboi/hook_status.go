package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/lmorchard/wideboi/internal/config"
)

// hookPayload is the subset of an agent hook payload that hook-status reads.
// Claude Code and compatible agents pass the event name and the tool name at
// the top level of the JSON object on stdin.
type hookPayload struct {
	HookEventName string `json:"hook_event_name"`
	ToolName      string `json:"tool_name"`
}

// hookStatusInput is the payload subset plus the invocation flags.
type hookStatusInput struct {
	Event        string
	Default      string
	WaitingTools []string
	Payload      hookPayload
}

// knownHookEvents are the lifecycle events wideboi understands. A caller that
// names anything else is running against an event vocabulary we do not know,
// and writing a guessed status is worse than writing none.
var knownHookEvents = map[string]bool{
	"PreToolUse":       true,
	"PostToolUse":      true,
	"UserPromptSubmit": true,
	"Notification":     true,
	"Stop":             true,
	"SubagentStop":     true,
	"SessionStart":     true,
	"SessionEnd":       true,
	"PreCompact":       true,
}

// decideHookStatus returns the status word a hook invocation should write.
//
// The rule is a definition, not screen scraping: a PreToolUse invocation for a
// tool the caller declared as blocking on the user writes "input". Every other
// invocation writes the event's default. PostToolUse always writes the default,
// which restores the normal status once the question is answered.
func decideHookStatus(in hookStatusInput) (string, error) {
	event := in.Event
	if event == "" {
		event = in.Payload.HookEventName
	}
	if event == "" {
		return "", errors.New("hook-status: no event name (pass --event or set hook_event_name in the payload)")
	}
	if !knownHookEvents[event] {
		return "", fmt.Errorf("hook-status: unknown event %q", event)
	}

	if strings.TrimSpace(in.Default) == "" {
		return "", errors.New("hook-status: --default is empty")
	}
	if _, _, err := parsePaneStatusWord(in.Default); err != nil {
		return "", fmt.Errorf("hook-status: --default: %w", err)
	}

	if event == "PreToolUse" && toolIsWaiting(in.Payload.ToolName, in.WaitingTools) {
		return "input", nil
	}
	return in.Default, nil
}

// toolIsWaiting reports whether toolName matches any declared waiting tool.
// The comparison is exact so a caller cannot widen the rule by accident.
func toolIsWaiting(toolName string, waitingTools []string) bool {
	if toolName == "" {
		return false
	}
	for _, name := range waitingTools {
		if name == toolName {
			return true
		}
	}
	return false
}

// runHookStatus reads a hook payload from stdin and writes the pane status the
// declaration calls for. It writes nothing and exits non-zero when the payload
// is missing or malformed, the event is unknown, or the flags are invalid.
func runHookStatus(cfg config.Config, args []string, stdin io.Reader, stderr io.Writer) error {
	fs := flag.NewFlagSet("hook-status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var session, socket, event, def, pane string
	var waitingTools []string
	addTargetFlags(fs, &session, &socket)
	fs.StringVar(&event, "event", "", "hook event name (default: hook_event_name from the payload)")
	fs.StringVar(&def, "default", "working", "status to write when the tool does not block on the user")
	fs.StringVar(&pane, "pane", "", "pane id (default: $WIDEBOI_PANE_ID)")
	fs.Func("waiting-tool", "tool name whose invocation blocks on the user (repeatable)", func(value string) error {
		waitingTools = append(waitingTools, value)
		return nil
	})

	// Not reorderFlags: hook-status takes no positional operands, so flags
	// parse in place and a stray operand is an error rather than reordering.
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	applySessionFlags(&cfg, session, socket)

	if fs.NArg() > 0 {
		return fmt.Errorf("hook-status: unexpected argument %q (the payload is read from stdin)", fs.Arg(0))
	}

	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return fmt.Errorf("hook-status: reading payload: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("hook-status: no payload on stdin")
	}
	var payload hookPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("hook-status: parsing payload: %w", err)
	}

	statusWord, err := decideHookStatus(hookStatusInput{
		Event:        event,
		Default:      def,
		WaitingTools: waitingTools,
		Payload:      payload,
	})
	if err != nil {
		return err
	}

	targetID := 0
	if pane != "" {
		targetID, err = resolvePaneArg(cfg, pane)
		if err != nil {
			return err
		}
	} else {
		targetID = callerPaneID()
	}
	if targetID <= 0 {
		return errors.New("hook-status: pane-id required (set --pane or $WIDEBOI_PANE_ID)")
	}

	status, clear, err := parsePaneStatusWord(statusWord)
	if err != nil {
		return fmt.Errorf("hook-status: %w", err)
	}
	return sendPaneStatus(cfg, targetID, status, clear)
}

// callerPaneID returns $WIDEBOI_PANE_ID when it holds a positive integer, and
// zero otherwise.
func callerPaneID() int {
	str := os.Getenv("WIDEBOI_PANE_ID")
	if str == "" {
		return 0
	}
	id, err := strconv.Atoi(str)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}
