package shim

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// etcFiles are the files that Docker gives each container of its own, which
// the container may write to, but which Dagger mounts read-only.
var etcFiles = []string{"/etc/resolv.conf", "/etc/hosts", "/etc/hostname"}

// writableEtc mounts writable copies over those of etcFiles that are
// read-only, as some containers, e.g. kind's nodes, rewrite them. It also
// mounts an /etc/hostname of the given hostname, as Docker does, for those
// that set their hostname from it, e.g. systemd; Dagger leaves the image's.
// And it maps the hostname to the container's address in /etc/hosts, as Docker
// does, if it isn't there, as it isn't when it is other than the container's
// service's, e.g. kind's nodes resolve their own names. It takes
// CAP_SYS_ADMIN, so it only works in privileged containers; in others, the
// files are left as they are.
func writableEtc(dir, hostname string) error {
	for _, p := range etcFiles {
		var b []byte
		if p == "/etc/hostname" && hostname != "" {
			b = []byte(hostname + "\n")
		} else {
			current, err := os.ReadFile(p)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			b = current
			if p == "/etc/hosts" && hostname != "" && !hostsHas(current, hostname) {
				if ip := containerIP(); ip != "" {
					b = append(append([]byte(nil), current...), []byte(ip+"\t"+hostname+"\n")...)
				}
			}
			if err := unix.Access(p, unix.W_OK); !errors.Is(err, unix.EROFS) {
				if !bytes.Equal(b, current) {
					if err := os.WriteFile(p, b, 0o644); err != nil {
						return err
					}
				}
				continue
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

// hostsHas reports whether the /etc/hosts content maps hostname.
func hostsHas(hosts []byte, hostname string) bool {
	for _, line := range strings.Split(string(hosts), "\n") {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) > 1 && slices.Contains(fields[1:], hostname) {
			return true
		}
	}
	return false
}

// containerIP returns the container's first IPv4 address other than a
// loopback one, or "" if it has none.
func containerIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			return ipnet.IP.String()
		}
	}
	return ""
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
