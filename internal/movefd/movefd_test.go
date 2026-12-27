package movefd

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pair returns a connected unix socket pair. The listener is closed;
// the two ends stay open for the length of the test.
func pair(t *testing.T) (client, server *net.UnixConn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "movefd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan *net.UnixConn, 1)
	go func() {
		c, err := ln.AcceptUnix()
		if err == nil {
			accepted <- c
		}
	}()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := <-accepted
	t.Cleanup(func() { c.Close(); s.Close() })
	return c, s
}

func TestSendRecvPassesWorkingDescriptor(t *testing.T) {
	client, server := pair(t)

	w, err := os.CreateTemp(t.TempDir(), "payload")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.WriteString("hello over a moved fd"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Seek(0, 0); err != nil {
		t.Fatal(err)
	}

	go func() {
		if err := Send(client, []byte(`{"pane":3}`), w); err != nil {
			t.Errorf("send: %v", err)
		}
	}()

	meta, got, err := Recv(server)
	if err != nil {
		t.Fatal(err)
	}
	if string(meta) != `{"pane":3}` {
		t.Fatalf("metadata = %q", meta)
	}
	if got == nil {
		t.Fatal("no descriptor received")
	}
	defer got.Close()

	// The received descriptor must address the same file, at the same
	// offset the sender left it: that is what makes a moved PTY usable
	// rather than merely present.
	buf := make([]byte, 32)
	n, err := got.Read(buf)
	if err != nil {
		t.Fatalf("reading through received fd: %v", err)
	}
	if string(buf[:n]) != "hello over a moved fd" {
		t.Fatalf("read through received fd = %q", buf[:n])
	}
}

func TestRecvWithoutDescriptor(t *testing.T) {
	client, server := pair(t)

	go func() {
		if err := Send(client, []byte(`{"ok":false}`), nil); err != nil {
			t.Errorf("send: %v", err)
		}
	}()

	meta, got, err := Recv(server)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		got.Close()
		t.Fatal("received a descriptor from a message that carried none")
	}
	if string(meta) != `{"ok":false}` {
		t.Fatalf("metadata = %q", meta)
	}
}

func TestSendRefusesOversizedMetadata(t *testing.T) {
	client, _ := pair(t)
	err := Send(client, make([]byte, MaxMeta+1), nil)
	if err == nil {
		t.Fatal("Send accepted metadata past the limit")
	}
	if !strings.Contains(err.Error(), "limit") {
		t.Fatalf("error = %v", err)
	}
}

func TestRecvRefusesForeignFrame(t *testing.T) {
	client, server := pair(t)

	// A frame from another protocol: right size, wrong magic. The
	// receiver must refuse it rather than treat four bytes of it as a
	// length and allocate.
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[4:], 12)
	go func() {
		_, _ = client.Write(hdr[:])
		_, _ = client.Write(bytes.Repeat([]byte("x"), 12))
	}()

	_, _, err := Recv(server)
	if err == nil || !strings.Contains(err.Error(), "not a pane transfer") {
		t.Fatalf("err = %v", err)
	}
}
