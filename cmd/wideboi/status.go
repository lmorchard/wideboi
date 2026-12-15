package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

type statusOutput struct {
	Columns      []protocol.ColumnData       `json:"columns"`
	PaneStatuses map[int]protocol.PaneStatus `json:"pane_statuses"`
	PaneTitles   map[int]string              `json:"pane_titles"`
	// PaneScreenHashes lets a caller make a later send conditional on the
	// screen it read: pass one as send --expect-screen-hash.
	PaneScreenHashes map[int]string                   `json:"pane_screen_hashes,omitempty"`
	PaneMetadata     map[int]protocol.MsgPaneMetadata `json:"pane_metadata"`
	// PaneClasses is each pane's triage class, set only by --classify.
	PaneClasses map[int]string                        `json:"pane_classes,omitempty"`
	SessionCWD  string                                `json:"session_cwd"`
	WebServer   *protocol.MsgWebServerControlResponse `json:"web_server,omitempty"`
	Tails       map[int][]string                      `json:"tails,omitempty"`
}

// runStatus connects to the server and outputs the current layout snapshot.
func runStatus(cfg config.Config, jsonOut bool, w io.Writer) error {
	return runStatusWithTail(cfg, jsonOut, 0, false, w)
}

// runStatusWithTail is runStatus plus an optional trailing-lines dump per
// pane. tailLines zero keeps the table-only output. classify adds a coarse
// triage class per pane, computed from the snapshot's own fields.
func runStatusWithTail(cfg config.Config, jsonOut bool, tailLines int, classify bool, w io.Writer) error {
	conn, err := net.Dial("unix", cfg.Socket)
	if err != nil {
		return fmt.Errorf("no wideboi server running at %s: %w", cfg.Socket, err)
	}
	if err := handshakeServer(conn, cfg.Socket); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cc := transport.NewClientSocketConn(conn, 256)
	cc.RunPumps(ctx)

	// Ask the server for the current layout state
	cc.SendClient(ctx, protocol.MsgStatusRequest{})
	if jsonOut {
		cc.SendClient(ctx, protocol.MsgWebServerControlRequest{Action: protocol.WebServerActionStatus})
	}

	var snap *protocol.MsgLayoutSnapshot
	var webStatus *protocol.MsgWebServerControlResponse
	metas := make(map[int]protocol.MsgPaneMetadata)
	deadline := time.After(2 * time.Second)

	for snap == nil {
		select {
		case msg, ok := <-cc.ServerSendChan():
			if !ok {
				return fmt.Errorf("server closed connection before sending state")
			}
			switch m := msg.(type) {
			case protocol.MsgLayoutSnapshot:
				snap = &m
			case protocol.MsgPaneMetadata:
				metas[m.PaneID] = m
			case protocol.MsgWebServerControlResponse:
				webStatus = &m
			}
		case <-deadline:
			return fmt.Errorf("timeout waiting for server state")
		}
	}

	// Collect metadata for all panes in the snapshot
	needed := make(map[int]bool, len(snap.Columns))
	for _, col := range snap.Columns {
		if _, ok := metas[col.PaneID]; !ok {
			needed[col.PaneID] = true
		}
	}

	for len(needed) > 0 {
		select {
		case msg, ok := <-cc.ServerSendChan():
			if !ok {
				return fmt.Errorf("server closed connection before sending metadata")
			}
			switch m := msg.(type) {
			case protocol.MsgPaneMetadata:
				metas[m.PaneID] = m
				delete(needed, m.PaneID)
			case protocol.MsgWebServerControlResponse:
				webStatus = &m
			}
		case <-deadline:
			return fmt.Errorf("timeout waiting for server state")
		}
	}

	for jsonOut && webStatus == nil {
		select {
		case msg, ok := <-cc.ServerSendChan():
			if !ok {
				return fmt.Errorf("server closed connection before sending web server status")
			}
			switch m := msg.(type) {
			case protocol.MsgPaneMetadata:
				metas[m.PaneID] = m
			case protocol.MsgWebServerControlResponse:
				webStatus = &m
			}
		case <-deadline:
			return fmt.Errorf("timeout waiting for web server status")
		}
	}

	var classes map[int]string
	if classify {
		classes = classifyPanes(snap, metas)
	}

	tails := make(map[int][]string)
	if tailLines > 0 {
		pending := make(map[int]bool, len(snap.Columns))
		for _, col := range snap.Columns {
			pending[col.PaneID] = true
			cc.SendClient(ctx, protocol.MsgDumpPaneRequest{PaneID: col.PaneID, TailLines: tailLines})
		}
		for len(pending) > 0 {
			select {
			case msg, ok := <-cc.ServerSendChan():
				if !ok {
					return fmt.Errorf("server closed connection before sending pane tails")
				}
				resp, ok := msg.(protocol.MsgDumpPaneResponse)
				if !ok || !pending[resp.PaneID] {
					continue
				}
				delete(pending, resp.PaneID)
				if resp.Error != "" {
					continue
				}
				lines := splitTail(resp.Text, statusLineWidth(w))
				if len(lines) > tailLines {
					lines = lines[len(lines)-tailLines:]
				}
				tails[resp.PaneID] = lines
			case <-deadline:
				return fmt.Errorf("timeout waiting for pane tails")
			}
		}
	}

	if jsonOut {
		out := statusOutput{
			Columns:          snap.Columns,
			PaneStatuses:     snap.PaneStatuses,
			PaneTitles:       snap.PaneTitles,
			PaneScreenHashes: snap.PaneScreenHashes,
			PaneMetadata:     metas,
			PaneClasses:      classes,
			SessionCWD:       snap.SessionCWD,
			WebServer:        webStatus,
			Tails:            tails,
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	if tailLines > 0 {
		for i, col := range snap.Columns {
			if i > 0 {
				fmt.Fprintln(w)
			}
			status := snap.PaneStatuses[col.PaneID]
			title := snap.PaneTitles[col.PaneID]
			heading := status.String()
			if class, ok := classes[col.PaneID]; ok {
				heading += " (" + class + ")"
			}
			fmt.Fprintf(w, "[%d] %s  %s\n", col.PaneID, heading, title)
			cwd := "-"
			if m, ok := metas[col.PaneID]; ok && m.CWD != "" {
				cwd = m.CWD
			}
			fmt.Fprintf(w, "cwd: %s\n", cwd)
			for _, line := range tails[col.PaneID] {
				fmt.Fprintln(w, line)
			}
		}
		return nil
	}

	if width := statusLineWidth(w); width > 0 && width < narrowStatusWidth {
		return writeNarrowStatus(w, snap, metas, classes)
	}

	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	header := "PANE ID\tWIDTH\tHEIGHT\tSTATUS\tTITLE\tCWD"
	if classify {
		header = "PANE ID\tWIDTH\tHEIGHT\tSTATUS\tCLASS\tTITLE\tCWD"
	}
	fmt.Fprintln(tw, header)
	for _, col := range snap.Columns {
		status := snap.PaneStatuses[col.PaneID]
		title := snap.PaneTitles[col.PaneID]
		cwd := "-"
		if m, ok := metas[col.PaneID]; ok && m.CWD != "" {
			cwd = m.CWD
		}
		if classify {
			fmt.Fprintf(tw, "%d\t%d\t%d\t%s\t%s\t%s\t%s\n", col.PaneID, col.Width, col.Height, status.String(), classes[col.PaneID], title, cwd)
			continue
		}
		fmt.Fprintf(tw, "%d\t%d\t%d\t%s\t%s\t%s\n", col.PaneID, col.Width, col.Height, status.String(), title, cwd)
	}
	return tw.Flush()
}

// narrowStatusWidth is the terminal width below which status prints one block
// per pane instead of a table. The table's natural width is wider than this:
// its header alone is 44 columns, and a row adds three numbers and three
// fields, so narrower terminals wrap it mid-row.
const narrowStatusWidth = 60

// writeNarrowStatus prints one block per pane: a divider, the heading, the
// title, and the CWD when the pane has one. The table's columns do not fit in
// a narrow terminal, so the values become lines instead.
func writeNarrowStatus(w io.Writer, snap *protocol.MsgLayoutSnapshot, metas map[int]protocol.MsgPaneMetadata, classes map[int]string) error {
	divider := strings.Repeat("-", 26)
	for _, col := range snap.Columns {
		fmt.Fprintln(w, divider)
		heading := snap.PaneStatuses[col.PaneID].String()
		if class, ok := classes[col.PaneID]; ok {
			heading += " (" + class + ")"
		}
		fmt.Fprintf(w, "[%d] %s\n", col.PaneID, heading)
		fmt.Fprintln(w, snap.PaneTitles[col.PaneID])
		if m, ok := metas[col.PaneID]; ok && m.CWD != "" {
			fmt.Fprintf(w, "cwd: %s\n", m.CWD)
		}
	}
	if len(snap.Columns) > 0 {
		fmt.Fprintln(w, divider)
	}
	return nil
}

// classifyPanes maps each pane's daemon-known facts to the coarse vocabulary a
// triage caller uses. It reads the snapshot fields status already carries and
// does not look at the screen.
func classifyPanes(snap *protocol.MsgLayoutSnapshot, metas map[int]protocol.MsgPaneMetadata) map[int]string {
	out := make(map[int]string, len(snap.Columns))
	for _, col := range snap.Columns {
		out[col.PaneID] = classifyPane(snap.PaneStatuses[col.PaneID], snap.PaneActivities[col.PaneID], metas[col.PaneID])
	}
	return out
}

// classifyPane applies one precedence: an exited pane is done or error by its
// exit code; otherwise the pane status decides, and an OSC 7501 needs_input
// record refines a pane the status heuristic still calls idle. The status is
// already the daemon's best answer -- explicit while fresh, screen-derived
// after that -- so classification does not second-guess it.
func classifyPane(st protocol.PaneStatus, act protocol.PaneActivity, meta protocol.MsgPaneMetadata) string {
	if meta.Exited {
		if meta.ExitCode == 0 {
			return "done"
		}
		return "error"
	}
	switch st {
	case protocol.StatusNeedsInput:
		return "waiting"
	case protocol.StatusWorking:
		return "busy"
	case protocol.StatusDone:
		return "done"
	case protocol.StatusFailed:
		return "error"
	}
	if act.State == protocol.StatusNeedsInput {
		return "waiting"
	}
	return "idle"
}

func statusLineWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok {
		return 0
	}
	width, _, err := term.GetSize(f.Fd())
	if err != nil || width <= 0 {
		return 0
	}
	return width
}

func splitTail(text string, width int) []string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if width > 0 {
			line = ansi.Truncate(line, width, "")
		}
		lines[i] = line
	}
	return lines
}

// runTrafficStatus asks the server for its traffic counters (#179) and
// prints them. This connection is an ordinary client transport, so
// broadcasts can arrive ahead of the reply; they are skipped.
func runTrafficStatus(cfg config.Config, jsonOut bool, w io.Writer) error {
	conn, err := net.Dial("unix", cfg.Socket)
	if err != nil {
		return fmt.Errorf("no wideboi server running at %s: %w", cfg.Socket, err)
	}
	if err := handshakeServer(conn, cfg.Socket); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cc := transport.NewClientSocketConn(conn, 256)
	cc.RunPumps(ctx)
	cc.SendClient(ctx, protocol.MsgTrafficRequest{})

	timeout := time.After(2 * time.Second)
	for {
		select {
		case msg, ok := <-cc.ServerSendChan():
			if !ok {
				return fmt.Errorf("server closed connection before sending traffic stats")
			}
			stats, ok := msg.(protocol.MsgTrafficStats)
			if !ok {
				continue
			}
			if jsonOut {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				return enc.Encode(stats)
			}
			return formatTraffic(w, stats)
		case <-timeout:
			return fmt.Errorf("timeout waiting for traffic stats")
		}
	}
}

// formatTraffic prints one row per attached client, a departed row when
// clients have left, and a session line with uptime and timing. The
// session's encode timing sums attached and departed clients.
func formatTraffic(w io.Writer, stats protocol.MsgTrafficStats) error {
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "CLIENT\tTRANSPORT\tSECS\tUPD/S\tFULL\tROW\tSHIFT\tROWS\tRESYNC\tFAIL\tPAYLOAD\tWIRE\tB/UPD\tENC µs")
	row := func(client, transport, secs, rate string, c protocol.ClientTraffic) {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n",
			client, transport, secs, rate, c.FullUpdates, c.RowPatches, c.ShiftPatches, c.ChangedRows,
			c.ResyncRequests, c.SendFailures, c.PayloadBytes, c.WireBytes, perUpdate(c.PanePayloadBytes, c),
			avgMicros(c.Encode))
	}
	encode := stats.Departed.Encode
	for _, c := range stats.Clients {
		encode.Merge(c.Encode)
		secs := float64(c.ConnectedMillis) / 1000
		rate := 0.0
		if secs > 0 {
			rate = float64(updates(c)) / secs
		}
		row(fmt.Sprint(c.ClientID), c.Transport, fmt.Sprintf("%.1f", secs), fmt.Sprintf("%.1f", rate), c)
	}
	if stats.Departed != (protocol.ClientTraffic{}) {
		row("departed", "-", "-", "-", stats.Departed)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	session := fmt.Sprintf("uptime %.1fs | ", float64(stats.UptimeMillis)/1000)
	if stats.TimingEnabled {
		session += "render " + formatTiming(stats.Render) + " | build " + formatTiming(stats.BuildPatch) +
			" | encode " + formatTiming(encode)
	} else {
		session += "timing off (WIDEBOI_TRAFFIC_TIMING=1)"
	}
	_, err := fmt.Fprintln(w, session)
	return err
}

// updates is every pane delivery a client accepted, whatever its kind.
func updates(c protocol.ClientTraffic) uint64 {
	return c.FullUpdates + c.RowPatches + c.ShiftPatches
}

func perUpdate(bytes uint64, c protocol.ClientTraffic) uint64 {
	if n := updates(c); n > 0 {
		return bytes / n
	}
	return 0
}

// avgMicros is the mean duration in microseconds, "-" when nothing was
// timed.
func avgMicros(t protocol.TimingStat) string {
	if t.Count == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", float64(t.TotalNanos)/float64(t.Count)/1000)
}

func formatTiming(t protocol.TimingStat) string {
	var avg time.Duration
	if t.Count > 0 {
		avg = time.Duration(t.TotalNanos / t.Count)
	}
	return fmt.Sprintf("n=%d avg=%s max=%s", t.Count, avg, time.Duration(t.MaxNanos))
}
