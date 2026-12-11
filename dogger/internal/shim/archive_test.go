package shim

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestArchiveRoundTrip(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "dir", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "dir", "sub", "file.txt"), []byte("contents"), 0o640))
	require.NoError(t, os.Symlink("sub/file.txt", filepath.Join(src, "dir", "link")))

	var buf bytes.Buffer
	require.NoError(t, ArchivePath(&buf, filepath.Join(src, "dir")))

	var names []string
	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		names = append(names, hdr.Name)
	}
	require.ElementsMatch(t, []string{"dir/", "dir/link", "dir/sub/", "dir/sub/file.txt"}, names)

	dst := t.TempDir()
	require.NoError(t, ExtractTar(bytes.NewReader(buf.Bytes()), dst, true, false))
	b, err := os.ReadFile(filepath.Join(dst, "dir", "link"))
	require.NoError(t, err)
	require.Equal(t, "contents", string(b), "extracted through the symlink")
	fi, err := os.Stat(filepath.Join(dst, "dir", "sub", "file.txt"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), fi.Mode().Perm())
}

func TestExtractRejectsTraversal(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "../../escape", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()

	dst := t.TempDir()
	require.Error(t, ExtractTar(&buf, dst, true, false), "extracted an entry that breaks out of the destination")
	_, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(dst)), "escape"))
	require.ErrorIs(t, err, os.ErrNotExist, "entry escaped the destination")
}
