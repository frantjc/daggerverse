package shim

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// etcFiles are the files that Docker gives each container of its own, which
// the container may write to, but which Dagger mounts read-only.
var etcFiles = []string{"/etc/resolv.conf", "/etc/hosts", "/etc/hostname"}

// writableEtc mounts writable copies over those of etcFiles that are
// read-only, as some containers, e.g. kind's nodes, rewrite them. It also
// mounts an /etc/hostname of the given hostname, as Docker does, for those
// that set their hostname from it, e.g. systemd; Dagger leaves the image's.
// It takes CAP_SYS_ADMIN, so it only works in privileged containers; in
// others, the files are left as they are.
func writableEtc(dir, hostname string) error {
	for _, p := range etcFiles {
		var b []byte
		if p == "/etc/hostname" && hostname != "" {
			b = []byte(hostname + "\n")
		} else {
			if err := unix.Access(p, unix.W_OK); !errors.Is(err, unix.EROFS) {
				continue
			}
			var err error
			if b, err = os.ReadFile(p); err != nil {
				return err
			}
		}
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		cp := filepath.Join(dir, filepath.Base(p))
		if err := os.WriteFile(cp, b, 0o644); err != nil {
			return err
		}
		if err := unix.Mount(cp, p, "", unix.MS_BIND, ""); err != nil {
			_ = os.Remove(cp)
			if errors.Is(err, unix.EPERM) {
				return nil
			}
			return err
		}
	}
	return nil
}

// mountConsole mounts the given TTY at /dev/console, if it can.
func mountConsole(tty string) {
	const console = "/dev/console"
	if f, err := os.OpenFile(console, os.O_CREATE|os.O_RDONLY, 0o600); err == nil {
		f.Close()
	}
	_ = unix.Unmount(console, unix.MNT_DETACH)
	_ = unix.Mount(tty, console, "", unix.MS_BIND, "")
}
