package shim

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const cgroupRoot = "/sys/fs/cgroup"

// containerCgroup readies the service's cgroup for a container as Docker's
// --cgroupns=private would have it: a cgroup of the container's own, that it
// can enable controllers for its own children in. The shim, and Dagger's
// init, move out of the service's cgroup into a sibling of the container's,
// since a cgroup with processes in it can't give its children controllers.
// It returns the container's cgroup, opened for starting processes in, or
// nil if there is no cgroup v2 hierarchy to do this with.
func containerCgroup() (*os.File, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(cgroupRoot, &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		return nil, nil
	}
	shimCgroup := filepath.Join(cgroupRoot, "dogger-shim")
	ctrCgroup := filepath.Join(cgroupRoot, "dogger-container")
	for _, dir := range []string{shimCgroup, ctrCgroup} {
		if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}

	// Move every process out of the service's cgroup. Writing a PID moves its
	// whole thread group.
	for range 10 {
		b, err := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.procs"))
		if err != nil {
			return nil, err
		}
		pids := strings.Fields(string(b))
		if len(pids) == 0 {
			break
		}
		for _, pid := range pids {
			err := os.WriteFile(filepath.Join(shimCgroup, "cgroup.procs"), []byte(pid), 0)
			if err != nil && !errors.Is(err, unix.ESRCH) {
				return nil, err
			}
		}
	}

	// Give the container, and the shim, all the controllers there are.
	b, err := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.controllers"))
	if err != nil {
		return nil, err
	}
	for _, c := range strings.Fields(string(b)) {
		// Some controllers can't be enabled, e.g. for want of permission;
		// the container goes without them.
		_ = os.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), []byte("+"+c), 0)
	}

	return os.Open(ctrCgroup)
}
