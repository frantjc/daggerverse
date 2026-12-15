package docker

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"dagger.io/dagger/core"
	"github.com/docker/go-units"
	"github.com/frantjc/daggerverse/dogger/internal/shim"
	"github.com/frantjc/daggerverse/dogger/internal/stream"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/storage"
	"github.com/moby/sys/signal"
)

const (
	statusCreated  = container.StateCreated
	statusRunning  = container.StateRunning
	statusExited   = container.StateExited
	statusRemoving = container.StateRemoving
)

// Container is a Docker container. It runs as a Dagger service whose process
// is dogger's shim, which runs the container's own process.
type Container struct {
	ID         string
	Created    time.Time
	Config     *container.Config
	HostConfig *container.HostConfig
	ImageID    string
	Platform   string
	Path       string
	Args       []string

	// image is the container's filesystem and image config, before dogger
	// adds its own.
	image *core.Container

	mu   sync.Mutex
	name string
	// networks are the networks that the container is connected to, by
	// network ID.
	networks map[string]*network.EndpointSettings
	// archives are files copied into the container before it first starts.
	archives []shim.Archive
	execIDs  []string

	changed       chan struct{}
	status        container.ContainerState
	starting      bool
	removed       bool
	pid           int
	exitCode      int
	errMsg        string
	startedAt     time.Time
	finishedAt    time.Time
	exitSeq       int
	restartCount  int
	stoppedByUser bool
	run           int

	svc       *core.Service
	shim      *shim.Client
	hostname  string
	ip        string
	ports     network.PortMap
	listeners []io.Closer
	pending   []*pendingAttach
	health    *container.Health
	stopHC    context.CancelFunc
}

// notifyLocked wakes everything waiting for the container's state to change.
func (c *Container) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *Container) Name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name
}

func (c *Container) shimClient() *shim.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shim
}

func (c *Container) running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status == statusRunning
}

var validContainerName = regexp.MustCompile(`^/?[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

func checkContainerName(name string) error {
	if !validContainerName.MatchString(name) {
		return errBadRequest("Invalid container name (%s), only [a-zA-Z0-9][a-zA-Z0-9_.-] are allowed", name)
	}
	if hostnameFor(name) == "" {
		return errBadRequest("Invalid container name (%s): dogger only supports names that can be hostnames, i.e. without dots and starting and ending with a letter or digit, as a container's name is its hostname", name)
	}
	return nil
}

// checkHostConfig refuses what dogger can't do with a container rather than
// ignoring it.
func checkHostConfig(hc *container.HostConfig, endpoints map[string]*network.EndpointSettings) error {
	if len(hc.ExtraHosts) > 0 {
		return errBadRequest("dogger does not support extra hosts (--add-host): Dagger manages its services' /etc/hosts")
	}
	for port := range hc.PortBindings {
		if port.Proto() != network.TCP {
			return errBadRequest("dogger only publishes TCP ports, not %s", port)
		}
	}
	if mode := hc.NetworkMode; len(endpoints) == 0 && (mode.IsHost() || mode.IsNone() || mode.IsContainer()) {
		return errBadRequest("dogger does not support network mode %q: each container is a Dagger service with a network of its own", mode)
	}
	res := hc.Resources
	if res.Memory > 0 || res.MemoryReservation > 0 || res.MemorySwap > 0 || res.NanoCPUs > 0 || res.CPUShares > 0 ||
		res.CPUPeriod > 0 || res.CPUQuota > 0 || res.CPURealtimePeriod > 0 || res.CPURealtimeRuntime > 0 ||
		res.CpusetCpus != "" || res.CpusetMems != "" || res.BlkioWeight > 0 || (res.PidsLimit != nil && *res.PidsLimit > 0) {
		return errBadRequest("dogger does not support resource limits (e.g. --memory, --cpus, --pids-limit): Dagger doesn't limit its services' resources")
	}
	return nil
}

// lookupContainer finds a container by ID, unique ID prefix or name.
func (d *Daemon) lookupContainer(ref string) (*Container, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lookupContainerLocked(ref)
}

func (d *Daemon) lookupContainerLocked(ref string) (*Container, error) {
	if c, ok := d.containers[ref]; ok {
		return c, nil
	}
	name := strings.TrimPrefix(ref, "/")
	for _, c := range d.containers {
		if c.Name() == name {
			return c, nil
		}
	}
	var match *Container
	if ref != "" {
		for id, c := range d.containers {
			if strings.HasPrefix(id, ref) {
				if match != nil {
					return nil, errBadRequest("multiple IDs found with provided prefix: %s", ref)
				}
				match = c
			}
		}
	}
	if match == nil {
		return nil, errNotFound("No such container: %s", ref)
	}
	return match, nil
}

func (d *Daemon) container(r *http.Request) (*Container, error) {
	return d.lookupContainer(r.PathValue("id"))
}

// mergeEnv returns base overridden by overrides, keyed by variable name.
func mergeEnv(base, overrides []string) []string {
	env := append([]string(nil), base...)
	for _, o := range overrides {
		k, _, _ := strings.Cut(o, "=")
		replaced := false
		for i, e := range env {
			if ek, _, _ := strings.Cut(e, "="); ek == k {
				env[i] = o
				replaced = true
				break
			}
		}
		if !replaced {
			env = append(env, o)
		}
	}
	return env
}

func (d *Daemon) containerCreate(w http.ResponseWriter, r *http.Request) error {
	var req container.CreateRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Config == nil || req.Image == "" {
		return errBadRequest("config cannot be empty in order to create a container")
	}

	img, err := d.lookupImage(req.Image)
	if err != nil {
		return err
	}

	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	if name != "" {
		if err := checkContainerName(name); err != nil {
			return err
		}
	}
	// A container's hostname is its name, as that is what its Dagger service
	// is named, so that is the only hostname that it can be given.
	// A privileged container, though, may be given the whole of a name that is
	// too long for its service's hostname, as kind gives its nodes, as the shim
	// can set its own hostname apart from its service's.
	privileged := req.HostConfig != nil && req.HostConfig.Privileged
	if h := req.Config.Hostname; h != "" && (name == "" || (h != hostnameFor(name) && !(privileged && h == dnsLabel(name)))) {
		return errBadRequest("dogger does not support setting a container's hostname (%s) to anything but its name: Dagger names the host of the service that runs it after the container", h)
	}
	if req.Config.Domainname != "" {
		return errBadRequest("dogger does not support setting a container's domain name: Dagger names the host of the service that runs it")
	}

	cfg := *req.Config
	hostConfig := req.HostConfig
	if hostConfig == nil {
		hostConfig = &container.HostConfig{}
	}
	if hostConfig.NetworkMode == "" || hostConfig.NetworkMode == "default" {
		hostConfig.NetworkMode = "bridge"
	}

	// Fill in the container's config from its image's, as Docker does.
	ic := img.Config
	cfg.Env = mergeEnv(ic.Env, cfg.Env)
	if cfg.User == "" {
		cfg.User = ic.User
	}
	if cfg.WorkingDir == "" {
		cfg.WorkingDir = ic.WorkingDir
	}
	if cfg.Entrypoint == nil {
		cfg.Entrypoint = ic.Entrypoint
		if len(cfg.Cmd) == 0 {
			cfg.Cmd = ic.Cmd
		}
	} else if len(cfg.Entrypoint) == 1 && cfg.Entrypoint[0] == "" {
		// --entrypoint "" resets the image's entrypoint.
		cfg.Entrypoint = nil
	}
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	for k, v := range ic.Labels {
		if _, ok := cfg.Labels[k]; !ok {
			cfg.Labels[k] = v
		}
	}
	for p := range ic.ExposedPorts {
		port, err := network.ParsePort(p)
		if err != nil {
			continue
		}
		if cfg.ExposedPorts == nil {
			cfg.ExposedPorts = network.PortSet{}
		}
		cfg.ExposedPorts[port] = struct{}{}
	}
	if cfg.StopSignal == "" {
		cfg.StopSignal = ic.StopSignal
	}
	if cfg.Healthcheck == nil {
		cfg.Healthcheck = ic.Healthcheck
	}

	argv := append(append([]string(nil), cfg.Entrypoint...), cfg.Cmd...)
	if len(argv) == 0 {
		return errBadRequest("no command specified")
	}

	var endpointsConfig map[string]*network.EndpointSettings
	if req.NetworkingConfig != nil {
		endpointsConfig = req.NetworkingConfig.EndpointsConfig
	}
	if err := checkHostConfig(hostConfig, endpointsConfig); err != nil {
		return err
	}

	c := &Container{
		ID:         newID(),
		Created:    time.Now().UTC(),
		Config:     &cfg,
		HostConfig: hostConfig,
		ImageID:    img.ID,
		Platform:   r.URL.Query().Get("platform"),
		Path:       argv[0],
		Args:       argv[1:],
		image:      img.ctr,
		changed:    make(chan struct{}),
		status:     statusCreated,
		networks:   map[string]*network.EndpointSettings{},
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	if name == "" {
		for {
			name = newName()
			if _, err := d.lookupContainerLocked(name); err != nil {
				break
			}
		}
	} else if existing, err := d.lookupContainerLocked(name); err == nil && existing.Name() == name {
		return errConflict(`Conflict. The container name "/%s" is already in use by container "%s". You have to remove (or rename) that container to be able to reuse that name.`, name, existing.ID)
	}
	c.name = name
	// A container's hostname is its name, as that is what Dagger names its
	// service's host after, shortened if it's too long to be one.
	// A privileged container that asked for the whole of its name as its
	// hostname has it, though its service's is shortened.
	full := req.Config.Hostname != "" && req.Config.Hostname == dnsLabel(name)
	cfg.Hostname = hostnameFor(name)
	if full {
		cfg.Hostname = dnsLabel(name)
	}
	warnings := []string{doggerWarning}
	if len(name) > maxHostnameLen {
		if full {
			warnings = append(warnings, fmt.Sprintf("dogger shortened the hostname of container %q's Dagger service, by which other containers reach it, to %q: Dagger appends a domain of up to %d characters to it, and Linux allows hostnames of up to 64. Its own hostname is %q", name, hostnameFor(name), 64-maxHostnameLen, cfg.Hostname))
		} else {
			warnings = append(warnings, fmt.Sprintf("dogger shortened the hostname of container %q to %q: Dagger appends a domain of up to %d characters to it, and Linux allows hostnames of up to 64", name, cfg.Hostname, 64-maxHostnameLen))
		}
	}

	endpoints := map[string]*network.EndpointSettings{}
	for k, v := range endpointsConfig {
		endpoints[k] = v
	}
	if len(endpoints) == 0 {
		endpoints[string(hostConfig.NetworkMode)] = &network.EndpointSettings{}
	}
	for ref, ep := range endpoints {
		if ref == "default" {
			ref = "bridge"
		}
		n, err := d.lookupNetworkLocked(ref)
		if err != nil {
			return err
		}
		if ep == nil {
			ep = &network.EndpointSettings{}
		}
		c.networks[n.ID] = ep
	}

	d.containers[c.ID] = c
	d.event("container", "create", c.ID, map[string]string{"name": name, "image": cfg.Image})

	writeJSON(w, http.StatusCreated, container.CreateResponse{ID: c.ID, Warnings: warnings})
	return nil
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "0001-01-01T00:00:00Z"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (d *Daemon) networkName(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n, ok := d.networks[id]; ok {
		return n.Name
	}
	return id
}

// endpointsLocked returns the container's endpoints, keyed by network name.
func (d *Daemon) endpoints(c *Container) map[string]*network.EndpointSettings {
	c.mu.Lock()
	ids := map[string]*network.EndpointSettings{}
	for id, ep := range c.networks {
		ids[id] = ep
	}
	ip := c.ip
	running := c.status == statusRunning
	name, hostname := c.name, c.hostname
	c.mu.Unlock()

	eps := map[string]*network.EndpointSettings{}
	for id, ep := range ids {
		out := *ep
		out.NetworkID = id
		out.DNSNames = []string{name, c.ID[:12]}
		if hostname != "" && hostname != name {
			out.DNSNames = append(out.DNSNames, hostname)
		}
		out.DNSNames = append(out.DNSNames, ep.Aliases...)
		if addr, err := netip.ParseAddr(ip); running && err == nil {
			out.IPAddress = addr
			out.IPPrefixLen = 16
			out.EndpointID = c.ID
		}
		eps[d.networkName(id)] = &out
	}
	return eps
}

func (d *Daemon) inspectContainer(c *Container) *container.InspectResponse {
	eps := d.endpoints(c)

	c.mu.Lock()
	defer c.mu.Unlock()

	state := &container.State{
		Status:     c.status,
		Running:    c.status == statusRunning,
		Dead:       false,
		Pid:        c.pid,
		ExitCode:   c.exitCode,
		Error:      c.errMsg,
		StartedAt:  formatTime(c.startedAt),
		FinishedAt: formatTime(c.finishedAt),
	}
	if c.health != nil {
		h := *c.health
		state.Health = &h
	}

	ports := network.PortMap{}
	for p := range c.Config.ExposedPorts {
		ports[p] = nil
	}
	for p, b := range c.ports {
		ports[p] = b
	}

	ns := &container.NetworkSettings{
		SandboxID: c.ID,
		Ports:     ports,
		Networks:  eps,
	}

	platform := "linux"
	return &container.InspectResponse{
		Config:          desktopPortLabels(c.Config, c.ports, c.ip, c.status == statusRunning),
		ID:              c.ID,
		Created:         formatTime(c.Created),
		Path:            c.Path,
		Args:            append([]string{}, c.Args...),
		State:           state,
		Image:           c.ImageID,
		Name:            "/" + c.name,
		RestartCount:    c.restartCount,
		Driver:          "dagger",
		Platform:        platform,
		ExecIDs:         append([]string(nil), c.execIDs...),
		HostConfig:      c.HostConfig,
		GraphDriver:     &storage.DriverData{Name: "dagger", Data: map[string]string{}},
		Mounts:          d.mountPoints(c),
		NetworkSettings: ns,
	}
}

// desktopPortLabels returns cfg with, for each of a running container's
// published ports, the label that Docker Desktop gives it to say where the
// port can be reached, "desktop.docker.io/ports/<port>/<proto>": its address.
// A client in another Dagger session than dogger's can't resolve the
// container's name, but it can reach its IP. kind, which reads the label for
// the address of the API server to write in a kubeconfig, then writes the
// node's IP, which the API server's certificate is valid for, rather than
// 127.0.0.1, where the client can't reach the port. cfg isn't changed.
func desktopPortLabels(cfg *container.Config, ports network.PortMap, ip string, running bool) *container.Config {
	if cfg == nil || !running || len(ports) == 0 {
		return cfg
	}
	if _, err := netip.ParseAddr(ip); err != nil {
		return cfg
	}
	out := *cfg
	out.Labels = maps.Clone(cfg.Labels)
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	for p := range ports {
		key := fmt.Sprintf("desktop.docker.io/ports/%d/%s", p.Num(), p.Proto())
		if _, ok := out.Labels[key]; !ok {
			out.Labels[key] = net.JoinHostPort(ip, strconv.Itoa(int(p.Num())))
		}
	}
	return &out
}

func (d *Daemon) containerInspect(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d.inspectContainer(c))
	return nil
}

func (d *Daemon) summarizeContainer(c *Container) *container.Summary {
	eps := d.endpoints(c)

	c.mu.Lock()
	defer c.mu.Unlock()

	var status string
	switch c.status {
	case statusRunning:
		status = "Up " + units.HumanDuration(time.Since(c.startedAt))
		if c.health != nil {
			switch c.health.Status {
			case container.Starting:
				status += " (health: starting)"
			default:
				status += " (" + string(c.health.Status) + ")"
			}
		}
	case statusExited:
		status = fmt.Sprintf("Exited (%d) %s ago", c.exitCode, units.HumanDuration(time.Since(c.finishedAt)))
	case statusRemoving:
		status = "Removal In Progress"
	default:
		status = "Created"
	}

	ports := []container.PortSummary{}
	for p, bindings := range c.ports {
		for _, b := range bindings {
			hostPort, _ := strconv.Atoi(b.HostPort)
			ports = append(ports, container.PortSummary{IP: b.HostIP, PrivatePort: p.Num(), PublicPort: uint16(hostPort), Type: string(p.Proto())})
		}
	}
	for p := range c.Config.ExposedPorts {
		if _, ok := c.ports[p]; !ok {
			ports = append(ports, container.PortSummary{PrivatePort: p.Num(), Type: string(p.Proto())})
		}
	}

	command := strings.Join(append([]string{c.Path}, c.Args...), " ")
	summary := &container.Summary{
		ID:              c.ID,
		Names:           []string{"/" + c.name},
		Image:           c.Config.Image,
		ImageID:         c.ImageID,
		Command:         command,
		Created:         c.Created.Unix(),
		Ports:           ports,
		Labels:          c.Config.Labels,
		State:           c.status,
		Status:          status,
		NetworkSettings: &container.NetworkSettingsSummary{Networks: eps},
		Mounts:          d.mountPoints(c),
	}
	summary.HostConfig.NetworkMode = string(c.HostConfig.NetworkMode)
	summary.HostConfig.Annotations = c.HostConfig.Annotations
	if c.health != nil {
		summary.Health = &container.HealthSummary{Status: c.health.Status, FailingStreak: c.health.FailingStreak}
	}
	return summary
}

func (d *Daemon) allContainers() []*Container {
	d.mu.Lock()
	defer d.mu.Unlock()
	cs := make([]*Container, 0, len(d.containers))
	for _, c := range d.containers {
		cs = append(cs, c)
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].Created.After(cs[j].Created) })
	return cs
}

func (d *Daemon) matchContainer(c *Container, s *container.Summary, f Filters) bool {
	for _, key := range []string{"id", "name", "status", "ancestor", "network", "exited", "health", "volume", "publish", "expose", "is-task"} {
		values := f.Get(key)
		if len(values) == 0 {
			continue
		}
		matched := slices.ContainsFunc(values, func(v string) bool {
			switch key {
			case "id":
				return strings.HasPrefix(c.ID, v)
			case "name":
				re, err := regexp.Compile(v)
				if err != nil {
					return false
				}
				return re.MatchString("/" + c.Name())
			case "status":
				return string(s.State) == v
			case "ancestor":
				if img, err := d.lookupImage(v); err == nil {
					return img.ID == c.ImageID
				}
				return c.Config.Image == v
			case "network":
				for n := range s.NetworkSettings.Networks {
					if n == v {
						return true
					}
				}
				for id := range s.NetworkSettings.Networks {
					if strings.HasPrefix(id, v) {
						return true
					}
				}
				return false
			case "exited":
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.status == statusExited && strconv.Itoa(c.exitCode) == v
			case "health":
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.health == nil {
					return v == "none"
				}
				return string(c.health.Status) == v
			case "is-task":
				return v == "false"
			default:
				return false
			}
		})
		if !matched {
			return false
		}
	}
	return f.MatchKV("label", s.Labels)
}

func (d *Daemon) containerList(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	all := boolQuery(r, "all")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	summaries := []*container.Summary{}
	for _, c := range d.allContainers() {
		s := d.summarizeContainer(c)
		if !all && s.State != statusRunning && len(f.Get("status")) == 0 {
			continue
		}
		if !d.matchContainer(c, s, f) {
			continue
		}
		summaries = append(summaries, s)
		if limit > 0 && len(summaries) >= limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, summaries)
	return nil
}

func (d *Daemon) containerStart(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	if err := d.start(r.Context(), c); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// start starts the container's process, first running its service if this is
// its first start.
func (d *Daemon) start(ctx context.Context, c *Container) error {
	c.mu.Lock()
	if c.removed {
		c.mu.Unlock()
		return errNotFound("No such container: %s", c.ID)
	}
	if c.status == statusRunning || c.starting {
		c.mu.Unlock()
		return errNotModified
	}
	c.starting = true
	needService := c.svc == nil
	c.stoppedByUser = false
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.starting = false
		c.notifyLocked()
		c.mu.Unlock()
	}()

	if needService {
		if err := d.runService(ctx, c); err != nil {
			return err
		}
	}

	c.mu.Lock()
	pending := c.pending
	c.pending = nil
	client := c.shim
	c.mu.Unlock()

	// Attach anyone who's waiting before starting the process, so that they
	// see all of its output.
	for _, pa := range pending {
		conn, err := client.Attach(ctx, pa.query)
		pa.ch <- attachResult{conn: conn, err: err}
	}

	res, err := client.Start(ctx)
	if err != nil {
		if res == nil {
			return fmt.Errorf("start container: %w", err)
		}
		// The process couldn't be started, e.g. its executable wasn't
		// found: the container exits as Docker's would.
		d.exited(c, res)
		return errBadRequest("failed to create task for container: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: exec: %s: unknown", res.Error)
	}

	c.mu.Lock()
	c.status = statusRunning
	c.run = res.Run
	c.pid = res.Pid
	c.startedAt = res.StartedAt
	c.exitCode = 0
	c.errMsg = ""
	// Anyone who attached while the process was starting.
	late := c.pending
	c.pending = nil
	c.notifyLocked()
	c.mu.Unlock()

	for _, pa := range late {
		go func() {
			conn, err := client.Attach(context.WithoutCancel(ctx), pa.query)
			pa.ch <- attachResult{conn: conn, err: err}
		}()
	}

	if err := d.publishPorts(c); err != nil {
		_ = client.Kill(context.WithoutCancel(ctx), "KILL")
		return err
	}
	d.startHealthcheck(c)
	d.event("container", "start", c.ID, map[string]string{"name": c.Name(), "image": c.Config.Image})

	go d.monitor(c, res.Run)
	return nil
}

// monitor waits for a run of the container's process to exit.
func (d *Daemon) monitor(c *Container, run int) {
	client := c.shimClient()
	res, err := client.Wait(context.Background(), run)
	if err != nil {
		// The shim is gone, e.g. the container was removed.
		res = &shim.Result{Run: run, ExitCode: 137, Error: err.Error(), FinishedAt: time.Now().UTC()}
	}
	d.exited(c, res)
}

// exited records that a run of the container's process exited.
func (d *Daemon) exited(c *Container, res *shim.Result) {
	c.mu.Lock()
	if c.removed || (c.status != statusRunning && res.Run != 0 && c.run > res.Run) {
		c.mu.Unlock()
		return
	}
	c.status = statusExited
	c.exitCode = res.ExitCode
	c.errMsg = res.Error
	c.pid = 0
	c.finishedAt = res.FinishedAt
	if c.startedAt.IsZero() {
		c.startedAt = res.StartedAt
	}
	c.exitSeq++
	listeners := c.listeners
	c.listeners = nil
	c.ports = nil
	if c.stopHC != nil {
		c.stopHC()
		c.stopHC = nil
	}
	if c.health != nil {
		c.health.Status = "unhealthy"
	}
	autoRemove := c.HostConfig.AutoRemove
	restart := !c.stoppedByUser && shouldRestart(c.HostConfig.RestartPolicy, res.ExitCode, c.restartCount)
	c.notifyLocked()
	c.mu.Unlock()

	for _, l := range listeners {
		l.Close()
	}

	d.event("container", "die", c.ID, map[string]string{"name": c.Name(), "image": c.Config.Image, "exitCode": strconv.Itoa(res.ExitCode)})

	switch {
	case autoRemove:
		if err := d.destroy(context.Background(), c); err != nil {
			d.log.Error("auto-remove container", "id", c.ID, "err", err)
		}
	case restart:
		c.mu.Lock()
		c.restartCount++
		delay := time.Duration(min(c.restartCount, 10)) * 100 * time.Millisecond
		c.mu.Unlock()
		time.AfterFunc(delay, func() {
			if err := d.start(context.Background(), c); err != nil && err != errNotModified {
				d.log.Error("restart container", "id", c.ID, "err", err)
			}
		})
	}
}

func shouldRestart(policy container.RestartPolicy, exitCode, restarts int) bool {
	switch policy.Name {
	case "always", "unless-stopped":
		return true
	case "on-failure":
		return exitCode != 0 && (policy.MaximumRetryCount == 0 || restarts < policy.MaximumRetryCount)
	}
	return false
}

// waitFor waits until cond holds for the container or ctx is done.
func waitFor(ctx context.Context, c *Container, cond func() bool) error {
	for {
		c.mu.Lock()
		ok := cond()
		ch := c.changed
		c.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func stopTimeout(r *http.Request, c *Container) (*int, error) {
	if t := r.URL.Query().Get("t"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil {
			return nil, errBadRequest("invalid timeout: %s", t)
		}
		return &n, nil
	}
	return c.Config.StopTimeout, nil
}

// stop stops the container's process and waits for it to exit.
func (d *Daemon) stop(ctx context.Context, c *Container, signal string, timeout *int) error {
	c.mu.Lock()
	if c.status != statusRunning {
		c.mu.Unlock()
		return errNotModified
	}
	c.stoppedByUser = true
	seq := c.exitSeq
	client := c.shim
	c.mu.Unlock()

	if signal == "" {
		signal = c.Config.StopSignal
	}
	if err := client.Stop(ctx, signal, timeout); err != nil {
		if he, ok := err.(*stream.HTTPError); !ok || he.StatusCode != http.StatusNotModified {
			return err
		}
	}
	return waitFor(ctx, c, func() bool { return c.exitSeq > seq || c.removed })
}

func (d *Daemon) containerStop(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	timeout, err := stopTimeout(r, c)
	if err != nil {
		return err
	}
	if err := d.stop(r.Context(), c, r.URL.Query().Get("signal"), timeout); err != nil {
		return err
	}
	d.event("container", "stop", c.ID, map[string]string{"name": c.Name(), "image": c.Config.Image})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *Daemon) containerRestart(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	timeout, err := stopTimeout(r, c)
	if err != nil {
		return err
	}
	if err := d.stop(r.Context(), c, r.URL.Query().Get("signal"), timeout); err != nil && err != errNotModified {
		return err
	}
	if err := d.start(r.Context(), c); err != nil && err != errNotModified {
		return err
	}
	d.event("container", "restart", c.ID, map[string]string{"name": c.Name(), "image": c.Config.Image})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *Daemon) containerKill(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	if err := d.kill(r.Context(), c, r.URL.Query().Get("signal")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *Daemon) kill(ctx context.Context, c *Container, sigName string) error {
	sigName = cmp.Or(sigName, "KILL")
	sig, err := signal.ParseSignal(sigName)
	if err != nil {
		return errBadRequest("%s", err)
	}
	isKill := sig == syscall.SIGKILL

	c.mu.Lock()
	if c.status != statusRunning {
		c.mu.Unlock()
		return errConflict("Cannot kill container: %s: container %s is not running", c.ID, c.ID)
	}
	seq := c.exitSeq
	client := c.shim
	if isKill {
		c.stoppedByUser = true
	}
	c.mu.Unlock()

	if err := client.Kill(ctx, sigName); err != nil {
		return err
	}
	d.event("container", "kill", c.ID, map[string]string{"name": c.Name(), "signal": strconv.Itoa(int(sig))})
	if isKill {
		// Docker waits for a killed container to exit.
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_ = waitFor(ctx, c, func() bool { return c.exitSeq > seq || c.removed })
	}
	return nil
}

func (d *Daemon) containerRename(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	if err := checkContainerName(name); err != nil {
		return err
	}
	d.mu.Lock()
	if existing, err := d.lookupContainerLocked(name); err == nil && existing != c && existing.Name() == name {
		d.mu.Unlock()
		return errConflict(`Conflict. The container name "/%s" is already in use by container "%s". You have to remove (or rename) that container to be able to reuse that name.`, name, existing.ID)
	}
	c.mu.Lock()
	old := c.name
	c.name = name
	// The container's hostname is its name from when it next starts.
	c.Config.Hostname = hostnameFor(name)
	c.mu.Unlock()
	d.mu.Unlock()
	d.event("container", "rename", c.ID, map[string]string{"name": name, "oldName": "/" + old})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *Daemon) containerDelete(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	if c.running() {
		if !boolQuery(r, "force") {
			return errConflict("cannot remove container \"/%s\": container is running: stop the container before removing or force remove", c.Name())
		}
		if err := d.kill(r.Context(), c, "KILL"); err != nil {
			d.log.Debug("kill container to remove it", "id", c.ID, "err", err)
		}
	}
	if err := d.destroy(r.Context(), c); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// destroy removes the container, stopping its service.
func (d *Daemon) destroy(ctx context.Context, c *Container) error {
	c.mu.Lock()
	if c.removed {
		c.mu.Unlock()
		return nil
	}
	c.removed = true
	c.status = statusRemoving
	svc := c.svc
	listeners := c.listeners
	c.listeners = nil
	pending := c.pending
	c.pending = nil
	if c.stopHC != nil {
		c.stopHC()
		c.stopHC = nil
	}
	execIDs := c.execIDs
	c.notifyLocked()
	c.mu.Unlock()

	for _, l := range listeners {
		l.Close()
	}
	for _, pa := range pending {
		pa.ch <- attachResult{err: fmt.Errorf("container %s was removed", c.ID)}
	}

	d.mu.Lock()
	delete(d.containers, c.ID)
	for _, id := range execIDs {
		delete(d.execs, id)
	}
	d.mu.Unlock()

	if svc != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := svc.Stop(stopCtx, core.ServiceStopOpts{Kill: true}); err != nil {
			d.log.Warn("stop container's service", "id", c.ID, "err", err)
		}
	}

	c.mu.Lock()
	c.notifyLocked()
	c.mu.Unlock()

	d.event("container", "destroy", c.ID, map[string]string{"name": c.Name(), "image": c.Config.Image})
	return nil
}

func (d *Daemon) containerWait(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}

	condition := r.URL.Query().Get("condition")
	c.mu.Lock()
	seq := c.exitSeq
	c.mu.Unlock()

	var cond func() bool
	switch condition {
	case "", "not-running":
		cond = func() bool { return (c.status != statusRunning && !c.starting) || c.removed }
	case "next-exit":
		cond = func() bool { return c.exitSeq > seq || c.removed }
	case "removed":
		cond = func() bool { return c.removed }
	default:
		return errBadRequest("invalid condition: %q", condition)
	}

	// Respond with headers right away: clients wait for them to know that
	// the wait is registered before they start the container.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flush(w)

	if err := waitFor(r.Context(), c, cond); err != nil {
		return nil
	}

	c.mu.Lock()
	res := container.WaitResponse{StatusCode: int64(c.exitCode)}
	if c.errMsg != "" {
		res.Error = &container.WaitExitError{Message: c.errMsg}
	}
	c.mu.Unlock()
	_ = jsonEncode(w, res)
	return nil
}

func (d *Daemon) containerLogs(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	if !boolQuery(r, "stdout") && !boolQuery(r, "stderr") {
		return errBadRequest("Bad parameters: you must choose at least one stream")
	}

	ct := stream.ContentType(c.Config.Tty)

	client := c.shimClient()
	if client == nil {
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		return nil
	}

	res, err := client.Logs(r.Context(), r.URL.Query())
	if err != nil {
		return err
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	flush(w)
	_ = copyFlush(w, res.Body)
	return nil
}

func (d *Daemon) runningShim(c *Container) (*shim.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != statusRunning || c.shim == nil {
		return nil, errConflict("container %s is not running", c.ID)
	}
	return c.shim, nil
}

func (d *Daemon) containerTop(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	client, err := d.runningShim(c)
	if err != nil {
		return err
	}
	top, err := client.Top(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, top)
	return nil
}

func (d *Daemon) containerExport(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	client := c.shimClient()
	if client == nil {
		return errConflict("dogger cannot export container %s because it has never been started", c.ID)
	}
	res, err := client.Do(r.Context(), http.MethodGet, "/export", nil, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, res.Body)
	return nil
}

func (d *Daemon) containerStats(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	stats := func() map[string]any {
		c.mu.Lock()
		defer c.mu.Unlock()
		return map[string]any{
			"id":            c.ID,
			"name":          "/" + c.name,
			"read":          formatTime(time.Now()),
			"preread":       formatTime(time.Time{}),
			"pids_stats":    map[string]any{},
			"num_procs":     0,
			"storage_stats": map[string]any{},
			"cpu_stats":     map[string]any{"cpu_usage": map[string]any{"total_usage": 0}, "online_cpus": 1, "throttling_data": map[string]any{}},
			"precpu_stats":  map[string]any{"cpu_usage": map[string]any{"total_usage": 0}, "throttling_data": map[string]any{}},
			"memory_stats":  map[string]any{},
			"networks":      map[string]any{},
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	stream := r.URL.Query().Get("stream") == "" || boolQuery(r, "stream")
	for {
		if err := jsonEncode(w, stats()); err != nil {
			return nil
		}
		flush(w)
		if !stream || !c.running() {
			return nil
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-time.After(time.Second):
		}
	}
}

func (d *Daemon) containerResize(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	h, _ := strconv.Atoi(r.URL.Query().Get("h"))
	wd, _ := strconv.Atoi(r.URL.Query().Get("w"))
	if client, err := d.runningShim(c); err == nil && c.Config.Tty {
		if err := client.Resize(r.Context(), h, wd); err != nil {
			return err
		}
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (d *Daemon) containerPrune(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	deleted := []string{}
	for _, c := range d.allContainers() {
		if c.running() || !f.MatchKV("label", c.Config.Labels) {
			continue
		}
		if err := d.destroy(r.Context(), c); err == nil {
			deleted = append(deleted, c.ID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ContainersDeleted": deleted, "SpaceReclaimed": 0})
	return nil
}

func archivePath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		return "", errBadRequest("path is required")
	}
	return p, nil
}

// proxyArchive proxies an archive request to the container's shim.
func (d *Daemon) proxyArchive(w http.ResponseWriter, r *http.Request, client *shim.Client) error {
	res, err := client.Do(r.Context(), r.Method, "/archive", r.URL.Query(), r.Body)
	if err != nil {
		if he, ok := err.(*stream.HTTPError); ok {
			return errorf(he.StatusCode, "%s", he.Message)
		}
		return err
	}
	defer res.Body.Close()
	for _, h := range []string{shim.PathStatHeader, "Content-Type"} {
		if v := res.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
	return nil
}

func (d *Daemon) containerArchiveStat(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	p, err := archivePath(r)
	if err != nil {
		return err
	}
	if client := c.shimClient(); client != nil {
		return d.proxyArchive(w, r, client)
	}

	// The container hasn't started, so ask Dagger about its image.
	stat, err := c.image.Stat(r.Context(), p)
	if err != nil {
		return errNotFound("Could not find the file %s in container %s", p, c.ID)
	}
	ps, err := pathStat(r.Context(), p, stat)
	if err != nil {
		return err
	}
	w.Header().Set(shim.PathStatHeader, shim.EncodePathStat(ps))
	w.WriteHeader(http.StatusOK)
	return nil
}

func (d *Daemon) containerArchiveGet(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	if _, err := archivePath(r); err != nil {
		return err
	}
	client := c.shimClient()
	if client == nil {
		return errConflict("dogger cannot copy files out of container %s because it has never been started", c.ID)
	}
	return d.proxyArchive(w, r, client)
}

func (d *Daemon) containerArchivePut(w http.ResponseWriter, r *http.Request) error {
	c, err := d.container(r)
	if err != nil {
		return err
	}
	p, err := archivePath(r)
	if err != nil {
		return err
	}
	if client := c.shimClient(); client != nil {
		return d.proxyArchive(w, r, client)
	}

	// The container hasn't started: keep the archive for its shim to extract
	// when it does.
	f, err := os.CreateTemp(filepath.Join(d.opts.DataDir, "archives"), c.ID[:12]+"-*.tar")
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r.Body)
	f.Close()
	if err != nil {
		os.Remove(f.Name())
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.svc != nil {
		// It started while the archive was uploading.
		os.Remove(f.Name())
		return errConflict("container %s started while copying to it; try again", c.ID)
	}
	c.archives = append(c.archives, shim.Archive{
		Path:                 p,
		Tar:                  f.Name(),
		CopyUIDGID:           boolQuery(r, "copyUIDGID"),
		NoOverwriteDirNonDir: boolQuery(r, "noOverwriteDirNonDir"),
	})
	w.WriteHeader(http.StatusOK)
	return nil
}
