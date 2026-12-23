package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/frantjc/daggerverse/dogger/internal/shim"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

const (
	shimDir        = "/.dogger"
	shimBinPath    = shimDir + "/dogger"
	shimConfigPath = shimDir + "/config.json"
)

func jsonEncode(w io.Writer, v any) error {
	return json.NewEncoder(w).Encode(v)
}

// consoleSize converts a console size from the Docker API to the shim's.
func consoleSize(size [2]uint) [2]uint16 {
	return [2]uint16{uint16(size[0]), uint16(size[1])}
}

func pathStat(ctx context.Context, p string, stat *core.Stat) (*container.PathStat, error) {
	size, err := stat.Size(ctx)
	if err != nil {
		return nil, err
	}
	perm, err := stat.Permissions(ctx)
	if err != nil {
		return nil, err
	}
	fileType, err := stat.FileType(ctx)
	if err != nil {
		return nil, err
	}
	mode := os.FileMode(perm) & os.ModePerm
	switch fileType {
	case core.FileTypeDirectory:
		mode |= os.ModeDir
	case core.FileTypeSymlink:
		mode |= os.ModeSymlink
	}
	return &container.PathStat{Name: path.Base(path.Clean("/" + p)), Size: int64(size), Mode: mode}, nil
}

// mnt is a mount of the container's, normalized from its binds, mounts,
// tmpfs and volumes.
type mnt struct {
	Type     mount.Type
	Source   string
	Target   string
	ReadOnly bool
	// NoCopy is whether a volume isn't to be filled with what the image has
	// at its target when it is new.
	NoCopy bool
}

func (d *Daemon) mounts(c *Container) []mnt {
	var ms []mnt
	targets := map[string]bool{}
	add := func(m mnt) {
		m.Target = path.Clean(m.Target)
		if targets[m.Target] {
			return
		}
		targets[m.Target] = true
		ms = append(ms, m)
	}

	for _, b := range c.HostConfig.Binds {
		parts := strings.Split(b, ":")
		if len(parts) < 2 {
			continue
		}
		m := mnt{Source: parts[0], Target: parts[1]}
		if len(parts) > 2 {
			m.ReadOnly = strings.Contains(","+parts[2]+",", ",ro,")
			m.NoCopy = strings.Contains(","+parts[2]+",", ",nocopy,")
		}
		if strings.HasPrefix(m.Source, "/") {
			m.Type = mount.TypeBind
		} else {
			m.Type = mount.TypeVolume
		}
		add(m)
	}
	for _, mt := range c.HostConfig.Mounts {
		m := mnt{Type: mt.Type, Source: mt.Source, Target: mt.Target, ReadOnly: mt.ReadOnly}
		if mt.VolumeOptions != nil {
			m.NoCopy = mt.VolumeOptions.NoCopy
		}
		if m.Type == mount.TypeVolume && m.Source == "" {
			m.Source = c.ID[:12] + strings.ReplaceAll(m.Target, "/", "-")
		}
		add(m)
	}
	for target := range c.HostConfig.Tmpfs {
		add(mnt{Type: mount.TypeTmpfs, Target: target})
	}
	for target := range c.Config.Volumes {
		// Anonymous volumes.
		add(mnt{Type: mount.TypeVolume, Source: c.ID[:12] + strings.ReplaceAll(path.Clean(target), "/", "-"), Target: target})
	}
	return ms
}

func (d *Daemon) mountPoints(c *Container) []container.MountPoint {
	mps := []container.MountPoint{}
	for _, m := range d.mounts(c) {
		mp := container.MountPoint{Type: m.Type, Destination: m.Target, RW: !m.ReadOnly, Mode: ""}
		switch m.Type {
		case mount.TypeVolume:
			mp.Name = m.Source
			mp.Driver = "local"
			mp.Source = "/var/lib/docker/volumes/" + m.Source + "/_data"
		case mount.TypeBind:
			mp.Source = m.Source
			mp.Propagation = "rprivate"
		}
		mps = append(mps, mp)
	}
	return mps
}

// withMounts adds the container's mounts to ctr. Bind mounts are of dogger's
// own filesystem, which Dagger snapshots, so writes to them are not seen
// outside of the container.
func (d *Daemon) withMounts(ctx context.Context, ctr *core.Container, c *Container) (*core.Container, error) {
	host := d.dag.Host()
	for _, m := range d.mounts(c) {
		switch m.Type {
		case "bind":
			fi, err := os.Stat(m.Source)
			if os.IsNotExist(err) {
				// Docker makes missing bind mount sources.
				if err := os.MkdirAll(m.Source, 0o755); err != nil {
					return nil, err
				}
				fi, err = os.Stat(m.Source)
			}
			if err != nil {
				return nil, errBadRequest("invalid mount config for type \"bind\": %s", err)
			}
			switch {
			case fi.Mode()&os.ModeSocket != 0:
				ctr = ctr.WithUnixSocket(m.Target, host.UnixSocket(m.Source))
			case fi.IsDir():
				ctr = ctr.WithMountedDirectory(m.Target, host.Directory(m.Source, core.HostDirectoryOpts{NoCache: true}))
			default:
				ctr = ctr.WithMountedFile(m.Target, host.File(m.Source, core.HostFileOpts{NoCache: true}))
			}
		case "volume":
			v := d.volume(m.Source, nil)
			opts := core.ContainerWithMountedCacheOpts{Sharing: core.CacheSharingModeShared}
			// Docker fills a new volume with what the image has at its target.
			// Dagger does the same with a source for a new cache volume.
			if !m.NoCopy {
				rootfs := c.image.Rootfs()
				exists, err := rootfs.Exists(ctx, m.Target, core.DirectoryExistsOpts{ExpectedType: core.ExistsTypeDirectoryType})
				if err != nil {
					return nil, fmt.Errorf("look for %s in the image: %w", m.Target, err)
				}
				if exists {
					opts.Source = rootfs.Directory(m.Target)
				}
			}
			ctr = ctr.WithMountedCache(m.Target, d.dag.CacheVolume(v.cacheKey(d.instance)), opts)
		case "tmpfs":
			ctr = ctr.WithMountedTemp(m.Target)
		default:
			return nil, errBadRequest("dogger does not support mounts of type %q", m.Type)
		}
	}
	return ctr, nil
}

// withBindings binds the services of running containers that c should be able
// to reach by a name other than their own, i.e. by links and network aliases.
// Containers are reachable by their own name without one: it is their
// service's hostname.
func (d *Daemon) withBindings(ctr *core.Container, c *Container) *core.Container {
	bound := map[string]bool{}
	bind := func(alias string, o *Container) {
		o.mu.Lock()
		svc, running, hostname := o.svc, o.status == statusRunning, o.hostname
		o.mu.Unlock()
		if svc == nil || !running || bound[alias] || alias == hostname || dnsLabel(alias) != alias {
			return
		}
		bound[alias] = true
		ctr = ctr.WithServiceBinding(alias, svc)
	}

	c.mu.Lock()
	networks := map[string]bool{}
	for id := range c.networks {
		networks[id] = true
	}
	c.mu.Unlock()

	for _, link := range c.HostConfig.Links {
		name, alias, ok := strings.Cut(link, ":")
		if !ok {
			alias = name
		}
		alias = path.Base(alias)
		if o, err := d.lookupContainer(strings.TrimPrefix(name, "/")); err == nil {
			bind(alias, o)
		}
	}

	for _, o := range d.allContainers() {
		if o == c {
			continue
		}
		o.mu.Lock()
		var aliases []string
		for id, ep := range o.networks {
			if networks[id] {
				aliases = append(aliases, ep.Aliases...)
			}
		}
		name := o.name
		o.mu.Unlock()
		if len(aliases) > 0 || hostnameFor(name) != name {
			for _, alias := range append(aliases, name) {
				bind(alias, o)
			}
		}
	}
	return ctr
}

// withExecOutput adds the end of a failed Dagger exec's stderr, or else its
// stdout, to err, as Dagger's own message for it is only its exit code.
func withExecOutput(err error) error {
	var execErr *dagger.ExecError
	if !errors.As(err, &execErr) {
		return err
	}
	out := strings.TrimSpace(execErr.Stderr)
	if out == "" {
		out = strings.TrimSpace(execErr.Stdout)
	}
	if out == "" {
		return err
	}
	if len(out) > 2048 {
		out = "..." + out[len(out)-2048:]
	}
	return fmt.Errorf("%w: %s", err, out)
}

// runService runs the container as a Dagger service whose process is the
// shim, ready for the shim to start the container's process.
func (d *Daemon) runService(ctx context.Context, c *Container) error {
	c.mu.Lock()
	archives := append([]shim.Archive(nil), c.archives...)
	name := c.name
	// The container's own hostname, which is its service's unless it is
	// privileged and asked for the whole of a name too long for that.
	ownHostname := c.Config.Hostname
	c.mu.Unlock()
	if ownHostname == "" {
		ownHostname = hostnameFor(name)
	}

	env := append([]string(nil), c.Config.Env...)
	env = mergeEnv(env, []string{"HOSTNAME=" + ownHostname})

	cfg := shim.Config{
		ID:          c.ID,
		Args:        append([]string{c.Path}, c.Args...),
		Env:         env,
		User:        c.Config.User,
		GroupAdd:    c.HostConfig.GroupAdd,
		WorkingDir:  c.Config.WorkingDir,
		Tty:         c.Config.Tty,
		OpenStdin:   c.Config.OpenStdin,
		StdinOnce:   c.Config.StdinOnce,
		StopSignal:  c.Config.StopSignal,
		Hostname:    ownHostname,
		Privileged:  c.HostConfig.Privileged,
		ConsoleSize: consoleSize(c.HostConfig.ConsoleSize),
		Listen:      fmt.Sprintf(":%d", d.opts.ShimPort),
	}

	ctr := c.image.
		// The shim runs as root so that it can run processes as any user.
		WithUser("0:0").
		WithMountedFile(shimBinPath, d.shimFile)

	for i, a := range archives {
		p := fmt.Sprintf("%s/archives/%d.tar", shimDir, i)
		ctr = ctr.WithMountedFile(p, d.dag.Host().File(a.Tar))
		a.Tar = p
		cfg.Archives = append(cfg.Archives, a)
	}

	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	ctr = ctr.WithMountedFile(shimConfigPath, d.dag.File("config.json", string(b)))

	if ctr, err = d.withMounts(ctx, ctr, c); err != nil {
		return err
	}
	ctr = d.withBindings(ctr, c)
	ctr = ctr.WithExposedPort(d.opts.ShimPort, core.ContainerWithExposedPortOpts{Description: "dogger shim"})

	svc := ctr.AsService(core.ContainerAsServiceOpts{
		Args:                     []string{shimBinPath, "shim", shimConfigPath},
		DisableDaggerInDagger:    true,
		InsecureRootCapabilities: c.HostConfig.Privileged,
	})
	// Containers are reachable by name because it is their hostname. Names
	// that can't be hostnames are refused when containers are made.
	hostname := hostnameFor(name)
	svc = svc.WithHostname(hostname)

	if svc, err = svc.Start(ctx); err != nil {
		return fmt.Errorf("start service for container: %w", withExecOutput(err))
	}
	svcHostname, err := svc.Hostname(ctx)
	if err != nil {
		return fmt.Errorf("get container's service hostname: %w", err)
	}
	shimPort, err := svc.EndpointByPort(d.opts.ShimPort).TCPPort(ctx)
	if err != nil {
		return fmt.Errorf("get container's shim port: %w", err)
	}

	client := &shim.Client{Addr: net.JoinHostPort(svcHostname, strconv.Itoa(shimPort)), HTTP: d.shimClient}
	state, err := client.State(ctx)
	if err != nil {
		return fmt.Errorf("reach container's shim: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.svc = svc
	c.shim = client
	c.hostname = hostname
	if len(state.Addrs) > 0 {
		c.ip = state.Addrs[0]
	}
	return nil
}

// publishPorts listens on dogger's own ports for each of the container's
// published ports, forwarding connections to the container.
func (d *Daemon) publishPorts(c *Container) error {
	c.mu.Lock()
	bindings := network.PortMap{}
	maps.Copy(bindings, c.HostConfig.PortBindings)
	if c.HostConfig.PublishAllPorts {
		for p := range c.Config.ExposedPorts {
			if _, ok := bindings[p]; !ok {
				bindings[p] = []network.PortBinding{{}}
			}
		}
	}
	target := c.ip
	if target == "" {
		target = c.hostname
	}
	c.mu.Unlock()

	ports := network.PortMap{}
	var listeners []io.Closer
	fail := func(err error) error {
		for _, l := range listeners {
			l.Close()
		}
		return err
	}

	for p, bs := range bindings {
		if p.Proto() != network.TCP {
			continue
		}
		if len(bs) == 0 {
			bs = []network.PortBinding{{}}
		}
		for _, b := range bs {
			hostPort := b.HostPort
			if start, _, ok := strings.Cut(hostPort, "-"); ok {
				hostPort = start
			}
			if hostPort == "" {
				hostPort = "0"
			}
			lis, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", hostPort))
			if err != nil {
				return fail(errorf(http.StatusInternalServerError, "driver failed programming external connectivity on endpoint %s (%s): Bind for 0.0.0.0:%s failed: port is already allocated", c.Name(), c.ID, hostPort))
			}
			listeners = append(listeners, lis)
			actual := strconv.Itoa(lis.Addr().(*net.TCPAddr).Port)
			ports[p] = append(ports[p], network.PortBinding{HostIP: netip.IPv4Unspecified(), HostPort: actual})
			go d.forward(lis, net.JoinHostPort(target, strconv.Itoa(int(p.Num()))))
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != statusRunning {
		return fail(nil)
	}
	c.listeners = append(c.listeners, listeners...)
	c.ports = ports
	return nil
}

func (d *Daemon) forward(lis net.Listener, addr string) {
	for {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			upstream, err := net.DialTimeout("tcp", addr, 10*time.Second)
			if err != nil {
				d.log.Debug("forward published port", "addr", addr, "err", err)
				return
			}
			defer upstream.Close()
			done := make(chan struct{})
			go func() {
				_, _ = io.Copy(upstream, conn)
				if tc, ok := upstream.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				close(done)
			}()
			_, _ = io.Copy(conn, upstream)
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			<-done
		}()
	}
}

func durationOr(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// startHealthcheck runs the container's healthcheck, if it has one, until it
// exits.
func (d *Daemon) startHealthcheck(c *Container) {
	hc := c.Config.Healthcheck
	if hc == nil || len(hc.Test) == 0 || hc.Test[0] == "NONE" {
		return
	}

	var cmd []string
	switch hc.Test[0] {
	case "CMD":
		cmd = hc.Test[1:]
	case "CMD-SHELL":
		shell := c.Config.Shell
		if len(shell) == 0 {
			shell = []string{"/bin/sh", "-c"}
		}
		cmd = append(append([]string(nil), shell...), strings.Join(hc.Test[1:], " "))
	default:
		return
	}

	interval := durationOr(hc.Interval, 30*time.Second)
	timeout := durationOr(hc.Timeout, 30*time.Second)
	startPeriod := durationOr(hc.StartPeriod, 0)
	startInterval := durationOr(hc.StartInterval, 5*time.Second)
	retries := hc.Retries
	if retries <= 0 {
		retries = 3
	}

	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	if c.stopHC != nil {
		c.stopHC()
	}
	c.stopHC = cancel
	c.health = &container.Health{Status: container.Starting, Log: []*container.HealthcheckResult{}}
	client := c.shim
	started := time.Now()
	c.mu.Unlock()

	go func() {
		for {
			inStartPeriod := time.Since(started) < startPeriod
			wait := interval
			c.mu.Lock()
			if inStartPeriod && c.health.Status == container.Starting {
				wait = startInterval
			}
			c.mu.Unlock()

			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}

			start := time.Now()
			res, err := client.Run(ctx, shim.RunRequest{Cmd: cmd, Timeout: timeout})
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				res = &shim.RunResult{ExitCode: -1, Output: err.Error()}
			}
			output := res.Output
			if len(output) > 4096 {
				output = output[:4096]
			}

			c.mu.Lock()
			h := c.health
			old := h.Status
			h.Log = append(h.Log, &container.HealthcheckResult{
				Start:    start,
				End:      time.Now(),
				ExitCode: res.ExitCode,
				Output:   output,
			})
			if len(h.Log) > 5 {
				h.Log = h.Log[len(h.Log)-5:]
			}
			if res.ExitCode == 0 {
				h.Status = container.Healthy
				h.FailingStreak = 0
			} else if !inStartPeriod || old != container.Starting {
				h.FailingStreak++
				if h.FailingStreak >= retries {
					h.Status = container.Unhealthy
				}
			}
			status := h.Status
			c.notifyLocked()
			c.mu.Unlock()

			if status != old {
				d.event("container", "health_status: "+string(status), c.ID, map[string]string{"name": c.Name()})
			}
		}
	}()
}
