package shim

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/go-archive"
	"github.com/moby/moby/api/types/container"
)

// PathStatHeader is the header that Docker's archive API reports a path's
// stat in.
const PathStatHeader = "X-Docker-Container-Path-Stat"

// EncodePathStat encodes a PathStat for PathStatHeader.
func EncodePathStat(s *container.PathStat) string {
	b, _ := json.Marshal(s)
	return base64.StdEncoding.EncodeToString(b)
}

// resolvePath resolves the path p as Docker's archive API does: symlinks in
// every element but the last, unless p ends in a separator or "/.", which asks
// for the last to be followed too. It also returns the name that a tarball of
// p should rebase its entries under, if not p's base name.
func resolvePath(p string) (resolved, rebase string, _ error) {
	if !filepath.IsAbs(p) {
		p = "/" + p
	}
	follow := strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/.")
	return archive.ResolveHostSourcePath(p, follow)
}

// StatPath stats the path as Docker's archive API does.
func StatPath(p string) (*container.PathStat, string, error) {
	resolved, _, err := resolvePath(p)
	if err != nil {
		return nil, "", err
	}
	fi, err := os.Lstat(resolved)
	if err != nil {
		return nil, "", err
	}
	stat := &container.PathStat{
		Name:  filepath.Base(filepath.Clean("/" + p)),
		Size:  fi.Size(),
		Mode:  fi.Mode(),
		Mtime: fi.ModTime(),
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(resolved); err == nil {
			stat.LinkTarget = target
		}
	}
	return stat, resolved, nil
}

// ArchivePath writes a tarball of the path p, as Docker's archive API does:
// its entries are named under p's base name.
func ArchivePath(w io.Writer, p string) error {
	resolved, rebase, err := resolvePath(p)
	if err != nil {
		return err
	}
	rc, err := archive.TarResourceRebase(resolved, rebase)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(w, rc)
	return err
}

// ExportRoot writes a tarball of the whole filesystem, as `docker export`
// does, excluding the given paths relative to the root, e.g. "proc".
func ExportRoot(w io.Writer, exclude ...string) error {
	rc, err := archive.TarWithOptions("/", &archive.TarOptions{ExcludePatterns: exclude})
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(w, rc)
	return err
}

// ExtractTar extracts the tarball r into the directory dst, making dst if it
// doesn't exist, as copying into a container before it starts can't check
// that it does. Unless copyUIDGID, extracted files are owned by root, as
// Docker's archive API does.
func ExtractTar(r io.Reader, dst string, copyUIDGID, noOverwriteDirNonDir bool) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(dst)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(resolved); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("extraction point is not a directory: %s", dst)
	}

	opts := &archive.TarOptions{NoOverwriteDirNonDir: noOverwriteDirNonDir}
	if !copyUIDGID {
		opts.ChownOpts = &archive.ChownOpts{UID: 0, GID: 0}
	}
	return archive.Untar(r, resolved, opts)
}
