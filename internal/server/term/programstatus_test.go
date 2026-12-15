package term

import (
	"encoding/base64"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lmorchard/wideboi/internal/protocol"
)

func writeOSC7501(t *testing.T, g Grid, body string) {
	t.Helper()
	if _, err := g.Write([]byte("\x1b]7501;" + body + "\x07")); err != nil {
		t.Fatalf("Write(%q): %v", body, err)
	}
}

func waitOSC7501Status(t *testing.T, g Grid, want protocol.PaneStatus, ceiling time.Duration) {
	t.Helper()
	deadline := time.Now().Add(ceiling)
	for time.Now().Before(deadline) {
		if got := g.Status(); got == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Status() = %v, want %v", g.Status(), want)
}

func TestOSC7501StatesDrivePaneStatus(t *testing.T) {
	cases := []struct {
		name  string
		state string
		want  protocol.PaneStatus
	}{
		{"idle", "idle", protocol.StatusIdle},
		{"working", "working", protocol.StatusWorking},
		{"blocked", "blocked", protocol.StatusNeedsInput},
		{"done", "done", protocol.StatusDone},
		{"error", "error", protocol.StatusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewVT(20, 5)
			defer g.Close()
			writeOSC7501(t, g, "state="+tc.state)
			if got := g.Status(); got != tc.want {
				t.Errorf("Status() after state=%s = %v, want %v", tc.state, got, tc.want)
			}
		})
	}
}

func TestOSC7501RetainsDetail(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()
	title := base64.StdEncoding.EncodeToString([]byte("Deploy"))
	msg := base64.StdEncoding.EncodeToString([]byte("Waiting for approval"))
	writeOSC7501(t, g, "state=blocked:id=deploy:kind=permission:app=terraform:title="+title+":msg="+msg+":progress=42")
	writeOSC7501(t, g, "state=done:id=deploy/us")
	a := g.(*vtGrid).ProgramStatus()
	if a.State != protocol.StatusNeedsInput || a.Kind != "permission" || a.App != "terraform" {
		t.Errorf("state/kind/app = %v/%q/%q", a.State, a.Kind, a.App)
	}
	if a.Title != "Deploy" || a.Msg != "Waiting for approval" || !a.HasProgress || a.Progress != 42 {
		t.Errorf("detail = %+v", a)
	}
	if a.Children != 1 {
		t.Errorf("children = %d, want 1", a.Children)
	}
}

func TestOSC7501RootChildrenAndDepthTieBreak(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()
	writeOSC7501(t, g, "state=working")
	writeOSC7501(t, g, "state=done:id=build")
	a := g.(*vtGrid).ProgramStatus()
	if a.State != protocol.StatusWorking {
		t.Fatalf("state = %v, want working (the root outranks done)", a.State)
	}
	if a.Children != 1 {
		t.Fatalf("root children = %d, want 1", a.Children)
	}

	g2 := NewVT(20, 5)
	defer g2.Close()
	childMsg := base64.StdEncoding.EncodeToString([]byte("child"))
	rootMsg := base64.StdEncoding.EncodeToString([]byte("root"))
	writeOSC7501(t, g2, "state=working:id=build:msg="+childMsg)
	writeOSC7501(t, g2, "state=working:msg="+rootMsg)
	if got := g2.(*vtGrid).ProgramStatus().Msg; got != "child" {
		t.Fatalf("tie-break message = %q, want the deeper child", got)
	}
}

func TestOSC7501AcceptsSTTerminator(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()
	if _, err := g.Write([]byte("\x1b]7501;state=done\x1b\\")); err != nil {
		t.Fatal(err)
	}
	if got := g.Status(); got != protocol.StatusDone {
		t.Errorf("Status() = %v, want %v", got, protocol.StatusDone)
	}
}

func TestOSC7501FeatureDetectionReply(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	replies := make(chan string, 1)
	go func() {
		buf := make([]byte, 256)
		n, err := g.Read(buf)
		if err != nil {
			return
		}
		replies <- string(buf[:n])
	}()

	writeOSC7501(t, g, "?")

	select {
	case got := <-replies:
		if want := osc7501SupportReply; got != want {
			t.Errorf("reply = %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the OSC 7501 feature-detection reply")
	}
}

func TestOSC7501ReportSendsNoReply(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	// A read on the reply pipe would block, so close the emulator after
	// the report and require the pending read to fail instead of
	// returning bytes.
	read := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := g.Read(buf)
		read <- buf[:n]
	}()

	writeOSC7501(t, g, "state=working")
	_ = g.Close()

	select {
	case got := <-read:
		if len(got) != 0 {
			t.Fatalf("a report produced reply bytes: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read did not return after Close")
	}
}

func TestOSC7501RejectsInvalidReportsWhole(t *testing.T) {
	longMessage := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("m", maxOSC7501MsgDecoded+1)))
	controlMessage := base64.StdEncoding.EncodeToString([]byte("ok\nnot really"))
	invalidUTF8 := base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})
	longTitle := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("t", maxOSC7501TitleDecoded+1)))
	deepID := strings.Join([]string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}, "/")

	cases := []struct {
		name string
		body string
	}{
		{"missing state", "id=build"},
		{"unknown state", "state=starting"},
		{"empty state", "state="},
		{"invalid base64 message", "state=done:msg=a"},
		{"control character in message", "state=done:msg=" + controlMessage},
		{"invalid UTF-8 message", "state=done:msg=" + invalidUTF8},
		{"decoded message over limit", "state=done:msg=" + longMessage},
		{"encoded message over limit", "state=done:msg=" + strings.Repeat("A", maxOSC7501MsgEncoded+1)},
		{"title over limit", "state=done:title=" + longTitle},
		{"id with empty segment", "state=done:id=build//test"},
		{"id with invalid byte", "state=done:id=worker@1"},
		{"empty id", "state=done:id="},
		{"clear with invalid id must not clear root", "state=clear:id=worker@1"},
		{"clear with empty id must not clear root", "state=clear:id="},
		{"app over limit", "state=done:app=" + strings.Repeat("a", maxOSC7501App+1)},
		{"key over limit", "state=done:" + strings.Repeat("k", maxOSC7501Key+1) + "=1"},
		{"id deeper than limit", "state=done:id=" + deepID},
		{"id segment over limit", "state=done:id=" + strings.Repeat("a", maxOSC7501IDSegment+1)},
		{"id total over limit", "state=done:id=" + strings.Join([]string{
			strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32),
			strings.Repeat("d", 32), strings.Repeat("e", 32),
		}, "/")},
		{"sequence over limit", "state=done:" + strings.Repeat("x=1:", 2000)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewVT(20, 5)
			defer g.Close()

			writeOSC7501(t, g, "state=blocked:kind=permission")
			if got := g.Status(); got != protocol.StatusNeedsInput {
				t.Fatalf("setup Status() = %v, want %v", got, protocol.StatusNeedsInput)
			}

			writeOSC7501(t, g, tc.body)
			if got := g.Status(); got != protocol.StatusNeedsInput {
				t.Errorf("invalid report %q changed status to %v, want %v", tc.body, got, protocol.StatusNeedsInput)
			}

			// The parser must keep working after a discarded report.
			writeOSC7501(t, g, "state=done")
			if got := g.Status(); got != protocol.StatusDone {
				t.Errorf("valid report after %q = %v, want %v", tc.name, got, protocol.StatusDone)
			}
		})
	}
}

func TestOSC7501SkipsMalformedPairsAndUnknownKeys(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	writeOSC7501(t, g, "junk:state=done:unknown=value")
	if got := g.Status(); got != protocol.StatusDone {
		t.Errorf("Status() = %v, want %v", got, protocol.StatusDone)
	}
}

func TestOSC7501RepeatedKeyLastWins(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	writeOSC7501(t, g, "state=idle:state=error")
	if got := g.Status(); got != protocol.StatusFailed {
		t.Errorf("Status() = %v, want %v", got, protocol.StatusFailed)
	}
}

func TestOSC7501AcceptsValidFreeText(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	msg := base64.RawStdEncoding.EncodeToString([]byte("Apply 3 to add?"))
	title := base64.StdEncoding.EncodeToString([]byte("Terraform"))
	writeOSC7501(t, g, "state=blocked:kind=permission:app=terraform:title="+title+":msg="+msg)
	if got := g.Status(); got != protocol.StatusNeedsInput {
		t.Errorf("Status() = %v, want %v", got, protocol.StatusNeedsInput)
	}
}

func TestOSC7501RecordsAggregateAndClear(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	writeOSC7501(t, g, "state=working")
	writeOSC7501(t, g, "state=blocked:id=build")
	if got := g.Status(); got != protocol.StatusNeedsInput {
		t.Fatalf("root working + child blocked = %v, want %v", got, protocol.StatusNeedsInput)
	}

	writeOSC7501(t, g, "state=done:id=build/test")
	writeOSC7501(t, g, "state=clear:id=build")
	if got := g.Status(); got != protocol.StatusWorking {
		t.Errorf("after clearing build and its child = %v, want %v", got, protocol.StatusWorking)
	}

	writeOSC7501(t, g, "state=working:id=other")
	writeOSC7501(t, g, "state=clear:id=buil")
	if got := g.Status(); got != protocol.StatusWorking {
		t.Errorf("clear of a non-matching prefix = %v, want %v", got, protocol.StatusWorking)
	}

	writeOSC7501(t, g, "state=clear")
	if got := g.Status(); got != protocol.StatusIdle {
		t.Errorf("after clearing every record = %v, want %v", got, protocol.StatusIdle)
	}
}

func TestOSC7501AggregatePriority(t *testing.T) {
	cases := []struct {
		name   string
		bodies []string
		want   protocol.PaneStatus
	}{
		{"error outranks done", []string{"state=done:id=a", "state=error:id=b"}, protocol.StatusFailed},
		{"blocked outranks error", []string{"state=error:id=a", "state=blocked:id=b"}, protocol.StatusNeedsInput},
		{"working outranks a finished child", []string{"state=done:id=b", "state=working:id=a"}, protocol.StatusWorking},
		{"working outranks idle", []string{"state=idle:id=a", "state=working:id=b"}, protocol.StatusWorking},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewVT(20, 5)
			defer g.Close()
			for _, body := range tc.bodies {
				writeOSC7501(t, g, body)
			}
			if got := g.Status(); got != tc.want {
				t.Errorf("Status() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOSC7501ReportReplacesRecord(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	writeOSC7501(t, g, "state=working:id=build")
	writeOSC7501(t, g, "state=idle:id=build")
	if got := g.Status(); got != protocol.StatusIdle {
		t.Errorf("Status() = %v, want %v", got, protocol.StatusIdle)
	}
}

func TestOSC7501RecordCapEvictsLeastRecentlyUpdated(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()
	grid := g.(*vtGrid)

	for i := range maxOSC7501Records + 1 {
		writeOSC7501(t, g, "state=working:id=r"+strconv.Itoa(i))
	}

	grid.programStatusMu.Lock()
	defer grid.programStatusMu.Unlock()
	if got := len(grid.programStatusRecords); got != maxOSC7501Records {
		t.Fatalf("record count = %d, want %d", got, maxOSC7501Records)
	}
	if _, ok := grid.programStatusRecords["r0"]; ok {
		t.Error("least recently updated record r0 survived the cap")
	}
	if _, ok := grid.programStatusRecords["r256"]; !ok {
		t.Error("newest record r256 is missing")
	}
}

func TestOSC7501PromptDropsTransientRecords(t *testing.T) {
	cases := []struct {
		name string
		body string
		want protocol.PaneStatus
	}{
		{"idle ends at the prompt", "state=idle", protocol.StatusNeedsInput},
		{"working ends at the prompt", "state=working", protocol.StatusNeedsInput},
		{"blocked ends at the prompt", "state=blocked:kind=question", protocol.StatusNeedsInput},
		{"done survives the prompt", "state=done", protocol.StatusDone},
		{"error survives the prompt", "state=error", protocol.StatusFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewVT(20, 5)
			defer g.Close()

			writeOSC7501(t, g, tc.body)
			if _, err := g.Write([]byte("\x1b]133;A\x07")); err != nil {
				t.Fatal(err)
			}
			if got := g.Status(); got != tc.want {
				t.Errorf("Status() after OSC 133 A = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOSC7501NewCommandClearsRecords(t *testing.T) {
	g := NewVT(20, 5)
	defer g.Close()

	writeOSC7501(t, g, "state=done")
	if _, err := g.Write([]byte("\x1b]133;C\x07")); err != nil {
		t.Fatal(err)
	}
	if got := g.Status(); got != protocol.StatusWorking {
		t.Fatalf("Status() after OSC 133 C = %v, want %v", got, protocol.StatusWorking)
	}

	grid := g.(*vtGrid)
	grid.programStatusMu.Lock()
	defer grid.programStatusMu.Unlock()
	if len(grid.programStatusRecords) != 0 {
		t.Errorf("records after OSC 133 C = %d, want 0", len(grid.programStatusRecords))
	}
}

func TestOSC7501ClearReleasesAuthoritativeTimeout(t *testing.T) {
	g := NewVTWithTimeouts(20, 5, 40*time.Millisecond, 40*time.Millisecond)
	defer g.Close()
	grid := g.(*vtGrid)

	writeOSC7501(t, g, "state=working")
	if !grid.programStatusAuthoritative.Load() {
		t.Fatal("working report did not become authoritative")
	}
	writeOSC7501(t, g, "state=clear")
	if got := g.Status(); got != protocol.StatusIdle {
		t.Fatalf("Status() after clear = %v, want %v", got, protocol.StatusIdle)
	}
	if grid.programStatusAuthoritative.Load() {
		t.Fatal("a clear that removed every record stayed authoritative")
	}
}

func TestOSC7501WorkingDoesNotTimeOut(t *testing.T) {
	const inactivity = 40 * time.Millisecond
	g := NewVTWithTimeouts(20, 5, inactivity, inactivity)
	defer g.Close()

	writeOSC7501(t, g, "state=working")
	time.Sleep(3 * inactivity)
	if got := g.Status(); got != protocol.StatusWorking {
		t.Fatalf("silent OSC 7501 working = %v, want %v", got, protocol.StatusWorking)
	}

	// OSC 133 working still uses the inactivity fallback.
	if _, err := g.Write([]byte("\x1b]133;C\x07")); err != nil {
		t.Fatal(err)
	}
	waitOSC7501Status(t, g, protocol.StatusInterrupted, 2*time.Second)
}

func TestOSC7501DoesNotDisableOSC9Timeout(t *testing.T) {
	const inactivity = 40 * time.Millisecond
	g := NewVTWithTimeouts(20, 5, inactivity, inactivity)
	defer g.Close()

	writeOSC7501(t, g, "state=working")
	if _, err := g.Write([]byte("\x1b]9;4;3;\x07")); err != nil {
		t.Fatal(err)
	}
	waitOSC7501Status(t, g, protocol.StatusInterrupted, 2*time.Second)
}
