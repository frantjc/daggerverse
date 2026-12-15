package docker

import (
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
	"golang.org/x/sys/unix"
)

func (d *Daemon) ping(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	// Clients use BuildKit if the daemon says it supports it, but dogger
	// builds with the classic builder's API.
	w.Header().Set("Builder-Version", "1")
	w.Header().Set("Swarm", "inactive")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
	return nil
}

// uname returns the kernel's release and machine hardware name, e.g.
// "6.8.0" and "x86_64".
func uname() (release, machine string) {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "", runtime.GOARCH
	}
	return unix.ByteSliceToString(u.Release[:]), unix.ByteSliceToString(u.Machine[:])
}

func memTotal() int64 {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err != nil {
		return 0
	}
	return int64(si.Totalram) * int64(si.Unit)
}

func (d *Daemon) version(w http.ResponseWriter, _ *http.Request) error {
	kernel, _ := uname()
	writeJSON(w, http.StatusOK, system.VersionResponse{
		Platform: system.PlatformInfo{Name: "dogger"},
		Components: []system.ComponentVersion{{
			Name:    "Engine",
			Version: d.opts.Version,
			Details: map[string]string{
				"ApiVersion":    APIVersion,
				"MinAPIVersion": MinAPIVersion,
				"Os":            "linux",
				"Arch":          runtime.GOARCH,
				"KernelVersion": kernel,
				"GoVersion":     runtime.Version(),
			},
		}},
		Version:       d.opts.Version,
		APIVersion:    APIVersion,
		MinAPIVersion: MinAPIVersion,
		GoVersion:     runtime.Version(),
		Os:            "linux",
		Arch:          runtime.GOARCH,
		KernelVersion: kernel,
	})
	return nil
}

func (d *Daemon) info(w http.ResponseWriter, _ *http.Request) error {
	var running, stopped int
	cs := d.allContainers()
	for _, c := range cs {
		if c.running() {
			running++
		} else {
			stopped++
		}
	}
	d.mu.Lock()
	images := len(d.images)
	d.mu.Unlock()

	hostname, _ := os.Hostname()
	kernel, machine := uname()
	info := system.Info{
		ID:                 d.instance,
		Containers:         len(cs),
		ContainersRunning:  running,
		ContainersStopped:  stopped,
		Images:             images,
		Driver:             "dagger",
		DriverStatus:       [][2]string{},
		Plugins:            system.PluginsInfo{Volume: []string{"local"}, Network: []string{"bridge", "host", "null"}, Log: []string{"json-file"}},
		IPv4Forwarding:     true,
		NGoroutines:        runtime.NumGoroutine(),
		SystemTime:         time.Now().Format(time.RFC3339Nano),
		LoggingDriver:      "json-file",
		CgroupDriver:       "cgroupfs",
		CgroupVersion:      "2",
		NEventsListener:    d.events.listeners(),
		KernelVersion:      kernel,
		OperatingSystem:    "dogger",
		OSVersion:          d.opts.Version,
		OSType:             "linux",
		Architecture:       machine,
		IndexServerAddress: "https://index.docker.io/v1/",
		RegistryConfig:     &registry.ServiceConfig{IndexConfigs: map[string]*registry.IndexInfo{}, InsecureRegistryCIDRs: []netip.Prefix{}, Mirrors: []string{}},
		NCPU:               runtime.NumCPU(),
		MemTotal:           memTotal(),
		DockerRootDir:      "/var/lib/docker",
		HTTPProxy:          os.Getenv("HTTP_PROXY"),
		HTTPSProxy:         os.Getenv("HTTPS_PROXY"),
		NoProxy:            os.Getenv("NO_PROXY"),
		Name:               hostname,
		Labels:             []string{},
		ServerVersion:      d.opts.Version,
		Runtimes:           map[string]system.RuntimeWithStatus{"runc": {Runtime: system.Runtime{Path: "runc"}}},
		DefaultRuntime:     "runc",
		Swarm:              swarm.Info{LocalNodeState: swarm.LocalNodeStateInactive},
		SecurityOptions:    []string{},
		Warnings:           []string{doggerWarning},
	}
	writeJSON(w, http.StatusOK, info)
	return nil
}

func (d *Daemon) auth(w http.ResponseWriter, r *http.Request) error {
	var auth registry.AuthConfig
	if err := decodeJSON(r, &auth); err != nil {
		return err
	}
	// Credentials are checked when they're used to pull or push.
	writeJSON(w, http.StatusOK, registry.AuthResponse{Status: "Login Succeeded"})
	return nil
}

// eventBus fans events out to subscribers, keeping recent ones for those that
// ask for events since some time.
type eventBus struct {
	mu      sync.Mutex
	subs    map[chan events.Message]struct{}
	history []events.Message
}

func newEventBus() *eventBus {
	return &eventBus{subs: map[chan events.Message]struct{}{}}
}

func (b *eventBus) publish(m events.Message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.history = append(b.history, m)
	if len(b.history) > 1024 {
		b.history = b.history[len(b.history)-1024:]
	}
	for ch := range b.subs {
		select {
		case ch <- m:
		default:
			// Too slow: drop rather than block everything else.
		}
	}
}

func (b *eventBus) subscribe() ([]events.Message, chan events.Message, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan events.Message, 256)
	b.subs[ch] = struct{}{}
	history := append([]events.Message(nil), b.history...)
	return history, ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.subs, ch)
	}
}

func (b *eventBus) listeners() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

func (d *Daemon) event(typ, action, id string, attrs map[string]string) {
	now := time.Now()
	m := events.Message{
		Type:     events.Type(typ),
		Action:   events.Action(action),
		Actor:    events.Actor{ID: id, Attributes: attrs},
		Scope:    "local",
		Time:     now.Unix(),
		TimeNano: now.UnixNano(),
	}
	d.events.publish(m)
}

func parseEventTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if dur, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-dur), nil
	}
	sec, nsec, _ := strings.Cut(s, ".")
	secs, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return time.Time{}, errBadRequest("invalid time: %s", s)
		}
		return t, nil
	}
	var nsecs int64
	if nsec != "" {
		nsecs, _ = strconv.ParseInt((nsec + "000000000")[:9], 10, 64)
	}
	return time.Unix(secs, nsecs), nil
}

func matchEvent(f Filters, m events.Message) bool {
	check := func(key string, vals ...string) bool {
		want := f.Get(key)
		if len(want) == 0 {
			return true
		}
		for _, w := range want {
			for _, v := range vals {
				if v != "" && (v == w || strings.HasPrefix(v, w)) {
					return true
				}
			}
		}
		return false
	}
	action, _, _ := strings.Cut(string(m.Action), ":")
	attrs := m.Actor.Attributes
	if !check("type", string(m.Type)) || !check("event", string(m.Action), action) {
		return false
	}
	if m.Type == "container" && !check("container", m.Actor.ID, attrs["name"]) {
		return false
	}
	if len(f.Get("container")) > 0 && m.Type != "container" {
		return false
	}
	if m.Type == "image" && !check("image", m.Actor.ID, attrs["name"]) {
		return false
	}
	if m.Type == "network" && !check("network", m.Actor.ID, attrs["name"]) {
		return false
	}
	if m.Type == "volume" && !check("volume", m.Actor.ID) {
		return false
	}
	return f.MatchKV("label", attrs)
}

func (d *Daemon) eventsHandler(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	since, err := parseEventTime(r.URL.Query().Get("since"))
	if err != nil {
		return err
	}
	until, err := parseEventTime(r.URL.Query().Get("until"))
	if err != nil {
		return err
	}

	history, ch, cancel := d.events.subscribe()
	defer cancel()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flush(w)

	send := func(m events.Message) bool {
		t := time.Unix(0, m.TimeNano)
		if !until.IsZero() && t.After(until) {
			return false
		}
		if matchEvent(f, m) {
			if err := jsonEncode(w, m); err != nil {
				return false
			}
			flush(w)
		}
		return true
	}

	if !since.IsZero() {
		for _, m := range history {
			if time.Unix(0, m.TimeNano).Before(since) {
				continue
			}
			if !send(m) {
				return nil
			}
		}
	}

	var deadline <-chan time.Time
	if !until.IsZero() {
		deadline = time.After(time.Until(until))
	}
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-deadline:
			return nil
		case m := <-ch:
			if !send(m) {
				return nil
			}
		}
	}
}
