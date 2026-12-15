// Package docker implements the Docker Engine API on top of Dagger: images
// are Dagger containers, containers are Dagger services running dogger's shim
// (see package shim), and volumes are Dagger cache volumes.
package docker

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/frantjc/daggerverse/dogger/internal/shim"
)

const (
	// APIVersion is the version of the Docker Engine API that dogger speaks.
	APIVersion = "1.52"
	// MinAPIVersion is the oldest version of the Docker Engine API that dogger
	// accepts requests for.
	MinAPIVersion = "1.24"
)

// Options configure a Daemon.
type Options struct {
	// Client is the Dagger client to run everything with.
	Client *dagger.Client
	// ShimPath is the path of dogger's own binary, which is mounted into each
	// container to run its process.
	ShimPath string
	// ShimPort is the port that the shim listens on in each container.
	ShimPort int
	// DataDir is where dogger keeps files that it hands to Dagger, e.g.
	// build contexts.
	DataDir string
	// Version is dogger's version.
	Version string
	Log     *slog.Logger
}

// Daemon is dogger's Docker Engine API server.
type Daemon struct {
	opts     Options
	dag      *core.Query
	log      *slog.Logger
	shimFile *core.File
	// instance namespaces the cache volumes that this daemon makes, so that
	// volumes don't outlive it.
	instance   string
	started    time.Time
	shimClient *http.Client

	mu         sync.Mutex
	containers map[string]*Container
	images     map[string]*Image
	networks   map[string]*Network
	volumes    map[string]*VolumeRecord
	execs      map[string]*Exec

	events *eventBus
}

// New returns a Daemon.
func New(opts Options) (*Daemon, error) {
	if opts.ShimPort == 0 {
		opts.ShimPort = shim.DefaultPort
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	for _, dir := range []string{"contexts", "archives", "images", "tmp"} {
		if err := os.MkdirAll(filepath.Join(opts.DataDir, dir), 0o755); err != nil {
			return nil, err
		}
	}

	dag := core.NewQuery(opts.Client)
	d := &Daemon{
		opts:     opts,
		dag:      dag,
		log:      opts.Log,
		shimFile: dag.Host().File(opts.ShimPath),
		instance: newID()[:12],
		started:  time.Now(),
		shimClient: &http.Client{
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     90 * time.Second,
			},
		},
		containers: map[string]*Container{},
		images:     map[string]*Image{},
		networks:   map[string]*Network{},
		volumes:    map[string]*VolumeRecord{},
		execs:      map[string]*Exec{},
		events:     newEventBus(),
	}
	for _, n := range []*Network{
		{ID: newID(), Name: "bridge", Driver: "bridge", Created: d.started, builtin: true},
		{ID: newID(), Name: "host", Driver: "host", Created: d.started, builtin: true},
		{ID: newID(), Name: "none", Driver: "null", Created: d.started, builtin: true},
	} {
		d.networks[n.ID] = n
	}
	return d, nil
}

// apiError is an error with the HTTP status code that the Docker API responds
// to it with.
type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string { return e.msg }

func errorf(code int, format string, args ...any) error {
	return &apiError{code: code, msg: fmt.Sprintf(format, args...)}
}

func errNotFound(format string, args ...any) error {
	return errorf(http.StatusNotFound, format, args...)
}

func errConflict(format string, args ...any) error {
	return errorf(http.StatusConflict, format, args...)
}

func errBadRequest(format string, args ...any) error {
	return errorf(http.StatusBadRequest, format, args...)
}

func errNotImplemented(what string) error {
	return errorf(http.StatusNotImplemented, "%s is not implemented by dogger", what)
}

var errNotModified = &apiError{code: http.StatusNotModified}

type handlerFunc func(w http.ResponseWriter, r *http.Request) error

// statusWriter remembers whether a response was started, so that an error
// isn't written over it.
type statusWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *statusWriter) WriteHeader(code int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wrote = true
	return w.ResponseWriter.(http.Hijacker).Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (d *Daemon) handle(f handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		err := f(sw, r)
		if err == nil {
			return
		}
		var apiErr *apiError
		if !errors.As(err, &apiErr) {
			apiErr = &apiError{code: http.StatusInternalServerError, msg: err.Error()}
		}
		if apiErr.code >= 500 {
			d.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		} else {
			d.log.Debug("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		}
		if sw.wrote {
			return
		}
		if apiErr == errNotModified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		writeJSON(w, apiErr.code, map[string]string{"message": apiErr.msg})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return errBadRequest("invalid JSON: %s", err)
	}
	return nil
}

func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// copyFlush copies r to w, flushing after each read so that streams reach
// the client as they're written.
func copyFlush(w http.ResponseWriter, r io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			flush(w)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func boolQuery(r *http.Request, key string) bool {
	switch strings.ToLower(r.URL.Query().Get(key)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

func parseFilters(r *http.Request) (Filters, error) {
	raw := r.URL.Query().Get("filters")
	if raw == "" {
		return Filters{}, nil
	}
	var f Filters
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return nil, errBadRequest("invalid filters: %s", err)
	}
	return f, nil
}

var versionPrefix = regexp.MustCompile(`^/v\d+(\.\d+)?/`)

// Handler returns the Docker Engine API.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	h := func(pattern string, f handlerFunc) {
		mux.HandleFunc(pattern, d.handle(f))
	}

	h("GET /_ping", d.ping)
	h("HEAD /_ping", d.ping)
	h("GET /version", d.version)
	h("GET /info", d.info)
	h("GET /events", d.eventsHandler)
	h("POST /auth", d.auth)

	h("GET /containers/json", d.containerList)
	h("POST /containers/create", d.containerCreate)
	h("POST /containers/prune", d.containerPrune)
	h("GET /containers/{id}/json", d.containerInspect)
	h("GET /containers/{id}/top", d.containerTop)
	h("GET /containers/{id}/logs", d.containerLogs)
	h("GET /containers/{id}/export", d.containerExport)
	h("GET /containers/{id}/stats", d.containerStats)
	h("POST /containers/{id}/resize", d.containerResize)
	h("POST /containers/{id}/start", d.containerStart)
	h("POST /containers/{id}/stop", d.containerStop)
	h("POST /containers/{id}/restart", d.containerRestart)
	h("POST /containers/{id}/kill", d.containerKill)
	h("POST /containers/{id}/rename", d.containerRename)
	h("POST /containers/{id}/attach", d.containerAttach)
	h("POST /containers/{id}/wait", d.containerWait)
	h("DELETE /containers/{id}", d.containerDelete)
	h("HEAD /containers/{id}/archive", d.containerArchiveStat)
	h("GET /containers/{id}/archive", d.containerArchiveGet)
	h("PUT /containers/{id}/archive", d.containerArchivePut)
	h("POST /containers/{id}/exec", d.execCreate)
	h("POST /exec/{id}/start", d.execStart)
	h("POST /exec/{id}/resize", d.execResize)
	h("GET /exec/{id}/json", d.execInspect)
	for _, unsupported := range []string{
		"GET /containers/{id}/changes",
		"POST /containers/{id}/update",
		"POST /containers/{id}/pause",
		"POST /containers/{id}/unpause",
		"GET /containers/{id}/attach/ws",
		"POST /commit",
		// Dagger owns the disk that images, containers and volumes use.
		"GET /system/df",
		"GET /images/search",
		"GET /distribution/{name...}",
		"POST /session",
		"POST /grpc",
	} {
		h(unsupported, func(_ http.ResponseWriter, r *http.Request) error {
			return errNotImplemented(r.Method + " " + versionPrefix.ReplaceAllString(r.URL.Path, "/"))
		})
	}

	h("GET /images/json", d.imageList)
	h("POST /images/create", d.imageCreate)
	h("POST /images/load", d.imageLoad)
	h("GET /images/get", d.imageSave)
	h("POST /images/prune", d.imagePrune)
	h("GET /images/{name...}", d.imageGetRoutes)
	h("POST /images/{name...}", d.imagePostRoutes)
	h("DELETE /images/{name...}", d.imageDelete)
	h("POST /build", d.build)
	h("POST /build/prune", d.buildPrune)

	h("GET /networks", d.networkList)
	h("POST /networks/create", d.networkCreate)
	h("POST /networks/prune", d.networkPrune)
	h("GET /networks/{id}", d.networkInspect)
	h("DELETE /networks/{id}", d.networkDelete)
	h("POST /networks/{id}/connect", d.networkConnect)
	h("POST /networks/{id}/disconnect", d.networkDisconnect)

	h("GET /volumes", d.volumeList)
	h("POST /volumes/create", d.volumeCreate)
	h("POST /volumes/prune", d.volumePrune)
	h("GET /volumes/{name}", d.volumeInspect)
	h("DELETE /volumes/{name}", d.volumeDelete)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if loc := versionPrefix.FindStringIndex(r.URL.Path); loc != nil {
			r.URL.Path = r.URL.Path[loc[1]-1:]
			r.URL.RawPath = ""
		}
		d.log.Debug("request", "method", r.Method, "path", r.URL.Path, "query", r.URL.RawQuery)
		w.Header().Set("Api-Version", APIVersion)
		w.Header().Set("Docker-Experimental", "false")
		w.Header().Set("Ostype", "linux")
		w.Header().Set("Server", "Docker/"+d.opts.Version+" (linux)")
		mux.ServeHTTP(w, r)
	})
}

// Close stops every container.
func (d *Daemon) Close(ctx context.Context) {
	d.mu.Lock()
	containers := make([]*Container, 0, len(d.containers))
	for _, c := range d.containers {
		containers = append(containers, c)
	}
	d.mu.Unlock()
	for _, c := range containers {
		_ = d.destroy(ctx, c)
	}
}

func newID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randIndex(n int) int {
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(n)))
	return int(i.Int64())
}

var (
	nameAdjectives = []string{
		"admiring", "affectionate", "amazing", "awesome", "blissful", "bold", "brave", "charming", "clever",
		"compassionate", "confident", "cool", "dazzling", "determined", "eager", "ecstatic", "elegant",
		"epic", "festive", "focused", "friendly", "funny", "gallant", "gifted", "goofy", "gracious", "happy",
		"hopeful", "inspiring", "jolly", "keen", "kind", "laughing", "loving", "lucid", "magical", "modest",
		"nice", "nifty", "optimistic", "peaceful", "practical", "quirky", "relaxed", "serene", "sharp",
		"silly", "stoic", "sweet", "tender", "trusting", "upbeat", "vibrant", "vigilant", "wizardly",
		"wonderful", "youthful", "zealous", "zen",
	}
	nameNouns = []string{
		"agnesi", "archimedes", "babbage", "bardeen", "bell", "bohr", "brahmagupta", "cannon", "carson",
		"cerf", "curie", "darwin", "dijkstra", "einstein", "euclid", "euler", "faraday", "fermat", "fermi",
		"feynman", "galileo", "gauss", "goldberg", "hamilton", "hawking", "hopper", "hypatia", "jemison",
		"johnson", "kepler", "knuth", "lamarr", "lamport", "liskov", "lovelace", "maxwell", "mccarthy",
		"meitner", "mendel", "morse", "newton", "noether", "pascal", "pasteur", "pike", "ramanujan",
		"ride", "ritchie", "shannon", "sinoussi", "tesla", "thompson", "torvalds", "turing", "wilson",
		"wozniak", "wright", "yonath",
	}
)

// newName generates a name for a container, as Docker does, that is short
// enough to be its hostname.
func newName() string {
	for {
		if name := nameAdjectives[randIndex(len(nameAdjectives))] + "_" + nameNouns[randIndex(len(nameNouns))]; len(name) <= maxHostnameLen {
			return name
		}
	}
}

// maxHostnameLen is the longest hostname that dogger gives a container. A
// container is reachable by its name because the name is its Dagger service's
// hostname, to which Dagger appends a domain of its own of up to 41
// characters, e.g. ".jg4a3hqbhpi18.tcnmc0fgmbm3u.dagger.local", and Linux
// allows hostnames of up to 64. Longer names are shortened.
const maxHostnameLen = 64 - 41

// shortenedHashLen is how many hex digits of a hash of a long name end its
// shortened hostname, keeping long names with a common prefix apart.
const shortenedHashLen = 6

var (
	validHostname  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	validNameChars = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
)

// dnsLabel returns a DNS label for the given name, or "" if there isn't a
// sensible one.
func dnsLabel(name string) string {
	h := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
	if validHostname.MatchString(h) {
		return h
	}
	return ""
}

// hostnameFor returns the hostname of a container with the given name, or ""
// if there isn't a sensible one. It is the name as a DNS label, shortened if
// it is longer than maxHostnameLen, as Ryuk's names of "reaper_" and a 64
// character session ID are, to a prefix of it and a hash of the whole name.
func hostnameFor(name string) string {
	h := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
	if !validNameChars.MatchString(h) {
		return ""
	}
	if len(h) <= maxHostnameLen {
		return h
	}
	sum := sha256.Sum256([]byte(name))
	prefix := strings.TrimRight(h[:maxHostnameLen-shortenedHashLen-1], "-")
	return prefix + "-" + hex.EncodeToString(sum[:])[:shortenedHashLen]
}

// doggerWarning is returned with every response that can carry warnings.
const doggerWarning = "You are using Dogger, an experimental compatibility layer that implements the Docker Engine API on Dagger. It does not support everything that Docker does."
