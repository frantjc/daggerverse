// Package shim is the process that dogger runs as the entrypoint of each
// container that it runs as a Dagger service. Dagger can run a container, but
// gives no way to talk to the process inside it once it is running; the shim
// runs that process and serves an HTTP API for dogger to start, signal, attach
// to, exec into and copy files to and from it.
package shim

import (
	"time"
)

// DefaultPort is the port that the shim listens on inside each container.
const DefaultPort = 44817

// Config is everything the shim needs to know about the container it runs.
type Config struct {
	ID         string   `json:"id"`
	Args       []string `json:"args"`
	Env        []string `json:"env"`
	User       string   `json:"user,omitempty"`
	GroupAdd   []string `json:"groupAdd,omitempty"`
	WorkingDir string   `json:"workingDir,omitempty"`
	Tty        bool     `json:"tty,omitempty"`
	OpenStdin  bool     `json:"openStdin,omitempty"`
	StdinOnce  bool     `json:"stdinOnce,omitempty"`
	StopSignal string   `json:"stopSignal,omitempty"`
	// Hostname is the container's hostname, for its /etc/hostname.
	Hostname string `json:"hostname,omitempty"`
	// Privileged is whether the container runs with all capabilities, so
	// that its main process can be PID 1 of a PID namespace of its own, as
	// some, e.g. systemd, insist on being.
	Privileged bool `json:"privileged,omitempty"`
	// ConsoleSize is the initial height and width of the TTY.
	ConsoleSize [2]uint16 `json:"consoleSize,omitzero"`
	Listen      string    `json:"listen"`
	// Archives are extracted into the container before the shim serves, for
	// files copied into the container before it started.
	Archives []Archive `json:"archives,omitempty"`
}

// Archive is a tarball to extract into the container.
type Archive struct {
	Path                 string `json:"path"`
	Tar                  string `json:"tar"`
	CopyUIDGID           bool   `json:"copyUIDGID,omitempty"`
	NoOverwriteDirNonDir bool   `json:"noOverwriteDirNonDir,omitempty"`
}

// ExecConfig is a process to run in a container alongside its main process.
type ExecConfig struct {
	ID          string    `json:"id"`
	Cmd         []string  `json:"cmd"`
	Env         []string  `json:"env,omitempty"`
	User        string    `json:"user,omitempty"`
	WorkingDir  string    `json:"workingDir,omitempty"`
	Tty         bool      `json:"tty,omitempty"`
	Stdin       bool      `json:"stdin,omitempty"`
	Stdout      bool      `json:"stdout,omitempty"`
	Stderr      bool      `json:"stderr,omitempty"`
	Detach      bool      `json:"detach,omitempty"`
	ConsoleSize [2]uint16 `json:"consoleSize,omitzero"`
}

// Result is how a run of the main process, or an exec, ended.
type Result struct {
	Run        int       `json:"run"`
	Pid        int       `json:"pid,omitempty"`
	ExitCode   int       `json:"exitCode"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
}

// State is the state of the main process.
type State struct {
	Running   bool      `json:"running"`
	Run       int       `json:"run"`
	Pid       int       `json:"pid,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	Addrs     []string  `json:"addrs,omitempty"`
}

// ExecState is the state of an exec.
type ExecState struct {
	ID       string `json:"id"`
	Running  bool   `json:"running"`
	Pid      int    `json:"pid,omitempty"`
	ExitCode *int   `json:"exitCode,omitempty"`
}

// RunRequest is a command to run to completion, capturing its output, e.g. a
// healthcheck.
type RunRequest struct {
	Cmd        []string      `json:"cmd"`
	Env        []string      `json:"env,omitempty"`
	User       string        `json:"user,omitempty"`
	WorkingDir string        `json:"workingDir,omitempty"`
	Timeout    time.Duration `json:"timeout,omitempty"`
}

// RunResult is how a RunRequest ended.
type RunResult struct {
	ExitCode int    `json:"exitCode"`
	Output   string `json:"output"`
}
