package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/lmorchard/wideboi/internal/commands"
	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// eventLine is one line of `wideboi events --json`. Pointer Exit keeps a
// zero exit code visible while omitted fields stay out of the object.
type eventLine struct {
	Type    string `json:"type"`
	Pane    int    `json:"pane,omitempty"`
	Title   string `json:"title,omitempty"`
	Status  string `json:"status,omitempty"`
	Exit    *int   `json:"exit,omitempty"`
	Dropped int    `json:"dropped,omitempty"`
}

// runEvents subscribes to the session's event stream and prints one line
// per event until the connection ends or the user interrupts.
func runEvents(cfg config.Config, jsonDefault bool, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("events", flag.ContinueOnError)
	fs.SetOutput(stderr)

	jsonOut := jsonDefault
	var session, socket string

	fs.BoolVar(&jsonOut, "json", jsonDefault, "line-delimited JSON, one event per line")
	addTargetFlags(fs, &session, &socket)

	if err := fs.Parse(reorderFlags(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	applySessionFlags(&cfg, session, socket)

	panes := make([]int, 0, len(fs.Args()))
	for _, arg := range fs.Args() {
		id, err := strconv.Atoi(arg)
		if err != nil || id <= 0 {
			return fmt.Errorf("pane filter must be numeric pane IDs, got %q", arg)
		}
		panes = append(panes, id)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	conn, err := commands.DialServer(ctx, cfg.Socket)
	if err != nil {
		return err
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

	if err := transport.WriteClientFrame(conn, protocol.MsgSubscribe{Panes: panes}); err != nil {
		return fmt.Errorf("sending subscribe request: %w", err)
	}

	enc := json.NewEncoder(stdout)
	for {
		msg, err := transport.ReadServerFrame(conn)
		if err != nil {
			// A closed socket is how the stream ends when the session
			// or server goes away; that is not a stream failure.
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("reading event stream: %w", err)
		}
		ev, ok := msg.(protocol.MsgEvent)
		if !ok {
			// A reply to some other request, or a snapshot already in
			// flight when the subscription began.
			continue
		}
		if jsonOut {
			if err := enc.Encode(eventLineFor(ev)); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintln(stdout, plainEvent(ev)); err != nil {
			return err
		}
	}
}

// eventLineFor renders one event in the stream's JSON shape.
func eventLineFor(ev protocol.MsgEvent) eventLine {
	line := eventLine{Type: string(ev.Type)}
	switch ev.Type {
	case protocol.EventGap:
		line.Dropped = ev.Dropped
	case protocol.EventPaneCreated, protocol.EventTitle:
		line.Pane = ev.PaneID
		line.Title = ev.Title
	case protocol.EventStatus:
		line.Pane = ev.PaneID
		line.Status = ev.Status.String()
	case protocol.EventExited:
		line.Pane = ev.PaneID
		code := ev.ExitCode
		line.Exit = &code
	case protocol.EventPaneClosed:
		line.Pane = ev.PaneID
	default:
		line.Pane = ev.PaneID
	}
	return line
}

// plainEvent renders one event for a person watching a terminal.
func plainEvent(ev protocol.MsgEvent) string {
	switch ev.Type {
	case protocol.EventGap:
		return fmt.Sprintf("gap %d", ev.Dropped)
	case protocol.EventPaneCreated:
		if ev.Title == "" {
			return fmt.Sprintf("pane-created %d", ev.PaneID)
		}
		return fmt.Sprintf("pane-created %d %s", ev.PaneID, ev.Title)
	case protocol.EventTitle:
		if ev.Title == "" {
			return fmt.Sprintf("title %d", ev.PaneID)
		}
		return fmt.Sprintf("title %d %s", ev.PaneID, ev.Title)
	case protocol.EventStatus:
		return fmt.Sprintf("status %d %s", ev.PaneID, ev.Status.String())
	case protocol.EventExited:
		return fmt.Sprintf("exited %d %d", ev.PaneID, ev.ExitCode)
	case protocol.EventPaneClosed:
		return fmt.Sprintf("pane-closed %d", ev.PaneID)
	default:
		return fmt.Sprintf("%s %d", ev.Type, ev.PaneID)
	}
}
