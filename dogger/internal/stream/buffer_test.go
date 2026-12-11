package stream

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/stretchr/testify/require"
)

func TestBufferSplitsLines(t *testing.T) {
	b := NewBuffer(0)
	b.Write(stdcopy.Stdout, []byte("one\ntwo\nthr"))
	b.Write(stdcopy.Stderr, []byte("ee\n"))

	entries, pos, _ := b.Read(0)
	var got []string
	for _, e := range entries {
		got = append(got, string(e.Data))
	}
	require.Equal(t, []string{"one\n", "two\n", "thr", "ee\n"}, got)
	require.Equal(t, stdcopy.Stderr, entries[3].Stream)
	require.Equal(t, 4, pos)
}

func TestBufferTrims(t *testing.T) {
	b := NewBuffer(8)
	b.Write(stdcopy.Stdout, []byte("aaaa\nbbbb\ncccc\n"))
	entries, pos, _ := b.Read(0)
	require.Len(t, entries, 1, "want only the newest entry")
	require.Equal(t, "cccc\n", string(entries[0].Data))
	require.Equal(t, 3, pos, "want positions to be stable across trimming")
}

func TestFollowUntilExit(t *testing.T) {
	b := NewBuffer(0)
	pos := b.Pos()

	go func() {
		b.Write(stdcopy.Stdout, []byte("hello\n"))
		time.Sleep(10 * time.Millisecond)
		b.MarkExit()
		b.Write(stdcopy.Stdout, []byte("next run\n"))
	}()

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, b.Follow(ctx, pos, true, func(e Entry) bool {
		out.Write(e.Data)
		return true
	}))
	require.Equal(t, "hello\n", out.String(), "want only the output before the exit")

	_, _, exits, _ := b.ReadExits(0)
	require.Equal(t, 1, exits)
}

func TestWriteFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	for _, f := range []struct {
		s stdcopy.StdType
		p string
	}{{stdcopy.Stdout, "out1 "}, {stdcopy.Stderr, "err"}, {stdcopy.Stdout, ""}, {stdcopy.Stdout, "out2"}} {
		require.NoError(t, WriteFrame(&buf, f.s, []byte(f.p)))
	}

	var stdout, stderr bytes.Buffer
	_, err := stdcopy.StdCopy(&stdout, &stderr, &buf)
	require.NoError(t, err)
	require.Equal(t, "out1 out2", stdout.String())
	require.Equal(t, "err", stderr.String())
}
