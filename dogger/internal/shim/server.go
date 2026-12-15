package shim

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/frantjc/daggerverse/dogger/internal/stream"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/sys/signal"
	"golang.org/x/sys/unix"
)

// maxLogSize is how much of the container's output the shim keeps.
const maxLogSize = 64 << 20

type execRecord struct {
	cfg  ExecConfig
	proc *Process
	// exitCode is set if the exec failed to start.
	exitCode *int
}

// Server runs a container's main process and serves dogger's API to it.
type Server struct {
	cfg Config
	log *slog.Logger

	mu      sync.Mutex
	cond    *sync.Cond
	main    *Process
	run     int
	results map[int]Result
	runDone map[int]chan struct{}
	logs    *stream.Buffer
	execs   map[string]*execRecord
	// cgroup is the privileged container's own cgroup, if it has one.
	cgroup *os.File
}

// NewServer returns a Server for the given container.
func NewServer(cfg Config, log *slog.Logger) *Server {
	s := &Server{
		cfg:     cfg,
		log:     log,
		results: map[int]Result{},
		runDone: map[int]chan struct{}{},
		logs:    stream.NewBuffer(maxLogSize),
		execs:   map[string]*execRecord{},
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// Handler returns the shim's HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", s.handleState)
	mux.HandleFunc("POST /start", s.handleStart)
	mux.HandleFunc("GET /wait", s.handleWait)
	mux.HandleFunc("POST /kill", s.handleKill)
	mux.HandleFunc("POST /stop", s.handleStop)
	mux.HandleFunc("POST /resize", s.handleResize)
	mux.HandleFunc("POST /attach", s.handleAttach)
	mux.HandleFunc("GET /logs", s.handleLogs)
	mux.HandleFunc("POST /exec", s.handleExec)
	mux.HandleFunc("GET /exec/{id}", s.handleExecInspect)
	mux.HandleFunc("POST /exec/{id}/resize", s.handleExecResize)
	mux.HandleFunc("POST /run", s.handleRun)
	mux.HandleFunc("HEAD /archive", s.handleArchiveStat)
	mux.HandleFunc("GET /archive", s.handleArchiveGet)
	mux.HandleFunc("PUT /archive", s.handleArchivePut)
	mux.HandleFunc("GET /export", s.handleExport)
	mux.HandleFunc("GET /top", s.handleTop)
	return mux
}

// Run makes the container's own files in /etc writable where it can,
// extracts any archives into the container, then serves the shim's API
// until ctx is done, when it kills the main process.
func (s *Server) Run(ctx context.Context) error {
	if err := writableEtc("/.dogger/etc", s.cfg.Hostname); err != nil {
		s.log.Warn("couldn't make /etc's container files writable", "err", err)
	}
	if s.cfg.Privileged {
		// Dagger sets the container's hostname to its service's, which is
		// shortened if the container's name is too long to be one.
		if h := s.cfg.Hostname; h != "" {
			if err := unix.Sethostname([]byte(h)); err != nil {
				s.log.Warn("couldn't set the container's hostname", "hostname", h, "err", err)
			}
		}
		cgroup, err := containerCgroup()
		if err != nil {
			s.log.Warn("couldn't give the container a cgroup of its own", "err", err)
		}
		s.cgroup = cgroup
	}
	for _, a := range s.cfg.Archives {
		f, err := os.Open(a.Tar)
		if err != nil {
			return err
		}
		err = ExtractTar(f, a.Path, a.CopyUIDGID, a.NoOverwriteDirNonDir)
		f.Close()
		if err != nil {
			return fmt.Errorf("extract archive into %s: %w", a.Path, err)
		}
	}

	lis, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		s.mu.Lock()
		if s.main != nil && s.main.Running() {
			s.main.KillGroup()
		}
		s.mu.Unlock()
		_ = srv.Close()
	}()

	s.log.Info("shim listening", "addr", lis.Addr().String(), "id", s.cfg.ID)
	if err := srv.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	http.Error(w, err.Error(), code)
}

func boolParam(r *http.Request, key string) bool {
	v := r.URL.Query().Get(key)
	b, _ := strconv.ParseBool(v)
	return b
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	state := State{Run: s.run}
	if s.main != nil {
		state.Running = s.main.Running()
		state.Pid = s.main.Pid()
		state.StartedAt = s.main.Result().StartedAt
	}
	s.mu.Unlock()

	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			state.Addrs = append(state.Addrs, ipnet.IP.String())
		}
	}

	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleStart(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	if s.main != nil && s.main.Running() {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, errors.New("container is already running"))
		return
	}

	s.run++
	run := s.run
	done := make(chan struct{})
	s.runDone[run] = done

	p, err := StartProcess(ProcessSpec{
		Args:     s.cfg.Args,
		Env:      s.cfg.Env,
		User:     s.cfg.User,
		GroupAdd: s.cfg.GroupAdd,
		Dir:      s.cfg.WorkingDir,
		Tty:      s.cfg.Tty,
		Stdin:    s.cfg.OpenStdin,
		Size:     s.cfg.ConsoleSize,
		Output:   s.logs,
		Tee:      true,

		NewPIDNamespace: s.cfg.Privileged,
		Cgroup:          s.cgroup,
		Console:         s.cfg.Privileged,
	})
	if err != nil {
		now := time.Now().UTC()
		res := Result{
			Run:        run,
			ExitCode:   ExitCodeForStartError(err),
			Error:      err.Error(),
			StartedAt:  now,
			FinishedAt: now,
		}
		s.results[run] = res
		close(done)
		s.logs.MarkExit()
		s.cond.Broadcast()
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, res)
		return
	}

	s.main = p
	s.cond.Broadcast()
	s.mu.Unlock()

	go func() {
		<-p.Done()
		res := p.Result()
		res.Run = run
		s.mu.Lock()
		s.results[run] = res
		close(done)
		s.cond.Broadcast()
		s.mu.Unlock()
	}()

	writeJSON(w, http.StatusOK, Result{Run: run, Pid: p.Pid(), StartedAt: p.Result().StartedAt})
}

func (s *Server) handleWait(w http.ResponseWriter, r *http.Request) {
	run, err := strconv.Atoi(r.URL.Query().Get("run"))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid run: %w", err))
		return
	}

	s.mu.Lock()
	done, ok := s.runDone[run]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no such run: %d", run))
		return
	}

	select {
	case <-done:
	case <-r.Context().Done():
		return
	}

	s.mu.Lock()
	res := s.results[run]
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) runningMain() *Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.main != nil && s.main.Running() {
		return s.main
	}
	return nil
}

func (s *Server) handleKill(w http.ResponseWriter, r *http.Request) {
	sig, err := signal.ParseSignal(cmp.Or(r.URL.Query().Get("signal"), "KILL"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	p := s.runningMain()
	if p == nil {
		writeError(w, http.StatusConflict, errors.New("container is not running"))
		return
	}
	if err := p.Signal(sig); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	sig, err := signal.ParseSignal(cmp.Or(r.URL.Query().Get("signal"), s.cfg.StopSignal, "TERM"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	timeout := 10 * time.Second
	if t := r.URL.Query().Get("t"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid timeout: %w", err))
			return
		}
		timeout = time.Duration(n) * time.Second
	}

	p := s.runningMain()
	if p == nil {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	_ = p.Signal(sig)
	if timeout >= 0 {
		select {
		case <-p.Done():
		case <-time.After(timeout):
			p.KillGroup()
		}
	}
	<-p.Done()
	w.WriteHeader(http.StatusNoContent)
}

func parseSize(r *http.Request) (uint16, uint16, error) {
	h, err := strconv.ParseUint(r.URL.Query().Get("h"), 10, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid height: %w", err)
	}
	wd, err := strconv.ParseUint(r.URL.Query().Get("w"), 10, 16)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid width: %w", err)
	}
	return uint16(h), uint16(wd), nil
}

func (s *Server) handleResize(w http.ResponseWriter, r *http.Request) {
	h, wd, err := parseSize(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	p := s.runningMain()
	if p == nil {
		writeError(w, http.StatusConflict, errors.New("container is not running"))
		return
	}
	if err := p.Resize(h, wd); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// entryWriter writes log entries to a stream as Docker frames them.
type entryWriter struct {
	w          io.Writer
	tty        bool
	stdout     bool
	stderr     bool
	timestamps bool
}

func (ew *entryWriter) wants(e stream.Entry) bool {
	if e.Exit {
		return false
	}
	if ew.tty {
		return ew.stdout || ew.stderr
	}
	return (e.Stream == stdcopy.Stdout && ew.stdout) || (e.Stream == stdcopy.Stderr && ew.stderr)
}

func (ew *entryWriter) write(e stream.Entry) error {
	data := e.Data
	if ew.timestamps {
		data = append([]byte(e.Time.Format(time.RFC3339Nano)+" "), data...)
	}
	if ew.tty {
		_, err := ew.w.Write(data)
		return err
	}
	return stream.WriteFrame(ew.w, e.Stream, data)
}

// flushWriter flushes an http.ResponseWriter after each write.
type flushWriter struct {
	w http.ResponseWriter
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
	return n, err
}

// snapshot returns the container's logs so far and whether the main process
// was running as of them.
func (s *Server) snapshot() ([]stream.Entry, int, bool) {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	entries, pos, exits, _ := s.logs.ReadExits(0)
	return entries, pos, exits < run
}

func (s *Server) handleAttach(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stdin := boolParam(r, "stdin")
	ew := &entryWriter{
		tty:    s.cfg.Tty,
		stdout: q.Get("stdout") == "" || boolParam(r, "stdout"),
		stderr: q.Get("stderr") == "" || boolParam(r, "stderr"),
	}

	// Take the position to follow from before answering: a client may take
	// the answer to mean that it's attached and start the process, whose
	// output must not be missed.
	entries, pos, _ := s.snapshot()

	conn, err := stream.Hijack(w, r, stream.ContentType(s.cfg.Tty))
	if err != nil {
		s.log.Error("hijack attach", "err", err)
		return
	}
	defer conn.Close()
	ew.w = conn

	if boolParam(r, "logs") {
		for _, e := range entries {
			if ew.wants(e) {
				if err := ew.write(e); err != nil {
					return
				}
			}
		}
	}
	if q.Get("stream") != "" && !boolParam(r, "stream") {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if stdin {
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := conn.Read(buf)
				if n > 0 {
					s.mu.Lock()
					for s.main == nil || !s.main.Running() {
						if ctx.Err() != nil {
							s.mu.Unlock()
							return
						}
						s.cond.Wait()
					}
					p := s.main
					s.mu.Unlock()
					_ = p.WriteStdin(buf[:n])
				}
				if err != nil {
					if s.cfg.StdinOnce {
						if p := s.runningMain(); p != nil {
							p.CloseStdin()
						}
					}
					return
				}
			}
		}()
	}

	_ = s.logs.Follow(ctx, pos, true, func(e stream.Entry) bool {
		if !ew.wants(e) {
			return true
		}
		return ew.write(e) == nil
	})

	// Wake the stdin goroutine if it's waiting for a process.
	cancel()
	s.mu.Lock()
	s.cond.Broadcast()
	s.mu.Unlock()
}

func parseTimestamp(v string) (time.Time, error) {
	if v == "" || v == "0" {
		return time.Time{}, nil
	}
	sec, nsec, _ := strings.Cut(v, ".")
	secs, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid timestamp: %s", v)
		}
		return t, nil
	}
	var nsecs int64
	if nsec != "" {
		nsec = (nsec + "000000000")[:9]
		nsecs, _ = strconv.ParseInt(nsec, 10, 64)
	}
	return time.Unix(secs, nsecs), nil
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := parseTimestamp(q.Get("since"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	until, err := parseTimestamp(q.Get("until"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	tail := -1
	if t := q.Get("tail"); t != "" && t != "all" {
		if tail, err = strconv.Atoi(t); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Errorf("invalid tail: %w", err))
			return
		}
	}

	ew := &entryWriter{
		w:          flushWriter{w},
		tty:        s.cfg.Tty,
		stdout:     boolParam(r, "stdout"),
		stderr:     boolParam(r, "stderr"),
		timestamps: boolParam(r, "timestamps"),
	}
	inRange := func(e stream.Entry) bool {
		if !since.IsZero() && e.Time.Before(since) {
			return false
		}
		if !until.IsZero() && e.Time.After(until) {
			return false
		}
		return true
	}

	entries, pos, running := s.snapshot()
	var selected []stream.Entry
	for _, e := range entries {
		if ew.wants(e) && inRange(e) {
			selected = append(selected, e)
		}
	}
	if tail >= 0 && len(selected) > tail {
		selected = selected[len(selected)-tail:]
	}

	w.Header().Set("Content-Type", stream.ContentType(s.cfg.Tty))
	w.WriteHeader(http.StatusOK)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}

	for _, e := range selected {
		if err := ew.write(e); err != nil {
			return
		}
	}

	if !boolParam(r, "follow") || !running || (!until.IsZero() && until.Before(time.Now())) {
		return
	}

	_ = s.logs.Follow(r.Context(), pos, true, func(e stream.Entry) bool {
		if !until.IsZero() && e.Time.After(until) {
			return false
		}
		if !ew.wants(e) || !inRange(e) {
			return true
		}
		return ew.write(e) == nil
	})
}

func (s *Server) execSpec(cfg ExecConfig, output *stream.Buffer) ProcessSpec {
	user := cfg.User
	if user == "" {
		user = s.cfg.User
	}
	dir := cfg.WorkingDir
	if dir == "" {
		dir = s.cfg.WorkingDir
	}
	// In a privileged container, the process joins the main process's PID
	// namespace, as Docker's would. Some, e.g. systemctl talking to systemd,
	// need to be seen by the main process as well as to see it.
	var pidns int
	if main := s.runningMain(); s.cfg.Privileged && main != nil {
		pidns = main.Pid()
	}
	return ProcessSpec{
		JoinPIDNamespace: pidns,

		Args:     cfg.Cmd,
		Env:      append(append([]string(nil), s.cfg.Env...), cfg.Env...),
		User:     user,
		GroupAdd: s.cfg.GroupAdd,
		Dir:      dir,
		Tty:      cfg.Tty,
		Stdin:    cfg.Stdin,
		Size:     cfg.ConsoleSize,
		Output:   output,
	}
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	var cfg ExecConfig
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if cfg.ID == "" {
		writeError(w, http.StatusBadRequest, errors.New("exec has no ID"))
		return
	}
	if s.runningMain() == nil {
		writeError(w, http.StatusConflict, errors.New("container is not running"))
		return
	}

	rec := &execRecord{cfg: cfg}
	s.mu.Lock()
	s.execs[cfg.ID] = rec
	s.mu.Unlock()

	output := stream.NewBuffer(maxLogSize)
	start := func() error {
		p, err := StartProcess(s.execSpec(cfg, output))
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			code := ExitCodeForStartError(err)
			rec.exitCode = &code
			return err
		}
		rec.proc = p
		return nil
	}

	if cfg.Detach {
		if err := start(); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	conn, err := stream.Hijack(w, r, stream.ContentType(cfg.Tty))
	if err != nil {
		s.log.Error("hijack exec", "err", err)
		return
	}
	defer conn.Close()

	ew := &entryWriter{w: conn, tty: cfg.Tty, stdout: cfg.Stdout, stderr: cfg.Stderr}

	if err := start(); err != nil {
		msg := []byte(fmt.Sprintf("OCI runtime exec failed: exec failed: unable to start container process: %s: unknown\r\n", err))
		if cfg.Tty {
			_, _ = conn.Write(msg)
		} else {
			_ = stream.WriteFrame(conn, stdcopy.Stdout, msg)
		}
		return
	}

	p := rec.proc
	if cfg.Stdin {
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := conn.Read(buf)
				if n > 0 {
					_ = p.WriteStdin(buf[:n])
				}
				if err != nil {
					p.CloseStdin()
					return
				}
			}
		}()
	}

	_ = output.Follow(context.Background(), 0, true, func(e stream.Entry) bool {
		if !ew.wants(e) {
			return true
		}
		return ew.write(e) == nil
	})
	<-p.Done()
}

func (s *Server) execRecord(id string) (*execRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.execs[id]
	return rec, ok
}

func (s *Server) handleExecInspect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rec, ok := s.execRecord(id)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no such exec: %s", id))
		return
	}
	s.mu.Lock()
	state := ExecState{ID: id, ExitCode: rec.exitCode}
	if p := rec.proc; p != nil {
		state.Pid = p.Pid()
		state.Running = p.Running()
		if !state.Running {
			code := p.Result().ExitCode
			state.ExitCode = &code
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, state)
}

func (s *Server) handleExecResize(w http.ResponseWriter, r *http.Request) {
	h, wd, err := parseSize(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	id := r.PathValue("id")
	rec, ok := s.execRecord(id)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Errorf("no such exec: %s", id))
		return
	}
	s.mu.Lock()
	p := rec.proc
	s.mu.Unlock()
	if p == nil || !p.Running() {
		writeError(w, http.StatusConflict, errors.New("exec is not running"))
		return
	}
	if err := p.Resize(h, wd); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req RunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	output := stream.NewBuffer(1 << 20)
	p, err := StartProcess(s.execSpec(ExecConfig{
		Cmd:        req.Cmd,
		Env:        req.Env,
		User:       req.User,
		WorkingDir: req.WorkingDir,
	}, output))
	if err != nil {
		writeJSON(w, http.StatusOK, RunResult{ExitCode: ExitCodeForStartError(err), Output: err.Error()})
		return
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timedOut := false
	select {
	case <-p.Done():
	case <-time.After(timeout):
		timedOut = true
		p.KillGroup()
		<-p.Done()
	case <-r.Context().Done():
		p.KillGroup()
		return
	}

	entries, _, _ := output.Read(0)
	var out strings.Builder
	for _, e := range entries {
		out.Write(e.Data)
	}
	res := RunResult{ExitCode: p.Result().ExitCode, Output: out.String()}
	if timedOut {
		res.ExitCode = -1
		res.Output = fmt.Sprintf("Health check exceeded timeout (%s)", timeout)
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) statPath(w http.ResponseWriter, r *http.Request) (*container.PathStat, string, bool) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path is required"))
		return nil, "", false
	}
	stat, resolved, err := StatPath(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeError(w, http.StatusNotFound, fmt.Errorf("Could not find the file %s in container %s", path, s.cfg.ID))
		} else {
			writeError(w, http.StatusInternalServerError, err)
		}
		return nil, "", false
	}
	return stat, resolved, true
}

func (s *Server) handleArchiveStat(w http.ResponseWriter, r *http.Request) {
	stat, _, ok := s.statPath(w, r)
	if !ok {
		return
	}
	w.Header().Set(PathStatHeader, EncodePathStat(stat))
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleArchiveGet(w http.ResponseWriter, r *http.Request) {
	stat, _, ok := s.statPath(w, r)
	if !ok {
		return
	}
	w.Header().Set(PathStatHeader, EncodePathStat(stat))
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	if err := ArchivePath(w, r.URL.Query().Get("path")); err != nil {
		s.log.Error("archive", "err", err)
	}
}

func (s *Server) handleArchivePut(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}
	if err := ExtractTar(r.Body, path, boolParam(r, "copyUIDGID"), boolParam(r, "noOverwriteDirNonDir")); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleExport(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	if err := ExportRoot(w, "proc", "sys", "dev", ".dogger"); err != nil {
		s.log.Error("export", "err", err)
	}
}

func (s *Server) handleTop(w http.ResponseWriter, _ *http.Request) {
	self := os.Getpid()
	// Hide the shim and the processes that run it.
	hidden := map[int]bool{}
	for pid := self; pid > 0 && !hidden[pid]; {
		hidden[pid] = true
		ppid, _, _ := readProc(pid)
		pid = ppid
	}

	top := container.TopResponse{Titles: []string{"UID", "PID", "PPID", "CMD"}}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || hidden[pid] {
			continue
		}
		ppid, uid, cmd := readProc(pid)
		if cmd == "" {
			continue
		}
		top.Processes = append(top.Processes, []string{uid, strconv.Itoa(pid), strconv.Itoa(ppid), cmd})
	}
	writeJSON(w, http.StatusOK, top)
}

func readProc(pid int) (int, string, string) {
	dir := "/proc/" + strconv.Itoa(pid)
	var ppid int
	var uid string
	if status, err := os.ReadFile(dir + "/status"); err == nil {
		for _, line := range strings.Split(string(status), "\n") {
			k, v, _ := strings.Cut(line, ":")
			fields := strings.Fields(v)
			switch k {
			case "PPid":
				if len(fields) > 0 {
					ppid, _ = strconv.Atoi(fields[0])
				}
			case "Uid":
				if len(fields) > 0 {
					uid = fields[0]
				}
			}
		}
	}
	cmdline, _ := os.ReadFile(dir + "/cmdline")
	cmd := strings.TrimSpace(strings.ReplaceAll(string(cmdline), "\x00", " "))
	return ppid, uid, cmd
}
