package server

import (
	"strings"
	"sync"
	"testing"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/server/term"
)

// screenGrid is a statusGrid whose screen text the test controls. It lets
// the send handler's hash gate and settle window be exercised without a
// PTY: Pane.Write is a no-op without a pty, so the test moves the screen
// the way an echoing child would.
type screenGrid struct {
	*statusGrid
	mu   sync.Mutex
	text string
}

func newScreenGrid(text string) *screenGrid {
	return &screenGrid{statusGrid: newStatusGrid(protocol.StatusIdle), text: text}
}

func (g *screenGrid) setText(text string) {
	g.mu.Lock()
	g.text = text
	g.mu.Unlock()
}

func (g *screenGrid) DumpText(bool, int, int, int, bool) (string, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.text, strings.Count(g.text, "\n") + 1
}

func newScreenPane(g *screenGrid) *Pane {
	return &Pane{id: 1, grid: g, cols: 80, rows: 24}
}

func TestScreenHashIsStableAcrossReads(t *testing.T) {
	// A real VT, because wrapping is the grid's job and the point of the
	// check is that the serialized text hashes the same way every read.
	g := term.NewVT(20, 5)
	_, _ = g.Write([]byte("abcdefghijklmnopqrstuvwxyz0123456789 that wraps at the pane edge\r\nsecond line"))
	p := &Pane{id: 1, grid: g}

	first := p.ScreenHash()
	for range 5 {
		if got := p.ScreenHash(); got != first {
			t.Fatalf("hash changed between reads of an unchanged pane: %q then %q", first, got)
		}
	}
	_, _ = g.Write([]byte("\r\nmore"))
	if p.ScreenHash() == first {
		t.Fatal("hash did not change after the screen changed")
	}
}

func TestSendRefusesAStaleScreenHash(t *testing.T) {
	g := newScreenGrid("Do you want to proceed?\n1. Yes\n2. No")
	s := &Server{panes: map[int]*Pane{1: newScreenPane(g)}}

	eff := s.handleSendInputRequestLocked(nil, protocol.MsgSendInputRequest{
		PaneID:           1,
		Data:             []byte("1"),
		ExpectScreenHash: "deadbeefdeadbeef",
	})
	if eff.sendResp == nil {
		t.Fatal("no response for a refused send")
	}
	if eff.sendConfirm != nil {
		t.Fatal("a refused send went on to settle")
	}
	if eff.sendResp.Error == "" || !strings.Contains(eff.sendResp.Error, "screen changed") {
		t.Fatalf("error = %q, want a screen-changed refusal", eff.sendResp.Error)
	}
	if eff.sendResp.ScreenHash != newScreenPane(g).ScreenHash() {
		t.Fatalf("refusal hash = %q, want the current %q", eff.sendResp.ScreenHash, newScreenPane(g).ScreenHash())
	}
	if !strings.Contains(eff.sendResp.Tail, "Do you want to proceed?") {
		t.Fatalf("refusal tail = %q, want the pane's question", eff.sendResp.Tail)
	}
}

func TestSendMatchingHashAppliesAndSettles(t *testing.T) {
	g := newScreenGrid("Do you want to proceed?")
	p := newScreenPane(g)
	s := &Server{panes: map[int]*Pane{1: p}}

	eff := s.handleSendInputRequestLocked(nil, protocol.MsgSendInputRequest{
		PaneID:           1,
		Data:             []byte("1"),
		ExpectScreenHash: p.ScreenHash(),
	})
	if eff.sendResp != nil {
		t.Fatalf("send with a matching hash answered before settling: %+v", *eff.sendResp)
	}
	if eff.sendConfirm == nil {
		t.Fatal("send with a matching hash did not schedule a settle")
	}

	// The child answers and repaints: the screen moves.
	g.setText("Running the command...")
	resp := eff.sendConfirm.await()
	if !resp.Changed {
		t.Fatal("changed = false after the screen moved")
	}
	if resp.ScreenHash != newScreenPane(g).ScreenHash() {
		t.Fatalf("settled hash = %q, want the current %q", resp.ScreenHash, newScreenPane(g).ScreenHash())
	}
}

func TestSendIgnoredKeysReportChangedFalse(t *testing.T) {
	g := newScreenGrid("Do you want to proceed?")
	p := newScreenPane(g)
	s := &Server{panes: map[int]*Pane{1: p}}

	eff := s.handleSendInputRequestLocked(nil, protocol.MsgSendInputRequest{
		PaneID:           1,
		Data:             []byte("\r"),
		ExpectScreenHash: p.ScreenHash(),
	})
	if eff.sendConfirm == nil {
		t.Fatal("send did not schedule a settle")
	}
	// The pane ignores the keys: nothing moves.
	resp := eff.sendConfirm.await()
	if resp.Changed {
		t.Fatal("changed = true although the screen never moved")
	}
}

func TestSendWithoutExpectedHashAnswersImmediately(t *testing.T) {
	g := newScreenGrid("prompt")
	s := &Server{panes: map[int]*Pane{1: newScreenPane(g)}}

	eff := s.handleSendInputRequestLocked(nil, protocol.MsgSendInputRequest{PaneID: 1, Data: []byte("x")})
	if eff.sendConfirm != nil {
		t.Fatal("an unverified send waited to settle")
	}
	if eff.sendResp == nil || eff.sendResp.Error != "" {
		t.Fatalf("response = %+v, want a plain success", eff.sendResp)
	}
	if eff.sendResp.ScreenHash == "" {
		t.Fatal("response carries no screen hash")
	}
}

func TestStatusAnswerCarriesScreenHashes(t *testing.T) {
	g := newScreenGrid("a pane's screen")
	p := newScreenPane(g)
	s := &Server{panes: map[int]*Pane{1: p}}

	hashes := s.paneScreenHashesLocked()
	if hashes[1] != p.ScreenHash() {
		t.Fatalf("status hash = %q, want %q", hashes[1], p.ScreenHash())
	}
}
