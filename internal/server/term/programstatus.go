package term

import (
	"encoding/base64"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lmorchard/wideboi/internal/protocol"
)

// OSC 7501, the Program Status Protocol:
// https://www.superlogical.com/rex/docs/build/program-status
//
// A program reports what it is doing -- idle, working, blocked, done, or
// error -- and the terminal keeps one record per id. wideboi maps the most
// urgent record to the pane status it already broadcasts. It does not
// display msg, title, app, kind, or progress; the protocol leaves
// presentation to the terminal and opts those keys out.
//
// The whole sequence, OSC through ST, may not exceed 4096 bytes. The
// emulator's own OSC buffer is far larger, so the cap is applied here to
// the payload x/vt hands the handler, which starts at "7501;...".
const maxOSC7501Sequence = 4096

// Per-report limits from the specification. A report that breaks one is
// discarded whole.
const (
	maxOSC7501Key          = 16
	maxOSC7501App          = 32
	maxOSC7501MsgEncoded   = 2732
	maxOSC7501MsgDecoded   = 2048
	maxOSC7501TitleEnc     = 256
	maxOSC7501TitleDecoded = 192
	maxOSC7501ID           = 128
	maxOSC7501IDSegment    = 32
	maxOSC7501IDDepth      = 8
	maxOSC7501Records      = 256
)

// osc7501SupportReply answers "OSC 7501 ; ? ST". The spec allows a terminal
// to omit states and kinds when it supports every fixed value, but listing
// them shows a program exactly what this terminal accepts.
const osc7501SupportReply = "\x1b]7501;?:states=idle,working,done,blocked,error:kinds=permission,question,auth\x1b\\"

type osc7501State uint8

const (
	osc7501Idle osc7501State = iota
	osc7501Working
	osc7501Done
	osc7501Blocked
	osc7501Error
	osc7501Clear
)

type osc7501Record struct {
	state       osc7501State
	updated     uint64
	kind        string
	app         string
	title       string
	msg         string
	progress    int
	hasProgress bool
}

// The pinned emulator handles RIS (full reset) in its own fullReset, with
// no callback or hook. These records therefore survive a full reset until a
// report replaces them, a prompt drops them, or a clear removes them. That
// is a known limit of the pinned fork, not of the protocol implementation;
// see #423.

// handleOSC7501 parses one report or feature-detection query. It always
// returns true for a 7501 payload: malformed input is discarded silently,
// as the spec requires, not logged as an unhandled sequence.
func (g *vtGrid) handleOSC7501(data []byte) bool {
	// data excludes OSC (2 bytes) and the ST terminator (2 bytes at
	// most). A longer sequence is discarded whole, including a payload
	// x/vt may have truncated.
	if len(data)+4 > maxOSC7501Sequence {
		return true
	}
	payload := string(data)
	body, ok := strings.CutPrefix(payload, "7501;")
	if !ok {
		return true
	}
	body = strings.TrimSpace(body)
	if body == "?" {
		g.replyOSC7501Support()
		return true
	}

	pairs, ok := parseOSC7501Pairs(body)
	if !ok {
		return true
	}
	state, ok := parseOSC7501State(pairs["state"])
	if !ok {
		return true
	}
	id, ok := parseOSC7501ID(pairs["id"])
	if !ok {
		return true
	}
	detail := osc7501Record{state: state}
	if v, present := pairs["app"]; present {
		detail.app = v
	}
	if v, present := pairs["kind"]; present {
		if !validOSC7501Kind(v) {
			return true
		}
		detail.kind = v
	}
	if v, present := pairs["msg"]; present {
		text, ok := decodeOSC7501Text(v, maxOSC7501MsgEncoded, maxOSC7501MsgDecoded)
		if !ok {
			return true
		}
		detail.msg = text
	}
	if v, present := pairs["title"]; present {
		text, ok := decodeOSC7501Text(v, maxOSC7501TitleEnc, maxOSC7501TitleDecoded)
		if !ok {
			return true
		}
		detail.title = text
	}
	if v, present := pairs["progress"]; present {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 100 {
			return true
		}
		detail.progress = n
		detail.hasProgress = true
	}

	g.applyOSC7501(id, detail)
	return true
}

// replyOSC7501Support writes the detection reply into the emulator's input
// pipe, which the pane's PTY writer drains.
//
// It calls the embedded Emulator directly. g.em is a SafeEmulator and its
// SendText takes se.mu, which Write already holds while parsing; using it
// here would deadlock.
func (g *vtGrid) replyOSC7501Support() {
	g.em.Emulator.SendText(osc7501SupportReply)
}

// parseOSC7501Pairs reads the report body: key=value pairs separated by
// ':'. A malformed pair is skipped and the rest still apply. A repeated
// key takes its last value.
//
// The false return means the whole report is invalid, not just one pair.
// That covers the per-report limits on key and app length, and an id that
// is present but malformed: skipping it would silently address the root
// record, which the spec forbids.
func parseOSC7501Pairs(body string) (map[string]string, bool) {
	pairs := make(map[string]string, 6)
	for _, raw := range strings.Split(body, ":") {
		eq := strings.IndexByte(raw, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(raw[:eq])
		value := strings.TrimSpace(raw[eq+1:])
		if len(key) > maxOSC7501Key {
			return nil, false
		}
		if key == "app" && len(value) > maxOSC7501App {
			return nil, false
		}
		if !validOSC7501Key(key) || !validOSC7501Value(value) {
			if key == "id" {
				// A malformed id must discard the report, not fall
				// back to the root record.
				return nil, false
			}
			continue
		}
		if key == "id" && value == "" {
			// The key is present but empty; that is not the grammar's
			// absent-id case, which is a report with no id key at all.
			return nil, false
		}
		pairs[key] = value
	}
	return pairs, true
}

func validOSC7501Key(key string) bool {
	if len(key) == 0 || len(key) > maxOSC7501Key {
		return false
	}
	for i := range len(key) {
		if key[i] < 'a' || key[i] > 'z' {
			return false
		}
	}
	return true
}

// validOSC7501Value enforces the spec's value character set. ':' and ';'
// are absent, so a value never needs escaping.
func validOSC7501Value(value string) bool {
	for i := range len(value) {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '.', c == ',', c == '+', c == '/', c == '=', c == '-':
		default:
			return false
		}
	}
	return true
}

func validOSC7501Kind(kind string) bool {
	switch kind {
	case "permission", "question", "auth":
		return true
	default:
		return false
	}
}

func parseOSC7501State(value string) (osc7501State, bool) {
	switch value {
	case "idle":
		return osc7501Idle, true
	case "working":
		return osc7501Working, true
	case "done":
		return osc7501Done, true
	case "blocked":
		return osc7501Blocked, true
	case "error":
		return osc7501Error, true
	case "clear":
		return osc7501Clear, true
	default:
		return 0, false
	}
}

// parseOSC7501ID validates the record path. An absent id addresses the
// root record. A malformed id is rejected rather than falling back to the
// root, which would let it overwrite the root record.
func parseOSC7501ID(id string) (string, bool) {
	if id == "" {
		return "", true
	}
	if len(id) > maxOSC7501ID {
		return "", false
	}
	segments := strings.Split(id, "/")
	if len(segments) > maxOSC7501IDDepth {
		return "", false
	}
	for _, segment := range segments {
		if !validOSC7501IDSegment(segment) {
			return "", false
		}
	}
	return id, true
}

func validOSC7501IDSegment(segment string) bool {
	if len(segment) == 0 || len(segment) > maxOSC7501IDSegment {
		return false
	}
	for i := range len(segment) {
		c := segment[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '.', c == '+', c == '-':
		default:
			return false
		}
	}
	return true
}

// decodeOSC7501Text decodes a base64 free-text value and enforces the
// encoded and decoded limits before the text can affect any record.
func decodeOSC7501Text(value string, encodedLimit, decodedLimit int) (string, bool) {
	if len(value) > encodedLimit {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		// Padding is optional in this protocol.
		decoded, err = base64.RawStdEncoding.DecodeString(value)
	}
	if err != nil || len(decoded) > decodedLimit || !utf8.Valid(decoded) {
		return "", false
	}
	for _, r := range string(decoded) {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return "", false
		}
	}
	return string(decoded), true
}

// applyOSC7501 updates the addressed record and publishes the new
// aggregate. A clear removes the record and every record beneath it; with
// no id it removes every record.
func (g *vtGrid) applyOSC7501(id string, detail osc7501Record) {
	state := detail.state
	g.programStatusMu.Lock()
	if g.programStatusRecords == nil {
		g.programStatusRecords = make(map[string]osc7501Record)
	}
	if state == osc7501Clear {
		if id == "" {
			clear(g.programStatusRecords)
		} else {
			prefix := id + "/"
			for key := range g.programStatusRecords {
				if key == id || strings.HasPrefix(key, prefix) {
					delete(g.programStatusRecords, key)
				}
			}
		}
	} else {
		if _, exists := g.programStatusRecords[id]; !exists {
			for len(g.programStatusRecords) >= maxOSC7501Records {
				g.evictOldestOSC7501Locked()
			}
		}
		g.programStatusSeq++
		detail.updated = g.programStatusSeq
		g.programStatusRecords[id] = detail
	}
	st, ok := g.osc7501AggregateLocked()
	g.programStatusMu.Unlock()

	if !ok {
		st = protocol.StatusIdle
	}
	g.status.Store(int32(st))
	// A clear with no records leaves nothing that may skip the
	// inactivity timeout. Keep the flag in step with the records.
	g.programStatusAuthoritative.Store(ok)
	// Without this latch, Status's activity heuristic would override
	// the report with Working while output is recent, because a report
	// itself is output.
	g.sawAuthoritativeStatus.Store(true)
}

func (g *vtGrid) evictOldestOSC7501Locked() {
	var oldestID string
	var oldest uint64
	for id, record := range g.programStatusRecords {
		if oldestID == "" || record.updated < oldest {
			oldestID, oldest = id, record.updated
		}
	}
	if oldestID != "" {
		delete(g.programStatusRecords, oldestID)
	}
}

// osc7501Aggregate reports the most urgent state across the records. No
// records means no program status, not idle: the caller decides what that
// implies.
func (g *vtGrid) osc7501Aggregate() (protocol.PaneStatus, bool) {
	g.programStatusMu.Lock()
	defer g.programStatusMu.Unlock()
	return g.osc7501AggregateLocked()
}

func (g *vtGrid) osc7501AggregateLocked() (protocol.PaneStatus, bool) {
	_, record, found := g.bestOSC7501Locked()
	if !found {
		return protocol.StatusIdle, false
	}
	return osc7501PaneStatus(record.state), true
}

// ProgramStatus returns the most urgent record with its presentation
// detail, plus how many child records sit beneath it.
func (g *vtGrid) ProgramStatus() protocol.PaneActivity {
	g.programStatusMu.Lock()
	defer g.programStatusMu.Unlock()
	id, record, found := g.bestOSC7501Locked()
	if !found {
		return protocol.PaneActivity{}
	}
	children := 0
	prefix := id + "/"
	for key := range g.programStatusRecords {
		if (id == "" && key != "") || (id != "" && strings.HasPrefix(key, prefix)) {
			children++
		}
	}
	return protocol.PaneActivity{
		State:       osc7501PaneStatus(record.state),
		Kind:        record.kind,
		App:         record.app,
		Title:       record.title,
		Msg:         record.msg,
		Progress:    record.progress,
		HasProgress: record.hasProgress,
		Children:    children,
	}
}

func osc7501Depth(id string) int {
	if id == "" {
		return 0
	}
	return strings.Count(id, "/") + 1
}

func (g *vtGrid) bestOSC7501Locked() (string, osc7501Record, bool) {
	var bestID string
	var best osc7501Record
	found := false
	for id, record := range g.programStatusRecords {
		prio := osc7501Priority(record.state)
		bestPrio := osc7501Priority(best.state)
		depth := osc7501Depth(id)
		bestDepth := osc7501Depth(bestID)
		if !found || prio > bestPrio ||
			(prio == bestPrio && (depth > bestDepth || (depth == bestDepth && record.updated > best.updated))) {
			bestID, best, found = id, record, true
		}
	}
	return bestID, best, found
}

// dropTransientOSC7501 removes idle, working, and blocked records. The
// shell prompt (OSC 133 A) and a finished command (OSC 133 D) end those
// states, and the prompt's own needs_input is the right pane status then.
// done and error survive both, per the protocol.
func (g *vtGrid) dropTransientOSC7501() {
	g.programStatusMu.Lock()
	defer g.programStatusMu.Unlock()
	for id, record := range g.programStatusRecords {
		if record.state == osc7501Idle || record.state == osc7501Working || record.state == osc7501Blocked {
			delete(g.programStatusRecords, id)
		}
	}
}

// clearOSC7501 removes every record at the start of a new command
// (OSC 133 C). A previous command's done or error record is stale once
// new work begins.
func (g *vtGrid) clearOSC7501() {
	g.programStatusMu.Lock()
	defer g.programStatusMu.Unlock()
	clear(g.programStatusRecords)
}

// osc7501Priority ranks states for the one status a pane can show. Blocked
// and error need the user, working is current activity, and done is a
// finished child that should not hide a still-running root. Idle is the
// fallback for a program at rest.
func osc7501Priority(state osc7501State) int {
	switch state {
	case osc7501Blocked:
		return 5
	case osc7501Error:
		return 4
	case osc7501Working:
		return 3
	case osc7501Done:
		return 2
	case osc7501Idle:
		return 1
	default:
		return 0
	}
}

func osc7501PaneStatus(state osc7501State) protocol.PaneStatus {
	switch state {
	case osc7501Working:
		return protocol.StatusWorking
	case osc7501Blocked:
		return protocol.StatusNeedsInput
	case osc7501Done:
		return protocol.StatusDone
	case osc7501Error:
		return protocol.StatusFailed
	default:
		return protocol.StatusIdle
	}
}
