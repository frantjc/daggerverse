package shim

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/frantjc/daggerverse/dogger/internal/stream"
	"github.com/moby/moby/api/pkg/stdcopy"
	"golang.org/x/sys/unix"
)

const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// ProcessSpec describes a process to start.
type ProcessSpec struct {
	Args     []string
	Env      []string
	User     string
	GroupAdd []string
	Dir      string
	Tty      bool
	Stdin    bool
	Size     [2]uint16
	// Output is where the process's output goes.
	Output *stream.Buffer
	// Tee, if set, also gets a copy of the process's output, so that it shows
	// up in Dagger's logs of the service.
	Tee bool
	// NewPIDNamespace runs the process as PID 1 of a PID namespace of its
	// own, with a /proc of its own, as Docker does a container's main
	// process. It also gives the process a mount namespace of its own, and
	// takes CAP_SYS_ADMIN. See Init.
	NewPIDNamespace bool
	// JoinPIDNamespace, if set, is the PID, as the shim sees it, of a process
	// whose PID namespace to run the process in, with a /proc of it, as
	// Docker does processes run with exec. Like NewPIDNamespace, it takes
	// CAP_SYS_ADMIN, and gives the process a mount namespace of its own: Go
	// can't join another process's.
	JoinPIDNamespace int
	// Cgroup, if set, is a cgroup to start the process in, with a cgroup
	// namespace rooted at it, as Docker's --cgroupns=private does. It only
	// applies with NewPIDNamespace, as Init mounts the namespace's cgroup2.
	Cgroup *os.File
	// Console mounts the process's TTY at /dev/console, as Docker does a
	// container's, for those, e.g. systemd, that write to it. It takes
	// CAP_SYS_ADMIN, without which there is no /dev/console.
	Console bool
}

// Process is a running, or exited, process.
type Process struct {
	Output *stream.Buffer

	cmd       *exec.Cmd
	tty       *os.File
	stdinMu   sync.Mutex
	stdin     io.WriteCloser
	done      chan struct{}
	result    Result
	startedAt time.Time
}

func envValue(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v, true
		}
	}
	return "", false
}

// lookPath resolves a command's path against the PATH that the process will
// have, rather than the shim's own.
func lookPath(file, path, dir string) (string, error) {
	if strings.Contains(file, "/") {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if err := checkExecutable(p); err != nil {
			return "", &exec.Error{Name: file, Err: err}
		}
		return file, nil
	}
	var lastErr error = exec.ErrNotFound
	for _, d := range filepath.SplitList(path) {
		if d == "" {
			d = "."
		}
		p := filepath.Join(d, file)
		err := checkExecutable(p)
		if err == nil {
			return p, nil
		}
		if errors.Is(err, fs.ErrPermission) {
			lastErr = err
		}
	}
	return "", &exec.Error{Name: file, Err: lastErr}
}

func checkExecutable(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fs.ErrPermission
	}
	if fi.Mode()&0o111 == 0 {
		return fs.ErrPermission
	}
	return nil
}

// ExitCodeForStartError returns the exit code that Docker gives a process
// that couldn't be started.
func ExitCodeForStartError(err error) int {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return 127
	}
	return 126
}

// StartProcess starts a process as described.
func StartProcess(spec ProcessSpec) (*Process, error) {
	if len(spec.Args) == 0 {
		return nil, errors.New("no command specified")
	}

	cred, err := LookupCredential(spec.User, spec.GroupAdd)
	if err != nil {
		return nil, err
	}

	env := append([]string(nil), spec.Env...)
	if _, ok := envValue(env, "PATH"); !ok {
		env = append(env, "PATH="+defaultPath)
	}
	if _, ok := envValue(env, "HOME"); !ok {
		env = append(env, "HOME="+cred.Home)
	}
	if spec.Tty {
		if _, ok := envValue(env, "TERM"); !ok {
			env = append(env, "TERM=xterm")
		}
	}

	dir := spec.Dir
	if dir == "" {
		dir = "/"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	pathEnv, _ := envValue(env, "PATH")
	path, err := lookPath(spec.Args[0], pathEnv, dir)
	if err != nil {
		return nil, err
	}

	cmd := &exec.Cmd{
		Path: path,
		Args: spec.Args,
		Env:  env,
		Dir:  dir,
		SysProcAttr: &syscall.SysProcAttr{
			Credential: &syscall.Credential{
				Uid:    cred.UID,
				Gid:    cred.GID,
				Groups: cred.Groups,
			},
		},
	}
	if spec.NewPIDNamespace || spec.JoinPIDNamespace != 0 {
		// The process is started by Init, as root, in a mount namespace of its
		// own, so that Init can mount a /proc for its PID namespace.
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		cmd.Path = self
		cgroupns := spec.NewPIDNamespace && spec.Cgroup != nil
		cmd.Args = initArgs(cred, cgroupns, path, spec.Args)
		cmd.SysProcAttr.Credential = nil
		cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWNS
		if spec.NewPIDNamespace {
			cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWPID
		}
		if cgroupns {
			cmd.SysProcAttr.UseCgroupFD = true
			cmd.SysProcAttr.CgroupFD = int(spec.Cgroup.Fd())
			cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWCGROUP
		}
	}
	start := func() error { return startInPIDNamespace(spec.JoinPIDNamespace, cmd.Start) }

	p := &Process{
		Output: spec.Output,
		cmd:    cmd,
		done:   make(chan struct{}),
	}

	var readers sync.WaitGroup
	var closers []io.Closer
	var heldConsole *os.File

	if spec.Tty {
		cmd.SysProcAttr.Setsid = true
		cmd.SysProcAttr.Setctty = true
		size := &pty.Winsize{Rows: spec.Size[0], Cols: spec.Size[1]}
		if size.Rows == 0 || size.Cols == 0 {
			size = &pty.Winsize{Rows: 24, Cols: 80}
		}
		tty, pts, err := pty.Open()
		if err != nil {
			return nil, err
		}
		if err := pty.Setsize(tty, size); err != nil {
			tty.Close()
			pts.Close()
			return nil, err
		}
		if spec.Console {
			mountConsole(pts.Name())
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = pts, pts, pts
		err = chownStdio(cred, pts)
		if err == nil {
			err = start()
		}
		if spec.Console && err == nil {
			// Hold the console open until the process exits: those that write
			// to it, e.g. systemd, may open it only to write, and once nothing
			// has it open, reading the TTY fails, ending its output.
			heldConsole = pts
		} else {
			pts.Close()
		}
		if err != nil {
			tty.Close()
			return nil, err
		}
		p.tty = tty
		if spec.Stdin {
			p.stdin = tty
		}
		closers = append(closers, tty)
		readers.Add(1)
		go func() {
			defer readers.Done()
			p.copyOutput(tty, stdcopy.Stdout, spec.Tee)
		}()
	} else {
		cmd.SysProcAttr.Setpgid = true

		var stdinR *os.File
		if spec.Stdin {
			var stdinW *os.File
			stdinR, stdinW, err = os.Pipe()
			if err != nil {
				return nil, err
			}
			cmd.Stdin = stdinR
			p.stdin = stdinW
		}

		outR, outW, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		errR, errW, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.Stdout = outW
		cmd.Stderr = errW

		err = chownStdio(cred, stdinR, outW, errW)
		if err == nil {
			err = start()
		}
		// The child has its own copies of these now.
		outW.Close()
		errW.Close()
		if stdinR != nil {
			stdinR.Close()
		}
		if err != nil {
			outR.Close()
			errR.Close()
			if p.stdin != nil {
				p.stdin.Close()
			}
			return nil, err
		}

		closers = append(closers, outR, errR)
		readers.Add(2)
		go func() {
			defer readers.Done()
			p.copyOutput(outR, stdcopy.Stdout, spec.Tee)
		}()
		go func() {
			defer readers.Done()
			p.copyOutput(errR, stdcopy.Stderr, spec.Tee)
		}()
	}

	p.startedAt = time.Now().UTC()
	p.result.Pid = cmd.Process.Pid
	p.result.StartedAt = p.startedAt

	go func() {
		err := cmd.Wait()
		if heldConsole != nil {
			heldConsole.Close()
		}
		exitCode := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					exitCode = 128 + int(ws.Signal())
				} else {
					exitCode = exitErr.ExitCode()
				}
			} else {
				exitCode = 1
				p.result.Error = err.Error()
			}
		}

		// The process's children die with it, as they would with their
		// container's PID namespace, so that its output ends.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)

		drained := make(chan struct{})
		go func() {
			readers.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(2 * time.Second):
			// Something that escaped the process group still holds the
			// output open.
			for _, c := range closers {
				c.Close()
			}
			<-drained
		}
		for _, c := range closers {
			c.Close()
		}

		p.stdinMu.Lock()
		if p.stdin != nil && p.tty == nil {
			p.stdin.Close()
		}
		p.stdin = nil
		p.stdinMu.Unlock()

		p.result.ExitCode = exitCode
		p.result.FinishedAt = time.Now().UTC()
		if p.Output != nil {
			p.Output.MarkExit()
		}
		close(p.done)
	}()

	return p, nil
}

// chownStdio gives the process's user the files that are its stdio, as runc
// does, so that it can open them again by path, e.g. /dev/stderr, which images
// that run as a user other than root link logs to.
func chownStdio(cred *Credential, files ...*os.File) error {
	if cred.UID == 0 && cred.GID == 0 {
		return nil
	}
	for _, f := range files {
		if f == nil {
			continue
		}
		if err := f.Chown(int(cred.UID), int(cred.GID)); err != nil && !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EINVAL) {
			return err
		}
	}
	return nil
}

func (p *Process) copyOutput(r io.Reader, s stdcopy.StdType, tee bool) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if p.Output != nil {
				p.Output.Write(s, buf[:n])
			}
			if tee {
				if s == stdcopy.Stderr {
					_, _ = os.Stderr.Write(buf[:n])
				} else {
					_, _ = os.Stdout.Write(buf[:n])
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// Pid returns the process's PID.
func (p *Process) Pid() int {
	return p.result.Pid
}

// Done returns a channel that is closed when the process has exited and its
// output has been written.
func (p *Process) Done() <-chan struct{} {
	return p.done
}

// Running reports whether the process has yet to exit.
func (p *Process) Running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Result returns how the process ended. It is only complete once Done is
// closed.
func (p *Process) Result() Result {
	select {
	case <-p.done:
	default:
		return Result{Pid: p.result.Pid, StartedAt: p.startedAt}
	}
	return p.result
}

// Signal sends a signal to the process.
func (p *Process) Signal(sig syscall.Signal) error {
	if !p.Running() {
		return fmt.Errorf("process %d is not running", p.Pid())
	}
	return syscall.Kill(p.Pid(), sig)
}

// KillGroup kills the process and everything else in its process group.
func (p *Process) KillGroup() {
	_ = syscall.Kill(-p.Pid(), syscall.SIGKILL)
	_ = syscall.Kill(p.Pid(), syscall.SIGKILL)
}

// WriteStdin writes to the process's stdin.
func (p *Process) WriteStdin(b []byte) error {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	if p.stdin == nil {
		return io.ErrClosedPipe
	}
	_, err := p.stdin.Write(b)
	return err
}

// CloseStdin closes the process's stdin, or sends EOF to its TTY.
func (p *Process) CloseStdin() {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	if p.stdin == nil {
		return
	}
	if p.tty != nil {
		// ^D
		_, _ = p.tty.Write([]byte{4})
		return
	}
	p.stdin.Close()
	p.stdin = nil
}

// Resize resizes the process's TTY.
func (p *Process) Resize(h, w uint16) error {
	if p.tty == nil {
		return errors.New("process has no TTY")
	}
	return pty.Setsize(p.tty, &pty.Winsize{Rows: h, Cols: w})
}

// startInPIDNamespace calls start, which starts a process, so that the process
// is in the PID namespace of the process with the given PID, if any. It joins
// the namespace from a thread of its own, which it then never gives back, so
// that Go throws the thread away rather than run anything else in the
// namespace.
func startInPIDNamespace(pid int, start func() error) error {
	if pid == 0 {
		return start()
	}
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/pid", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			errc <- fmt.Errorf("open PID namespace: %w", err)
			return
		}
		defer unix.Close(fd)
		if err := unix.Setns(fd, unix.CLONE_NEWPID); err != nil {
			errc <- fmt.Errorf("join PID namespace: %w", err)
			return
		}
		errc <- start()
	}()
	return <-errc
}
