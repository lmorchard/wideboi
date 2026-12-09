package main

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// resolvePaneArg turns a command argument into a pane ID. A numeric
// argument is taken as the ID it looks like; anything else is looked up
// as a pane label (the pane's custom title). This is the single place
// where that decision is made, so every verb that takes a pane argument
// gains label addressing the same way -- the drift that made #396 happen
// came from two hand-kept lists that had to agree.
//
// Labels are resolved lazily: the title map is fetched from the server
// only when an argument turns out not to be numeric, so the common
// numeric path costs nothing extra.
func resolvePaneArg(cfg config.Config, arg string) (int, error) {
	if id, err := strconv.Atoi(arg); err == nil && id > 0 {
		return id, nil
	}
	titles, err := fetchPaneTitles(cfg)
	if err != nil {
		return 0, fmt.Errorf("resolve pane %q: %w", arg, err)
	}
	var ids []int
	for id, title := range titles {
		if title == arg {
			ids = append(ids, id)
		}
	}
	switch len(ids) {
	case 0:
		return 0, fmt.Errorf("no pane named %q", arg)
	case 1:
		return ids[0], nil
	default:
		sort.Ints(ids)
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = strconv.Itoa(id)
		}
		return 0, fmt.Errorf("ambiguous pane name %q: panes %s", arg, strings.Join(parts, ", "))
	}
}

// isNumericPaneArg reports whether an argument to a verb whose first
// argument may be either a pane or a non-pane value (a status word, a
// match pattern) looks like a pane ID. Only then is it treated as one;
// anything else belongs to the verb's other meaning.
func isNumericPaneArg(arg string) bool {
	id, err := strconv.Atoi(arg)
	return err == nil && id > 0
}

// fetchPaneTitles asks the server for a layout snapshot and returns its
// pane title map. The snapshot already carries titles for chrome; this
// is the same exchange runStatus performs.
func fetchPaneTitles(cfg config.Config) (map[int]string, error) {
	conn, err := net.Dial("unix", cfg.Socket)
	if err != nil {
		return nil, fmt.Errorf("no wideboi server running at %s: %w", cfg.Socket, err)
	}
	defer conn.Close()
	if err := handshakeServer(conn, cfg.Socket); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cc := transport.NewClientSocketConn(conn, 256)
	cc.RunPumps(ctx)
	if !cc.SendClient(ctx, protocol.MsgStatusRequest{}) {
		return nil, fmt.Errorf("status request failed")
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg, ok := <-cc.ServerSendChan():
			if !ok {
				return nil, fmt.Errorf("server closed connection before sending state")
			}
			if snap, ok := msg.(protocol.MsgLayoutSnapshot); ok {
				return snap.PaneTitles, nil
			}
		case <-deadline:
			return nil, fmt.Errorf("timeout waiting for pane titles")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
