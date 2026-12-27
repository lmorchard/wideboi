// Package movefd passes one file descriptor between two wideboi servers.
//
// Moving a pane between sessions means handing a live PTY master to a
// process that does not have it open: a plain sendmsg with SCM_RIGHTS
// ancillary data. The metadata that describes the pane travels on the
// same connection, because a descriptor without its pane id, size, and
// screen snapshot is unusable to the receiver, and a metadata message
// without its descriptor describes a pane it cannot adopt.
//
// The header goes with the descriptor in one WriteMsgUnix. Unix domain
// sockets carry ancillary data only on the message it was attached to,
// so a header first, then a streamed body, is what makes large snapshots
// work: SCM_RIGHTS rides a fixed eight-byte frame that always fits the
// socket buffer, and the variable-length body follows as ordinary bytes.
package movefd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// MaxMeta bounds the metadata body. A pane snapshot is the largest thing
// sent: a full screen plus its scrollback ring, JSON-encoded. The cap
// refuses a peer that claims a body no sane snapshot would reach, so a
// corrupted length cannot make the receiver allocate without limit.
const MaxMeta = 64 << 20

// magic marks the header so a frame from something else is refused
// instead of parsed as a length.
var magic = [4]byte{'W', 'B', 'M', 'V'}

// Send writes meta, passing file if it is not nil.
func Send(conn *net.UnixConn, meta []byte, file *os.File) error {
	if len(meta) > MaxMeta {
		return fmt.Errorf("movefd: metadata is %d bytes, limit %d", len(meta), MaxMeta)
	}
	var hdr [8]byte
	copy(hdr[:4], magic[:])
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(meta)))

	var oob []byte
	if file != nil {
		oob = unix.UnixRights(int(file.Fd()))
	}
	n, _, err := conn.WriteMsgUnix(hdr[:], oob, nil)
	if err != nil {
		return fmt.Errorf("movefd: sending header: %w", err)
	}
	if n != len(hdr) {
		return fmt.Errorf("movefd: short header write %d of %d", n, len(hdr))
	}
	if len(meta) == 0 {
		return nil
	}
	if _, err := conn.Write(meta); err != nil {
		return fmt.Errorf("movefd: sending metadata: %w", err)
	}
	return nil
}

// Recv reads one message and any descriptor that came with it. The
// returned file is nil when the peer passed none.
func Recv(conn *net.UnixConn) ([]byte, *os.File, error) {
	var hdr [8]byte
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(hdr[:], oob)
	if err != nil {
		return nil, nil, fmt.Errorf("movefd: reading header: %w", err)
	}
	if n != len(hdr) {
		return nil, nil, fmt.Errorf("movefd: short header read %d of %d", n, len(hdr))
	}
	if [4]byte(hdr[:4]) != magic {
		return nil, nil, errors.New("movefd: frame is not a pane transfer")
	}
	size := binary.BigEndian.Uint32(hdr[4:])
	if size > MaxMeta {
		return nil, nil, fmt.Errorf("movefd: metadata length %d exceeds limit %d", size, MaxMeta)
	}

	file, err := parseFD(oob[:oobn])
	if err != nil {
		return nil, nil, err
	}

	meta := make([]byte, size)
	if size > 0 {
		if _, err := io.ReadFull(conn, meta); err != nil {
			if file != nil {
				_ = file.Close()
			}
			return nil, nil, fmt.Errorf("movefd: reading metadata: %w", err)
		}
	}
	return meta, file, nil
}

// parseFD takes the descriptor out of the ancillary data. More than one
// is a protocol error: a pane transfer carries exactly one PTY master,
// and silently picking the first would leave the others open.
func parseFD(oob []byte) (*os.File, error) {
	if len(oob) == 0 {
		return nil, nil
	}
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, fmt.Errorf("movefd: parsing ancillary data: %w", err)
	}
	var fd int = -1
	for _, m := range msgs {
		fds, err := unix.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		for _, got := range fds {
			if fd >= 0 {
				_ = unix.Close(got)
				_ = unix.Close(fd)
				return nil, errors.New("movefd: message carries more than one descriptor")
			}
			fd = got
		}
	}
	if fd < 0 {
		return nil, nil
	}
	return os.NewFile(uintptr(fd), "wideboi-moved-pty"), nil
}
