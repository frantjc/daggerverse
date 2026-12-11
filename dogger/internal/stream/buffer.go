package stream

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
)

// Entry is a piece of a process's output, or a marker that the process
// exited.
type Entry struct {
	Stream stdcopy.StdType
	Time   time.Time
	Data   []byte
	// Exit marks that the process that wrote the preceding entries exited:
	// readers that follow one run of a process stop here.
	Exit bool
}

// Buffer keeps a process's output for any number of readers to replay and
// follow. Output is split at newlines so that each entry is at most one line,
// as Docker's log drivers keep it.
type Buffer struct {
	mu      sync.Mutex
	entries []Entry
	// base is the position of entries[0]: positions are stable across
	// trimming.
	base    int
	size    int
	max     int
	exits   int
	changed chan struct{}
}

// NewBuffer returns a Buffer that keeps at most max bytes of output, dropping
// the oldest beyond that.
func NewBuffer(max int) *Buffer {
	return &Buffer{max: max, changed: make(chan struct{})}
}

func (b *Buffer) appendLocked(e Entry) {
	b.entries = append(b.entries, e)
	b.size += len(e.Data)
	for b.max > 0 && b.size > b.max && len(b.entries) > 1 {
		b.size -= len(b.entries[0].Data)
		b.entries[0] = Entry{}
		b.entries = b.entries[1:]
		b.base++
	}
}

func (b *Buffer) notifyLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// Write appends p to the buffer as output of the given stream.
func (b *Buffer) Write(s stdcopy.StdType, p []byte) {
	if len(p) == 0 {
		return
	}
	now := time.Now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		var line []byte
		if i < 0 {
			line, p = p, nil
		} else {
			line, p = p[:i+1], p[i+1:]
		}
		b.appendLocked(Entry{Stream: s, Time: now, Data: bytes.Clone(line)})
	}
	b.notifyLocked()
}

// MarkExit records that the process exited.
func (b *Buffer) MarkExit() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.appendLocked(Entry{Time: time.Now().UTC(), Exit: true})
	b.exits++
	b.notifyLocked()
}

// Pos returns the position just after the newest entry.
func (b *Buffer) Pos() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.base + len(b.entries)
}

// Read returns the entries from pos onwards, the position after them and a
// channel that is closed when more are written.
func (b *Buffer) Read(pos int) ([]Entry, int, <-chan struct{}) {
	entries, next, _, changed := b.ReadExits(pos)
	return entries, next, changed
}

// ReadExits is Read that also returns how many exits have ever been marked,
// so that a reader can tell whether the process was running as of what it
// read.
func (b *Buffer) ReadExits(pos int) ([]Entry, int, int, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	pos = max(pos, b.base)
	i := min(pos-b.base, len(b.entries))
	entries := append([]Entry(nil), b.entries[i:]...)
	return entries, b.base + len(b.entries), b.exits, b.changed
}

// Follow calls f with each entry from pos onwards as it is written, until f
// returns false, ctx is done or, if untilExit, an exit marker is reached.
func (b *Buffer) Follow(ctx context.Context, pos int, untilExit bool, f func(Entry) bool) error {
	for {
		entries, next, changed := b.Read(pos)
		for _, e := range entries {
			if e.Exit {
				if untilExit {
					return nil
				}
				continue
			}
			if !f(e) {
				return nil
			}
		}
		pos = next
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
