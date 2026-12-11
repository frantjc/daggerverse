package shim

import (
	"fmt"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// InitCommand is the hidden subcommand of dogger's binary that runs Init.
const InitCommand = "shim-init"

// initArgs returns the arguments for running dogger's binary as InitCommand
// to exec path with argv as the given credential.
func initArgs(cred *Credential, cgroupns bool, path string, argv []string) []string {
	args := []string{"dogger", InitCommand, "--uid", strconv.FormatUint(uint64(cred.UID), 10), "--gid", strconv.FormatUint(uint64(cred.GID), 10)}
	if cgroupns {
		args = append(args, "--cgroupns")
	}
	for _, g := range cred.Groups {
		args = append(args, "--group", strconv.FormatUint(uint64(g), 10))
	}
	return append(append(args, "--", path), argv...)
}

// Init readies a PID and mount namespace of the process's own, which it must
// have been started in as PID 1, then becomes the given process, run as the
// given user. It mounts a /proc of the PID namespace, so that the process
// sees itself as PID 1 there as well as from getpid(2), as systemd insists
// on. If cgroupns, the process is in a cgroup namespace of its own too, and
// Init mounts its cgroup2 hierarchy at /sys/fs/cgroup, so that the process
// sees its own cgroup as the root, as with Docker's --cgroupns=private. Go
// can't run code between clone(2) and exec(2), so the shim runs this in
// between instead.
func Init(path string, argv []string, uid, gid uint32, groups []uint32, cgroupns bool) error {
	// Keep the mounts made here and by the process out of the shim's mount
	// namespace, while still seeing those made there, e.g. /dev/console.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, ""); err != nil {
		return fmt.Errorf("make mounts private: %w", err)
	}
	if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount /proc: %w", err)
	}
	if cgroupns {
		// The kernel won't mount cgroup2 over itself, so take the service's
		// down first. This is only in the process's own mount namespace.
		if err := unix.Unmount(cgroupRoot, unix.MNT_DETACH); err != nil {
			return fmt.Errorf("unmount %s: %w", cgroupRoot, err)
		}
		if err := unix.Mount("cgroup2", cgroupRoot, "cgroup2", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return fmt.Errorf("mount %s: %w", cgroupRoot, err)
		}
	}

	gs := make([]int, len(groups))
	for i, g := range groups {
		gs[i] = int(g)
	}
	if err := syscall.Setgroups(gs); err != nil {
		return fmt.Errorf("set groups: %w", err)
	}
	if err := syscall.Setgid(int(gid)); err != nil {
		return fmt.Errorf("set gid: %w", err)
	}
	if err := syscall.Setuid(int(uid)); err != nil {
		return fmt.Errorf("set uid: %w", err)
	}
	return syscall.Exec(path, argv, os.Environ())
}
