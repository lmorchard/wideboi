package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/lmorchard/wideboi/internal/config"
	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server"
	"github.com/lmorchard/wideboi/internal/transport"
)

// listSessions names the live sessions in dir, sorted: the *.sock files
// with valid session names that answer a dial. A socket nobody answers
// is a dead server's leftover. It is skipped, not removed; the next
// server to bind that name reclaims it under the lock.
func listSessions(dir string) ([]string, error) {
	socks, err := filepath.Glob(filepath.Join(dir, "*.sock"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, sock := range socks { // Glob sorts
		name := strings.TrimSuffix(filepath.Base(sock), ".sock")
		if !config.ValidSessionName(name) { // only what -L can address
			continue
		}
		conn, err := net.DialTimeout("unix", sock, time.Second)
		if err != nil {
			continue
		}
		conn.Close()
		names = append(names, name)
	}
	return names, nil
}

// resumableCheckpoint reports the checkpoint session name can be
// rebuilt from. The error names what is wrong with a checkpoint that
// exists but will not do; ok is false then, because a layout we cannot
// trust is worse than a fresh one.
func resumableCheckpoint(name string) (server.Checkpoint, bool, error) {
	var cp server.Checkpoint
	path := config.SessionCheckpointPath(name)
	if path == "" {
		return cp, false, nil
	}
	cp, found, err := server.ReadCheckpoint(path)
	switch {
	case err != nil:
		return cp, false, fmt.Errorf("reading checkpoint %s: %w", path, err)
	case !found:
		return cp, false, nil
	case cp.Session != name:
		return cp, false, fmt.Errorf("checkpoint %s names session %q", path, cp.Session)
	}
	if err := cp.Validate(); err != nil {
		return cp, false, fmt.Errorf("checkpoint %s: %w", path, err)
	}
	return cp, true, nil
}

// resumableSessions names the sessions that are not running but left a
// checkpoint a later attach would resurrect, sorted.
func resumableSessions(dir string) []string {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil
	}
	var names []string
	for _, f := range files { // Glob sorts
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		if !config.ValidSessionName(name) {
			continue
		}
		if _, ok, _ := resumableCheckpoint(name); ok {
			names = append(names, name)
		}
	}
	return names
}

// resumeArgs is the server argument list for a session that has a
// checkpoint: the user's own flags, plus the internal flag that tells
// the server to rebuild from it.
func resumeArgs(user []string) []string {
	return append([]string{"--resume-checkpoint"}, user...)
}

// resumeFromCheckpoint rebuilds srv's layout from the session's saved
// checkpoint. The server calls it after its own start, so the restore
// happens where panes are actually spawned.
func resumeFromCheckpoint(srv *server.Server, name string) error {
	cp, ok, err := resumableCheckpoint(name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no checkpoint for session %q", name)
	}
	return server.RestoreCheckpoint(srv, cp)
}

// sessionInfo is what `wideboi ls` reports about one live session.
type sessionInfo struct {
	clients int
	web     *protocol.MsgWebServerControlResponse
}

// querySession asks the server at sock how many clients are attached
// and whether its web server is up. The same exchange as runStatus: a
// status request answered by a layout snapshot, and a web status
// request answered by a control response.
func querySession(sock string) (sessionInfo, error) {
	conn, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return sessionInfo{}, err
	}
	defer conn.Close()
	if err := handshakeServer(conn, sock); err != nil {
		return sessionInfo{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cc := transport.NewClientSocketConn(conn, 256)
	cc.RunPumps(ctx)
	if !cc.SendClient(ctx, protocol.MsgStatusRequest{}) ||
		!cc.SendClient(ctx, protocol.MsgWebServerControlRequest{Action: protocol.WebServerActionStatus}) {
		return sessionInfo{}, fmt.Errorf("status request to %s failed", sock)
	}
	var info sessionInfo
	haveSnap := false
	for !haveSnap || info.web == nil {
		select {
		case msg, ok := <-cc.ServerSendChan():
			if !ok {
				return sessionInfo{}, fmt.Errorf("%s closed before sending state", sock)
			}
			switch m := msg.(type) {
			case protocol.MsgLayoutSnapshot:
				info.clients, haveSnap = m.AttachedClients, true
			case protocol.MsgWebServerControlResponse:
				info.web = &m
			}
		case <-ctx.Done():
			return sessionInfo{}, ctx.Err()
		}
	}
	return info, nil
}

// describeClients is the state column of `wideboi ls`.
func describeClients(n int) string {
	switch n {
	case 0:
		return "detached"
	case 1:
		return "1 client"
	default:
		return fmt.Sprintf("%d clients", n)
	}
}

// describeWeb is the web column of `wideboi ls`: where the session's
// web server listens. Built from Addr, never from URL -- URL carries
// the auth token, and ls output lands in scrollback.
func describeWeb(web *protocol.MsgWebServerControlResponse) string {
	if web == nil || !web.Running || web.Addr == "" {
		return "-"
	}
	scheme := "http"
	if web.TLSEnabled {
		scheme = "https"
	}
	return scheme + "://" + web.Addr
}

// writeSessionList prints each live session in dir with its state and
// web address, then each session that is gone but resurrectable from
// checkpointDir. A session that will not say -- a server from another
// protocol version, say -- is still listed, with ? for what it would
// not tell.
func writeSessionList(w io.Writer, dir, checkpointDir string) error {
	names, err := listSessions(dir)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 8, 2, ' ', 0)
	live := make(map[string]bool, len(names))
	for _, n := range names {
		live[n] = true
		info, err := querySession(filepath.Join(dir, n+".sock"))
		if err != nil {
			fmt.Fprintf(tw, "%s\t?\t?\n", n)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", n, describeClients(info.clients), describeWeb(info.web))
	}
	for _, n := range resumableSessions(checkpointDir) {
		if live[n] {
			continue
		}
		fmt.Fprintf(tw, "%s\t[dead, resurrectable]\t-\n", n)
	}
	return tw.Flush()
}

// runList prints the live sessions, one per line with their state and
// web address: `wideboi ls`.
func runList(w io.Writer) error {
	return writeSessionList(w, config.SessionDir(), filepath.Join(config.StateDir(), "sessions"))
}

// runForget deletes a session's checkpoint, so the next attach starts a
// new layout instead of resurrecting the old one. A live session is
// refused: its server would write the checkpoint straight back.
func runForget(cfg config.Config, args []string, w io.Writer) error {
	if len(args) > 1 {
		return errors.New("usage: wideboi forget [session]")
	}
	name := cfg.Session
	if len(args) == 1 {
		name = args[0]
	}
	if name == "" {
		return errors.New("forget needs a session name: wideboi forget <name>")
	}
	if !config.ValidSessionName(name) {
		return fmt.Errorf("invalid session name %q", name)
	}
	path := config.SessionCheckpointPath(name)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(w, "%s: no checkpoint to forget\n", name)
		return nil
	}
	sock := config.SessionSocketPath(name)
	if conn, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
		conn.Close()
		return fmt.Errorf("session %q is running; end it with 'wideboi -L %s kill-session' first", name, name)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("removing checkpoint %s: %w", path, err)
	}
	fmt.Fprintf(w, "%s: checkpoint removed\n", name)
	slog.Info("forgotten session checkpoint", "session", name, "path", path)
	return nil
}
