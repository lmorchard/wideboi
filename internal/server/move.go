package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/lmorchard/wideboi/internal/movefd"
	"github.com/lmorchard/wideboi/internal/server/ptyx"
	"github.com/lmorchard/wideboi/internal/server/term"
)

// A pane move is one connection between two servers, carrying two
// messages each way:
//
//  1. source asks "may I send a pane?" with the metadata that lets the
//     target refuse for a real reason (no such session, stopping, id
//     collides with a pane already there).
//  2. target answers. A refusal here costs nothing: the source has not
//     detached yet, which is the whole point of asking first.
//  3. source detaches the pane and sends the snapshot plus the PTY
//     master as SCM_RIGHTS ancillary data.
//  4. target adopts, or returns the master in its refusal so the source
//     can put the pane back where it came from.
//
// The two-step shape is what makes rollback a restore rather than a
// recovery: the only window in which the pane exists detached is between
// steps 3 and 4, and the target holds the descriptor in that window.
const (
	moveHandshakeTimeout = 15 * time.Second
	moveTransferTimeout  = 30 * time.Second
)

// moveInDoubt marks a failure that happened after the deliver message
// left: the target may already own the pane's descriptor.
type moveInDoubt struct{ err error }

func (e *moveInDoubt) Error() string { return e.err.Error() }
func (e *moveInDoubt) Unwrap() error { return e.err }

// paneTransferMeta is the JSON body of both messages. Action says which
// one this is; the rest describes the pane.
type paneTransferMeta struct {
	Action string `json:"action"`
	PaneID int    `json:"pane_id"`
	PID    int    `json:"pid,omitempty"`
	Cols   int    `json:"cols,omitempty"`
	Rows   int    `json:"rows,omitempty"`
	Keep   bool   `json:"keep,omitempty"`
	After  int    `json:"after,omitempty"`
	Title  string `json:"title,omitempty"`

	HasCustomTitle bool               `json:"has_custom_title,omitempty"`
	CustomTitle    string             `json:"custom_title,omitempty"`
	Snapshot       *term.GridSnapshot `json:"snapshot,omitempty"`
}

const (
	moveActionAccept  = "accept"
	moveActionDeliver = "deliver"
)

// paneTransferReply is the answer to either message.
type paneTransferReply struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	PaneID int    `json:"pane_id,omitempty"`
}

// MoveSocketPath is where a session accepts pane transfers: beside its
// client socket, one connection per move.
func MoveSocketPath(sessionSocket string) string {
	return filepath.Join(filepath.Dir(sessionSocket), sessionBase(sessionSocket)+".move")
}

func sessionBase(sessionSocket string) string {
	base := filepath.Base(sessionSocket)
	if filepath.Ext(base) == ".sock" {
		return base[:len(base)-len(".sock")]
	}
	return base
}

// MoveListener accepts pane transfers for this session.
type MoveListener struct {
	srv  *Server
	ln   *net.UnixListener
	path string
	done chan struct{}
}

// Close stops accepting transfers and removes the socket file.
func (l *MoveListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	err := l.ln.Close()
	_ = os.Remove(l.path)
	return err
}

// ListenMove binds the session's transfer socket and serves it.
//
// The socket sits in the session directory, which the transport package
// already refuses if it is not owned by the user and private enough, so
// connecting to it is the same trust boundary as connecting to the
// session itself: same user, same directory.
func (s *Server) ListenMove(path string) (*MoveListener, error) {
	// A socket file left by a dead server would make Listen fail with
	// "address already in use" even though no one is behind it. The
	// client socket's lock file is what actually arbitrates which
	// server owns the session, so a stale transfer socket here is safe
	// to remove.
	_ = os.Remove(path)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listening for pane transfers on %s: %w", path, err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("securing %s: %w", path, err)
	}
	l := &MoveListener{srv: s, ln: ln, path: path, done: make(chan struct{})}
	go l.accept()
	return l, nil
}

func (l *MoveListener) accept() {
	for {
		conn, err := l.ln.AcceptUnix()
		if err != nil {
			return
		}
		go l.serve(conn)
	}
}

func (l *MoveListener) serve(conn *net.UnixConn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(moveTransferTimeout))

	meta, file, err := movefd.Recv(conn)
	if err != nil {
		slog.Warn("pane move: reading offer", "err", err)
		return
	}
	if file != nil {
		// Nothing is adopted until a deliver message arrives; an offer
		// carrying a descriptor is a sender that skipped the handshake.
		_ = file.Close()
		l.reply(conn, paneTransferReply{Error: "offer must not carry a descriptor"})
		return
	}
	var offer paneTransferMeta
	if err := json.Unmarshal(meta, &offer); err != nil {
		l.reply(conn, paneTransferReply{Error: "malformed offer"})
		return
	}
	if offer.Action != moveActionAccept {
		l.reply(conn, paneTransferReply{Error: fmt.Sprintf("unexpected action %q", offer.Action)})
		return
	}
	if err := l.srv.canAcceptMove(offer); err != nil {
		l.reply(conn, paneTransferReply{Error: err.Error()})
		return
	}
	if err := l.reply(conn, paneTransferReply{OK: true}); err != nil {
		return
	}

	meta, file, err = movefd.Recv(conn)
	if err != nil {
		slog.Warn("pane move: reading pane", "err", err)
		return
	}
	if file == nil {
		l.reply(conn, paneTransferReply{Error: "deliver arrived without a descriptor"})
		return
	}
	var pane paneTransferMeta
	if err := json.Unmarshal(meta, &pane); err != nil || pane.Action != moveActionDeliver {
		// The descriptor is ours now; closing it would hang up the
		// child. Send it back so the source can restore the pane.
		l.replyWithMaster(conn, paneTransferReply{Error: "malformed deliver"}, file)
		return
	}
	l.srv.adoptMovedPane(l, conn, pane, file)
}

// reply answers without a descriptor.
func (l *MoveListener) reply(conn *net.UnixConn, r paneTransferReply) error {
	body, _ := json.Marshal(r)
	if err := movefd.Send(conn, body, nil); err != nil {
		slog.Warn("pane move: replying", "err", err)
		return err
	}
	return nil
}

// replyWithMaster returns the PTY master to the sender in a refusal.
func (l *MoveListener) replyWithMaster(conn *net.UnixConn, r paneTransferReply, master *os.File) {
	body, _ := json.Marshal(r)
	if err := movefd.Send(conn, body, master); err != nil {
		// The source is gone; the child keeps running under its own
		// parent, which will reap it. Nothing here can adopt it.
		slog.Warn("pane move: returning descriptor", "err", err)
		_ = master.Close()
		return
	}
	// The source has its own descriptor back now; keeping this one open
	// would leave a second reference to the terminal in this process.
	_ = master.Close()
}

// canAcceptMove reports why this session would refuse a pane, before the
// source has committed to sending it.
func (s *Server) canAcceptMove(offer paneTransferMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stoppingLocked() {
		return errors.New("session is shutting down")
	}
	if offer.After > 0 {
		if _, ok := s.panes[offer.After]; !ok {
			return fmt.Errorf("pane %d not found in target session", offer.After)
		}
	}
	return nil
}

// adoptMovedPane installs a transferred pane. On failure it returns the
// descriptor to the source, which is the only process that can still put
// the pane back together.
func (s *Server) adoptMovedPane(l *MoveListener, conn *net.UnixConn, meta paneTransferMeta, master *os.File) {
	id, err := s.installMovedPane(&meta, master)
	if err != nil {
		slog.Warn("pane move: adopting", "err", err)
		l.replyWithMaster(conn, paneTransferReply{Error: err.Error()}, master)
		return
	}
	l.reply(conn, paneTransferReply{OK: true, PaneID: id})
}

// installMovedPane builds a pane from a transferred master and snapshot.
// It takes ownership of master on success and leaves it open on failure.
func (s *Server) installMovedPane(meta *paneTransferMeta, master *os.File) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stoppingLocked() {
		return 0, errors.New("session is shutting down")
	}
	if meta.After > 0 {
		if _, ok := s.panes[meta.After]; !ok {
			return 0, fmt.Errorf("pane %d not found in target session", meta.After)
		}
	}

	id := s.nextPaneID + 1
	ptyPane, err := ptyx.AdoptForeign(master, meta.PID, fmt.Sprintf("pty-%d", id))
	if err != nil {
		return 0, fmt.Errorf("adopting pty: %w", err)
	}
	// AdoptForeign took ownership of the descriptor.
	s.nextPaneID = id

	p := AdoptPane(id, ptyPane, term.NewVT(meta.Cols, meta.Rows), meta.Cols, meta.Rows, meta.Keep)
	p.closeGrace = s.closeGrace
	if meta.Snapshot != nil {
		if sn, ok := p.grid.(term.Snapshotter); ok {
			sn.RestoreSnapshot(meta.Snapshot)
		}
	}
	if meta.HasCustomTitle {
		p.SetCustomTitle(meta.CustomTitle)
	}
	p.SetQueryTheme(s.queryTheme)
	p.SetOnBell(func() { s.onPaneBell(id) })
	p.SetOnClipboard(func(text string) { s.onPaneClipboard(id, text) })
	p.SetOnOutput(func() { s.onPaneOutput(id) })

	s.panes[id] = p
	s.strip.AddColumn(id, meta.Cols, meta.Rows, meta.After)

	if meta.Keep {
		drained := make(chan struct{})
		p.Start(func() { close(drained) })
		go s.watchKeptPane(id, p, drained)
	} else {
		p.Start(func() { s.onPaneExit(id) })
	}
	s.startupComplete = true
	return id, nil
}

// MovePaneOut removes pane id from this session and sends it to the
// session listening at targetSocket.
//
// The pane keeps its child: the same pid runs on, the screen and
// scrollback arrive with it, and the source no longer lists it. If the
// target refuses, or dies mid-transfer, the pane comes back to this
// session rather than being lost.
func (s *Server) MovePaneOut(ctx context.Context, id int, targetSocket string, after int) (int, error) {
	if targetSocket == "" {
		return 0, errors.New("no target session")
	}

	s.mu.Lock()
	if targetSocket == s.socket {
		s.mu.Unlock()
		return 0, errors.New("source and target are the same session")
	}
	p, ok := s.panes[id]
	if !ok {
		s.mu.Unlock()
		return 0, fmt.Errorf("pane %d not found", id)
	}
	if p.isDashboard {
		s.mu.Unlock()
		return 0, fmt.Errorf("pane %d is the dashboard, not a terminal", id)
	}
	prev := 0
	for _, paneID := range s.strip.PaneIDs() {
		if paneID == id {
			break
		}
		prev = paneID
	}
	meta := paneTransferMeta{
		Action: moveActionAccept,
		PaneID: id,
		After:  after,
		PID:    p.pty.PID(),
		Keep:   p.keep,
		Title:  p.Title(),
	}
	meta.HasCustomTitle = p.hasCustomTitle
	meta.CustomTitle, _ = p.CustomTitle()

	_, _ = s.detachPaneLocked(id)
	s.resizePanesLocked()
	s.mu.Unlock()

	d, err := p.Detach()
	if err != nil {
		if d != nil {
			s.reinstallDetached(ctx, d, nil, prev)
		} else {
			s.reinstallUndetached(ctx, p, prev)
		}
		return 0, fmt.Errorf("detaching pane %d: %w", id, err)
	}
	meta.Cols, meta.Rows = d.Cols, d.Rows
	meta.Snapshot = d.Snapshot

	targetID, err := s.sendMovedPane(targetSocket, meta, d)
	if err != nil {
		var inDoubt *moveInDoubt
		if errors.As(err, &inDoubt) {
			// The pane was sent and the answer was lost. The target may
			// own the descriptor now, so restoring here would put two
			// readers on one PTY and split the child's output. Report
			// the uncertainty instead of claiming the pane back.
			slog.Error("pane move state unknown", "paneID", id, "target", targetSocket, "err", err)
			return 0, err
		}
		s.reinstallDetached(ctx, d, nil, prev)
		return 0, err
	}

	// A client waiting on this pane's output or status was waiting on a
	// pane that no longer exists here; the transfer succeeded, so the
	// pane will not produce more output in this session.
	drainAnswered(s.finishWaiters(id, p))

	if !p.isDashboard {
		s.publishPaneClosed(id)
	}
	s.broadcastLayout(ctx)
	slog.Info("pane moved", "paneID", id, "target", targetSocket, "targetPaneID", targetID, "pid", d.PID)
	return targetID, nil
}

// sendMovedPane runs the two-step transfer. It returns the target's pane
// id, or an error whose effect is that the source restores the pane.
func (s *Server) sendMovedPane(targetSocket string, meta paneTransferMeta, d *DetachedPane) (int, error) {
	conn, err := net.DialTimeout("unix", targetSocket, moveHandshakeTimeout)
	if err != nil {
		return 0, fmt.Errorf("connecting to target session: %w", err)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		conn.Close()
		return 0, errors.New("target socket is not a unix socket")
	}
	defer uc.Close()

	_ = uc.SetDeadline(time.Now().Add(moveTransferTimeout))
	offer, err := json.Marshal(meta)
	if err != nil {
		return 0, err
	}
	if err := movefd.Send(uc, offer, nil); err != nil {
		return 0, fmt.Errorf("offering pane: %w", err)
	}
	var reply paneTransferReply
	if err := recvReply(uc, &reply); err != nil {
		return 0, fmt.Errorf("waiting for the target's answer: %w", err)
	}
	if !reply.OK {
		return 0, fmt.Errorf("target refused the pane: %s", reply.Error)
	}

	deliver := meta
	deliver.Action = moveActionDeliver
	body, err := json.Marshal(deliver)
	if err != nil {
		return 0, err
	}
	if len(body) > movefd.MaxMeta {
		return 0, fmt.Errorf("pane state is %d bytes, over the %d limit", len(body), movefd.MaxMeta)
	}
	if err := movefd.Send(uc, body, d.Master()); err != nil {
		return 0, fmt.Errorf("sending pane: %w", err)
	}

	reply = paneTransferReply{}
	returned, err := recvReplyWithMaster(uc, &reply)
	if err != nil {
		return 0, &moveInDoubt{err: fmt.Errorf("waiting for the target's receipt: %w", err)}
	}
	if !reply.OK {
		// The target handed the master back; put the pane together
		// again here. A refusal without a descriptor means the
		// target never took ownership, so the source still has it.
		if returned != nil {
			s.reinstallDetached(context.Background(), d, returned, meta.After)
		}
		if reply.Error == "" {
			reply.Error = "target refused the pane"
		}
		return 0, fmt.Errorf("target refused the pane: %s", reply.Error)
	}
	// The descriptor was passed, not moved: this process still holds a
	// reference to it, and a reference left open here would keep the
	// terminal from hanging up when the target eventually closes its
	// own. Drop ours now that the target has one.
	if m := d.Master(); m != nil {
		_ = m.Close()
	}
	return reply.PaneID, nil
}

func recvReply(conn *net.UnixConn, out *paneTransferReply) error {
	body, file, err := movefd.Recv(conn)
	if err != nil {
		return err
	}
	if file != nil {
		_ = file.Close()
	}
	return json.Unmarshal(body, out)
}

func recvReplyWithMaster(conn *net.UnixConn, out *paneTransferReply) (*os.File, error) {
	body, file, err := movefd.Recv(conn)
	if err != nil {
		if file != nil {
			_ = file.Close()
		}
		return nil, err
	}
	if err := json.Unmarshal(body, out); err != nil {
		if file != nil {
			_ = file.Close()
		}
		return nil, err
	}
	return file, nil
}

// reinstallDetached puts a detached pane back into this session after a
// failed transfer. fd carries the master when the target returned it;
// otherwise the pane still holds its own.
func (s *Server) reinstallDetached(ctx context.Context, d *DetachedPane, fd *os.File, after int) {
	if s == nil || d == nil {
		return
	}
	master := d.Master()
	if fd != nil {
		master = fd
		// The returned descriptor is the target's copy of the same
		// terminal; ours is a separate descriptor to the same file
		// description, so it must not stay open beside it.
		if own := d.Master(); own != nil && own != fd {
			_ = own.Close()
		}
	}
	if err := d.pty.RestoreMaster(master); err != nil {
		slog.Error("restoring a detached pane", "paneID", d.ID, "err", err)
		return
	}
	meta := &paneTransferMeta{
		Cols:           d.Cols,
		Rows:           d.Rows,
		Keep:           d.Keep,
		After:          after,
		HasCustomTitle: d.hasCustomTitle,
		CustomTitle:    d.customTitle,
		Snapshot:       d.Snapshot,
		PID:            d.PID,
	}
	id, err := s.installExistingPane(meta, d.pty, d.ID)
	if err != nil {
		slog.Error("reinstalling a detached pane", "paneID", d.ID, "err", err)
		return
	}
	s.broadcastLayout(ctx)
	slog.Info("pane restored after a refused move", "paneID", id)
}

// reinstallUndetached puts back a pane whose detach failed before the
// master left it.
func (s *Server) reinstallUndetached(ctx context.Context, p *Pane, after int) {
	if p == nil {
		return
	}
	s.mu.Lock()
	s.panes[p.id] = p
	s.strip.AddColumn(p.id, p.cols, p.rows, after)
	s.mu.Unlock()

	// The pumps never stopped: a detach that failed before the master
	// left the pane leaves its reader blocked in Read on that master.
	// Starting them again would put two readers on one descriptor and
	// split the child's output between them.
	p.detached.Store(false)
	s.broadcastLayout(ctx)
}

// installExistingPane registers a pane that keeps its original id and
// pty. The detached path needs this because the id is what clients and
// waiters know the pane by; only a transfer into a different session
// needs a fresh one.
func (s *Server) installExistingPane(meta *paneTransferMeta, ptyPane *ptyx.Pane, id int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stoppingLocked() {
		return 0, errors.New("session is shutting down")
	}
	p := AdoptPane(id, ptyPane, term.NewVT(meta.Cols, meta.Rows), meta.Cols, meta.Rows, meta.Keep)
	p.closeGrace = s.closeGrace
	if meta.Snapshot != nil {
		if sn, ok := p.grid.(term.Snapshotter); ok {
			sn.RestoreSnapshot(meta.Snapshot)
		}
	}
	if meta.HasCustomTitle {
		p.SetCustomTitle(meta.CustomTitle)
	}
	p.SetQueryTheme(s.queryTheme)
	p.SetOnBell(func() { s.onPaneBell(id) })
	p.SetOnClipboard(func(text string) { s.onPaneClipboard(id, text) })
	p.SetOnOutput(func() { s.onPaneOutput(id) })

	s.panes[id] = p
	s.strip.AddColumn(id, meta.Cols, meta.Rows, meta.After)
	if meta.Keep {
		drained := make(chan struct{})
		p.Start(func() { close(drained) })
		go s.watchKeptPane(id, p, drained)
	} else {
		p.Start(func() { s.onPaneExit(id) })
	}
	return id, nil
}

// moveSocketPathBeside names another session's transfer socket from this
// server's own socket path. Sessions named by -L sit in one directory,
// and a session started with an explicit socket path keeps its
// neighbours there too, so the target is a sibling rather than
// something looked up in a global location.
func moveSocketPathBeside(sessionSocket, targetSession string) string {
	return filepath.Join(filepath.Dir(sessionSocket), targetSession+".move")
}
