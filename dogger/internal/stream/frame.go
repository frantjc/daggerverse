// Package stream holds the byte-stream plumbing shared by dogger's Docker API
// server and its shim: Docker's multiplexed stream framing and a buffer of a
// process's output that any number of readers can follow.
package stream

import (
	"encoding/binary"
	"io"

	"github.com/moby/moby/api/pkg/stdcopy"
)

// WriteFrame writes p to w as the given stream in Docker's multiplexed stream
// format, which stdcopy.StdCopy reads: an 8-byte header of the stream and the
// payload's big-endian length, then the payload. github.com/moby/moby/api's
// stdcopy only has the reading side.
func WriteFrame(w io.Writer, s stdcopy.StdType, p []byte) error {
	if len(p) == 0 {
		return nil
	}
	var hdr [8]byte
	hdr[0] = byte(s)
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(p)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(p)
	return err
}
