package docker

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/frantjc/daggerverse/dogger/internal/shim"
	"github.com/frantjc/daggerverse/dogger/internal/stream"
	"github.com/moby/moby/api/types/common"
	"github.com/moby/moby/api/types/container"
)

type attachResult struct {
	conn *stream.Conn
	err  error
}

// pendingAttach is a client attached to a container that isn't running: it is
// connected to the container's process when it starts.
type pendingAttach struct {
	query url.Values
	ch    chan attachResult
}

func (d *Daemon) containerAttach(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}

	in := r.URL.Query()
	query := url.Values{}
	for _, k := range []string{"stdin", "stdout", "stderr", "logs", "stream"} {
		if in.Has(k) {
			query.Set(k, strconv.FormatBool(boolQuery(r, k)))
		}
	}
	stdin := boolQuery(r, "stdin")

	ct := stream.ContentType(c.Config.Tty)

	c.mu.Lock()
	if c.removed {
		c.mu.Unlock()
		return errNotFound("No such container: %s", c.ID)
	}
	client := c.shim
	running := c.status == statusRunning
	streaming := !in.Has("stream") || boolQuery(r, "stream")

	if running || (client != nil && !streaming) {
		c.mu.Unlock()
		conn, err := client.Attach(r.Context(), query)
		if err != nil {
			return err
		}
		defer conn.Close()
		hijacked, err := stream.Hijack(w, r, ct)
		if err != nil {
			return err
		}
		defer hijacked.Close()
		stream.Splice(hijacked, conn, stdin)
		return nil
	}

	if !streaming {
		// Nothing has run to have logs.
		c.mu.Unlock()
		hijacked, err := stream.Hijack(w, r, ct)
		if err != nil {
			return err
		}
		hijacked.Close()
		return nil
	}

	// Attach when the container starts.
	pa := &pendingAttach{query: query, ch: make(chan attachResult, 1)}
	c.pending = append(c.pending, pa)
	c.mu.Unlock()

	hijacked, err := stream.Hijack(w, r, ct)
	if err != nil {
		return err
	}
	defer hijacked.Close()

	res := <-pa.ch
	if res.err != nil {
		d.log.Debug("attach to container", "id", c.ID, "err", res.err)
		return nil
	}
	defer res.conn.Close()
	stream.Splice(hijacked, res.conn, stdin)
	return nil
}

// Exec is a process to run in a running container.
type Exec struct {
	ID          string
	ContainerID string
	Config      container.ExecCreateRequest
	started     bool
}

func (d *Daemon) execCreate(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	var req container.ExecCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if len(req.Cmd) == 0 {
		return errBadRequest("No exec command specified")
	}
	if !c.running() {
		return errConflict("container %s is not running", c.ID)
	}

	e := &Exec{ID: newID(), ContainerID: c.ID, Config: req}
	d.mu.Lock()
	d.execs[e.ID] = e
	d.mu.Unlock()
	c.mu.Lock()
	c.execIDs = append(c.execIDs, e.ID)
	c.mu.Unlock()

	d.event("container", "exec_create: "+req.Cmd[0], c.ID, map[string]string{"name": c.Name(), "execID": e.ID})
	writeJSON(w, http.StatusCreated, common.IDResponse{ID: e.ID})
	return nil
}

func (d *Daemon) lookupExec(id string) (*Exec, *Container, error) {
	d.mu.Lock()
	e, ok := d.execs[id]
	d.mu.Unlock()
	if !ok {
		return nil, nil, errNotFound("No such exec instance: %s", id)
	}
	c, err := d.lookupContainer(e.ContainerID)
	if err != nil {
		return nil, nil, err
	}
	return e, c, nil
}

func (d *Daemon) execStart(w http.ResponseWriter, r *http.Request) error {
	e, c, err := d.lookupExec(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req container.ExecStartRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}

	d.mu.Lock()
	if e.started {
		d.mu.Unlock()
		return errConflict("Error: Exec command %s is already running", e.ID)
	}
	e.started = true
	d.mu.Unlock()

	client, err := d.runningShim(c)
	if err != nil {
		return err
	}

	cfg := shim.ExecConfig{
		ID:         e.ID,
		Cmd:        e.Config.Cmd,
		Env:        e.Config.Env,
		User:       e.Config.User,
		WorkingDir: e.Config.WorkingDir,
		Tty:        e.Config.Tty || req.Tty,
		Stdin:      e.Config.AttachStdin,
		Stdout:     e.Config.AttachStdout,
		Stderr:     e.Config.AttachStderr,
	}
	if size := req.ConsoleSize; size != nil {
		cfg.ConsoleSize = consoleSize(*size)
	} else if size := e.Config.ConsoleSize; size != nil {
		cfg.ConsoleSize = consoleSize(*size)
	}

	d.event("container", "exec_start: "+e.Config.Cmd[0], c.ID, map[string]string{"name": c.Name(), "execID": e.ID})

	if req.Detach {
		if err := client.ExecDetached(r.Context(), cfg); err != nil {
			return err
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}

	conn, err := client.Exec(r.Context(), cfg)
	if err != nil {
		return err
	}
	defer conn.Close()

	ct := stream.ContentType(cfg.Tty)
	hijacked, err := stream.Hijack(w, r, ct)
	if err != nil {
		return err
	}
	defer hijacked.Close()
	stream.Splice(hijacked, conn, cfg.Stdin)

	go d.event("container", "exec_die", c.ID, map[string]string{"name": c.Name(), "execID": e.ID})
	return nil
}

func (d *Daemon) execInspect(w http.ResponseWriter, r *http.Request) error {
	e, c, err := d.lookupExec(r.PathValue("id"))
	if err != nil {
		return err
	}

	res := container.ExecInspectResponse{
		ID:          e.ID,
		ContainerID: c.ID,
		CanRemove:   false,
		OpenStdin:   e.Config.AttachStdin,
		OpenStdout:  e.Config.AttachStdout,
		OpenStderr:  e.Config.AttachStderr,
		ProcessConfig: &container.ExecProcessConfig{
			Entrypoint: e.Config.Cmd[0],
			Arguments:  append([]string{}, e.Config.Cmd[1:]...),
			Privileged: &e.Config.Privileged,
			Tty:        e.Config.Tty,
			User:       e.Config.User,
		},
	}

	d.mu.Lock()
	started := e.started
	d.mu.Unlock()
	if client := c.shimClient(); started && client != nil {
		state, err := client.ExecInspect(r.Context(), e.ID)
		if err == nil {
			res.Running = state.Running
			res.Pid = state.Pid
			res.ExitCode = state.ExitCode
		}
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

func (d *Daemon) execResize(w http.ResponseWriter, r *http.Request) error {
	e, c, err := d.lookupExec(r.PathValue("id"))
	if err != nil {
		return err
	}
	h, _ := strconv.Atoi(r.URL.Query().Get("h"))
	wd, _ := strconv.Atoi(r.URL.Query().Get("w"))
	if client := c.shimClient(); client != nil {
		if err := client.ExecResize(context.WithoutCancel(r.Context()), e.ID, h, wd); err != nil {
			d.log.Debug("resize exec", "id", e.ID, "err", err)
		}
	}
	w.WriteHeader(http.StatusOK)
	return nil
}
