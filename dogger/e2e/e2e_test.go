package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

func TestVersion(t *testing.T) {
	t.Parallel()
	res, err := cli.ServerVersion(testContext(t), client.ServerVersionOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, res.APIVersion)
	require.Equal(t, "linux", res.Os)
}

func TestRun(t *testing.T) {
	t.Parallel()
	code, stdout, _ := runToExit(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"echo", "hello from dogger"}}})
	require.Zero(t, code)
	require.Equal(t, "hello from dogger\n", stdout)
}

func TestExitCodeAndStreams(t *testing.T) {
	t.Parallel()
	code, stdout, stderr := sh(t, "echo out; echo err >&2; exit 3")
	require.EqualValues(t, 3, code)
	require.Equal(t, "out\n", stdout)
	require.Equal(t, "err\n", stderr)
}

func TestStdioAsUser(t *testing.T) {
	t.Parallel()
	// Images that run as a user other than root, e.g. nginx-unprivileged, link
	// their logs to /dev/stdout and /dev/stderr, which they must be able to
	// open again, as with Docker.
	id := create(t, client.ContainerCreateOptions{Config: &container.Config{
		User: "65534:65534",
		Cmd:  []string{"sh", "-c", "echo out > /dev/stdout && echo err > /dev/stderr"},
	}})
	start(t, id)
	require.Zero(t, wait(t, id))
	stdout, stderr := logs(t, id)
	require.Equal(t, "out\n", stdout)
	require.Equal(t, "err\n", stderr)
}

func TestCommandNotFound(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Image: alpine, Config: &container.Config{Cmd: []string{"no-such-command"}}})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.WithoutCancel(t.Context()), res.ID, client.ContainerRemoveOptions{Force: true})
	})
	_, err = cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{})
	require.Error(t, err, "started a container whose command doesn't exist")
	require.Equal(t, 127, inspect(t, res.ID).State.ExitCode)
}

// TestConfig checks that a container runs as its config says.
func TestConfig(t *testing.T) {
	t.Parallel()
	_, stdout, _ := runToExit(t, client.ContainerCreateOptions{Config: &container.Config{
		Cmd:        []string{"sh", "-c", `echo "$GREETING $(pwd) $(id -u):$(id -g)"`},
		Env:        []string{"GREETING=hi"},
		WorkingDir: "/tmp",
		User:       "nobody",
	}})
	require.Equal(t, "hi /tmp 65534:65534\n", stdout)
}

func TestTTY(t *testing.T) {
	t.Parallel()
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Tty: true, Cmd: []string{"sh", "-c", "test -t 1 && echo tty"}}})
	require.Zero(t, wait(t, id))
	// A TTY's output isn't multiplexed.
	rc, err := cli.ContainerLogs(testContext(t), id, client.ContainerLogsOptions{ShowStdout: true})
	require.NoError(t, err)
	defer rc.Close()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.Equal(t, "tty", strings.TrimSpace(string(b)))
}

func TestStdin(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	id := create(t, client.ContainerCreateOptions{Config: &container.Config{
		Cmd:          []string{"cat"},
		OpenStdin:    true,
		StdinOnce:    true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	}})
	attached, err := cli.ContainerAttach(ctx, id, client.ContainerAttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
	require.NoError(t, err)
	defer attached.Close()
	start(t, id)

	_, err = attached.Conn.Write([]byte("piped\n"))
	require.NoError(t, err)
	require.NoError(t, attached.CloseWrite())
	var stdout, stderr bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, &stderr, attached.Reader)
	require.NoError(t, err)
	require.Equal(t, "piped\n", stdout.String(), "stderr: %s", stderr.String())
	require.Zero(t, wait(t, id))
}

func TestExec(t *testing.T) {
	t.Parallel()
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sleep", "300"}}})

	code, stdout, _ := exec(t, id, "sh", "-c", "echo $((40 + 2))")
	require.Zero(t, code)
	require.Equal(t, "42\n", stdout)

	code, _, _ = exec(t, id, "sh", "-c", "exit 7")
	require.Equal(t, 7, code)

	// Processes run with exec share the container's filesystem.
	exec(t, id, "sh", "-c", "echo shared > /tmp/shared")
	_, stdout, _ = exec(t, id, "cat", "/tmp/shared")
	require.Equal(t, "shared\n", stdout)
}

func TestLogsAndTop(t *testing.T) {
	t.Parallel()
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sh", "-c", "echo started; exec sleep 300"}}})
	require.True(t, eventually(t, 30*time.Second, func() bool {
		stdout, _ := logs(t, id)
		return stdout == "started\n"
	}), "never logged that it started")

	top, err := cli.ContainerTop(testContext(t), id, client.ContainerTopOptions{})
	require.NoError(t, err)
	require.True(t, func() bool {
		for _, p := range top.Processes {
			if strings.Contains(strings.Join(p, " "), "sleep 300") {
				return true
			}
		}
		return false
	}(), "top didn't list the container's process: %v", top.Processes)
}

func TestCopy(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sleep", "300"}}})

	_, err := cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{
		DestinationPath: "/tmp",
		Content:         tarball(t, map[string]string{"dir/in.txt": "copied"}),
	})
	require.NoError(t, err)
	_, stdout, _ := exec(t, id, "cat", "/tmp/dir/in.txt")
	require.Equal(t, "copied", stdout)

	res, err := cli.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: "/tmp/dir"})
	require.NoError(t, err)
	defer res.Content.Close()
	require.Equal(t, "dir", res.Stat.Name)
	require.True(t, res.Stat.Mode.IsDir(), "mode %v", res.Stat.Mode)
	require.Equal(t, "copied", untar(t, res.Content)["dir/in.txt"])
}

func TestExport(t *testing.T) {
	t.Parallel()
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sh", "-c", "echo exported > /exported; exec sleep 300"}}})
	require.True(t, eventually(t, 30*time.Second, func() bool {
		code, _, _ := exec(t, id, "test", "-f", "/exported")
		return code == 0
	}), "the container never wrote its file")

	rc, err := cli.ContainerExport(testContext(t), id, client.ContainerExportOptions{})
	require.NoError(t, err)
	defer rc.Close()
	files := untar(t, rc)
	require.Equal(t, "exported\n", files["exported"], "export is missing a file that the container wrote")
	require.Contains(t, files, "etc/passwd", "export is missing the image's files")
	for name := range files {
		require.False(t, strings.HasPrefix(name, "proc/") || strings.HasPrefix(name, ".dogger/"), "export includes %s", name)
	}
}

func TestSignals(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)

	killed := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sleep", "300"}}})
	_, err := cli.ContainerKill(ctx, killed, client.ContainerKillOptions{Signal: "SIGUSR1"})
	require.NoError(t, err)
	require.EqualValues(t, 128+10, wait(t, killed), "exit code after SIGUSR1")

	_, err = cli.ContainerKill(ctx, killed, client.ContainerKillOptions{Signal: "NOPE"})
	require.Error(t, err, "killed with an invalid signal")

	stopped := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sleep", "300"}, StopSignal: "SIGINT"}})
	timeout := 5
	_, err = cli.ContainerStop(ctx, stopped, client.ContainerStopOptions{Timeout: &timeout})
	require.NoError(t, err)
	state := inspect(t, stopped).State
	require.Equal(t, container.StateExited, state.Status)
	require.Equal(t, 128+2, state.ExitCode, "exit code after stopping with SIGINT")
}

func TestRestartAndRename(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sh", "-c", "echo run; exec sleep 300"}}})

	timeout := 1
	_, err := cli.ContainerRestart(ctx, id, client.ContainerRestartOptions{Timeout: &timeout})
	require.NoError(t, err)
	var stdout string
	restarted := eventually(t, 30*time.Second, func() bool {
		stdout, _ = logs(t, id)
		return stdout == "run\nrun\n"
	})
	require.True(t, restarted, "logs after restart %q, want two runs", stdout)

	name := unique("renamed")
	_, err = cli.ContainerRename(ctx, id, client.ContainerRenameOptions{NewName: name})
	require.NoError(t, err)
	require.Equal(t, id, inspect(t, name).ID)
}

func TestHealthcheck(t *testing.T) {
	t.Parallel()
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{
		Cmd: []string{"sh", "-c", "sleep 2; touch /healthy; exec sleep 300"},
		Healthcheck: &container.HealthConfig{
			Test:     []string{"CMD", "test", "-f", "/healthy"},
			Interval: time.Second,
			Retries:  30,
		},
	}})
	var health *container.Health
	healthy := eventually(t, time.Minute, func() bool {
		health = inspect(t, id).State.Health
		return health != nil && health.Status == container.Healthy
	})
	require.True(t, healthy, "never became healthy: %+v", health)
}

func TestVolumes(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	name := unique("e2e-vol")
	_, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.VolumeRemove(context.WithoutCancel(t.Context()), name, client.VolumeRemoveOptions{Force: true})
	})

	mounts := []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/data"}}
	code, _, stderr := runToExit(t, client.ContainerCreateOptions{
		Config:     &container.Config{Cmd: []string{"sh", "-c", "echo persisted > /data/file"}},
		HostConfig: &container.HostConfig{Mounts: mounts},
	})
	require.Zero(t, code, "write to volume: %s", stderr)
	_, stdout, _ := runToExit(t, client.ContainerCreateOptions{
		Config:     &container.Config{Cmd: []string{"cat", "/data/file"}},
		HostConfig: &container.HostConfig{Mounts: mounts},
	})
	require.Equal(t, "persisted\n", stdout)
}

func TestNetworking(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	const nginx = "docker.io/library/nginx:1.29-alpine"
	require.NoError(t, pull(ctx, nginx))

	net1 := unique("e2e-net")
	created, err := cli.NetworkCreate(ctx, net1, client.NetworkCreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.NetworkRemove(context.WithoutCancel(t.Context()), created.ID, client.NetworkRemoveOptions{})
	})

	web := unique("web")
	port := network.MustParsePort("80/tcp")
	id := run(t, client.ContainerCreateOptions{
		Name:       web,
		Image:      nginx,
		Config:     &container.Config{ExposedPorts: network.PortSet{port: {}}},
		HostConfig: &container.HostConfig{PortBindings: network.PortMap{port: {{}}}},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			net1: {Aliases: []string{"www"}},
		}},
	})

	// Other containers on the network reach it by name and alias.
	for _, host := range []string{web, "www"} {
		code, stdout, stderr := runToExit(t, client.ContainerCreateOptions{
			Config: &container.Config{Cmd: []string{"sh", "-c", fmt.Sprintf(
				"for i in $(seq 1 30); do wget -qO- http://%s && exit 0; sleep 1; done; exit 1", host)}},
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(net1)},
		})
		require.Zero(t, code, "reach %s: %s", host, stderr)
		require.Contains(t, stdout, "nginx")
	}

	// Its published port is reachable where the Docker Engine API is.
	ports := inspect(t, id).NetworkSettings.Ports
	bindings := ports[port]
	require.NotEmpty(t, bindings, "port %s wasn't published: %v", port, ports)
	require.NotEmpty(t, bindings[0].HostPort, "port %s wasn't published: %v", port, ports)
	u, err := url.Parse(cli.DaemonHost())
	require.NoError(t, err)
	addr := "http://" + net.JoinHostPort(u.Hostname(), bindings[0].HostPort)
	require.True(t, eventually(t, 30*time.Second, func() bool {
		res, err := http.Get(addr)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return strings.Contains(string(b), "nginx")
	}), "couldn't reach the published port at %s", addr)

	// It's labeled, as Docker Desktop labels it, with the address that it can
	// be reached at, the container's own, which the client can reach though
	// it may not resolve the container's name.
	inspected := inspect(t, id)
	label := inspected.Config.Labels["desktop.docker.io/ports/80/tcp"]
	var ip string
	for _, ep := range inspected.NetworkSettings.Networks {
		if ep.IPAddress.IsValid() {
			ip = ep.IPAddress.String()
		}
	}
	require.NotEmpty(t, ip, "no IP address: %v", inspected.NetworkSettings.Networks)
	require.Equal(t, net.JoinHostPort(ip, "80"), label)
	res, err := http.Get("http://" + label)
	require.NoError(t, err, "reach the published port at its label's address")
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	require.Contains(t, string(b), "nginx")

	// The label isn't the container's own.
	containers, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	require.NoError(t, err)
	for _, c := range containers.Items {
		if c.ID == id {
			require.NotContains(t, c.Labels, "desktop.docker.io/ports/80/tcp")
		}
	}
}

func TestBuild(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	tag := "dogger-e2e:" + unique("build")
	greeting := "built"
	res, err := cli.ImageBuild(ctx, tarball(t, map[string]string{
		"Dockerfile": "FROM " + alpine + "\nARG GREETING\nRUN echo \"$GREETING\" > /greeting\nCMD [\"cat\", \"/greeting\"]\n",
	}), client.ImageBuildOptions{
		Tags:      []string{tag},
		BuildArgs: map[string]*string{"GREETING": &greeting},
		Version:   build.BuilderV1,
		Remove:    true,
	})
	require.NoError(t, err)
	defer res.Body.Close()
	scanner := bufio.NewScanner(res.Body)
	for scanner.Scan() {
		var m jsonstream.Message
		if err := json.Unmarshal(scanner.Bytes(), &m); err == nil {
			require.Nil(t, m.Error, "build failed")
		}
	}
	t.Cleanup(func() {
		_, _ = cli.ImageRemove(context.WithoutCancel(t.Context()), tag, client.ImageRemoveOptions{Force: true})
	})

	_, stdout, _ := runToExit(t, client.ContainerCreateOptions{Image: tag})
	require.Equal(t, "built\n", stdout)
}

func TestImageTagSaveLoad(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	tag := "dogger-e2e/alpine:" + unique("save")
	_, err := cli.ImageTag(ctx, client.ImageTagOptions{Source: alpine, Target: tag})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.ImageRemove(context.WithoutCancel(t.Context()), tag, client.ImageRemoveOptions{Force: true})
	})

	saved, err := cli.ImageSave(ctx, []string{tag})
	require.NoError(t, err)
	tarball, err := io.ReadAll(saved)
	saved.Close()
	require.NoError(t, err)

	_, err = cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{})
	require.NoError(t, err)
	_, err = cli.ImageInspect(ctx, tag)
	require.Error(t, err, "inspected a removed tag")

	loaded, err := cli.ImageLoad(ctx, bytes.NewReader(tarball))
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, loaded)
	loaded.Close()

	_, err = cli.ImageInspect(ctx, tag)
	require.NoError(t, err, "inspect loaded image")
	_, stdout, _ := runToExit(t, client.ContainerCreateOptions{Image: tag, Config: &container.Config{Cmd: []string{"echo", "loaded"}}})
	require.Equal(t, "loaded\n", stdout)
}

func TestList(t *testing.T) {
	t.Parallel()
	label := unique("e2e-list")
	id := run(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sleep", "300"}, Labels: map[string]string{label: "yes"}}})
	res, err := cli.ContainerList(testContext(t), client.ContainerListOptions{Filters: make(client.Filters).Add("label", label+"=yes")})
	require.NoError(t, err)
	require.Len(t, res.Items, 1)
	require.Equal(t, id, res.Items[0].ID)
	require.Equal(t, container.StateRunning, res.Items[0].State)
}

// TestUnsupported checks that dogger refuses what Dagger can't do rather than
// half-doing it.
func TestUnsupported(t *testing.T) {
	t.Parallel()
	long := unique(strings.Repeat("l", 30))
	for what, opts := range map[string]client.ContainerCreateOptions{
		// A container's name is its hostname, to which Dagger adds its domain.
		"hostname":    {Image: alpine, Config: &container.Config{Hostname: "custom"}},
		"other name":  {Name: unique("named"), Image: alpine, Config: &container.Config{Hostname: "custom"}},
		"domain name": {Image: alpine, Config: &container.Config{Domainname: "example.com"}},
		"dotted name": {Name: unique("my.app"), Image: alpine},
		"extra host":  {Image: alpine, HostConfig: &container.HostConfig{ExtraHosts: []string{"example.com:127.0.0.1"}}},
		"udp port": {Image: alpine, HostConfig: &container.HostConfig{PortBindings: network.PortMap{
			network.MustParsePort("53/udp"): {{}},
		}}},
		"host network": {Image: alpine, HostConfig: &container.HostConfig{NetworkMode: network.NetworkHost}},
		// Only a privileged container's own hostname can be other than its
		// service's.
		"long hostname": {Name: long, Image: alpine, Config: &container.Config{Hostname: long}},
		"memory limit":  {Image: alpine, HostConfig: &container.HostConfig{Resources: container.Resources{Memory: 64 << 20}}},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			ctx := testContext(t)
			res, err := cli.ContainerCreate(ctx, opts)
			if err == nil {
				_, _ = cli.ContainerRemove(ctx, res.ID, client.ContainerRemoveOptions{Force: true})
			}
			require.Error(t, err, "created a container with a %s", what)
		})
	}
}

// TestPrivilegedLongHostname checks that a privileged container may have the
// whole of a name too long to be its service's hostname as its own hostname,
// as kind's nodes ask, however it's looked at.
func TestPrivilegedLongHostname(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	name := unique("privileged-" + strings.Repeat("p", 20))
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:       name,
		Image:      alpine,
		Config:     &container.Config{Hostname: name, Cmd: []string{"sh", "-c", `echo "$(hostname) $(cat /etc/hostname) $HOSTNAME"`}},
		HostConfig: &container.HostConfig{Privileged: true},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.WithoutCancel(t.Context()), created.ID, client.ContainerRemoveOptions{Force: true})
	})
	require.Equal(t, name, inspect(t, created.ID).Config.Hostname)
	require.True(t, func() bool {
		for _, w := range created.Warnings {
			if strings.Contains(w, "shortened") && strings.Contains(w, name) {
				return true
			}
		}
		return false
	}(), "create warnings %q don't say that the service's hostname was shortened", created.Warnings)

	start(t, created.ID)
	require.Zero(t, wait(t, created.ID))
	stdout, stderr := logs(t, created.ID)
	require.Equal(t, name+" "+name+" "+name+"\n", stdout, "stderr: %s", stderr)
}

// TestWarnings checks that dogger says what it is wherever Docker gives
// warnings.
func TestWarnings(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	const dogger = "You are using Dogger"
	hasDogger := func(warnings []string) bool {
		for _, w := range warnings {
			if strings.HasPrefix(w, dogger) {
				return true
			}
		}
		return false
	}

	info, err := cli.Info(ctx, client.InfoOptions{})
	require.NoError(t, err)
	require.True(t, hasDogger(info.Info.Warnings), "info warnings %q", info.Info.Warnings)

	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Image: alpine})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.WithoutCancel(t.Context()), created.ID, client.ContainerRemoveOptions{Force: true})
	})
	require.True(t, hasDogger(created.Warnings), "create warnings %q", created.Warnings)

	volumes, err := cli.VolumeList(ctx, client.VolumeListOptions{})
	require.NoError(t, err)
	require.True(t, hasDogger(volumes.Warnings), "volume list warnings %q", volumes.Warnings)

	nw, err := cli.NetworkCreate(ctx, unique("e2e-warn"), client.NetworkCreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.NetworkRemove(context.WithoutCancel(t.Context()), nw.ID, client.NetworkRemoveOptions{})
	})
	require.True(t, hasDogger(nw.Warning), "network create warnings %q", nw.Warning)
}

// TestLongName checks that a container may have a name too long to be its
// hostname, as Ryuk's are, and that its hostname is then a shortened one,
// which dogger warns of.
func TestLongName(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	name := unique("reaper_" + strings.Repeat("l", 40))
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   name,
		Image:  alpine,
		Config: &container.Config{Cmd: []string{"hostname"}},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.WithoutCancel(t.Context()), created.ID, client.ContainerRemoveOptions{Force: true})
	})

	hostname := inspect(t, created.ID).Config.Hostname
	require.LessOrEqual(t, len(hostname), 23, "hostname %q", hostname)
	require.True(t, strings.HasPrefix(hostname, "reaper-lll"), "hostname %q", hostname)
	require.True(t, func() bool {
		for _, w := range created.Warnings {
			if strings.Contains(w, "shortened") && strings.Contains(w, hostname) {
				return true
			}
		}
		return false
	}(), "create warnings %q don't say that the hostname was shortened", created.Warnings)

	start(t, created.ID)
	require.Zero(t, wait(t, created.ID))
	stdout, _ := logs(t, created.ID)
	require.True(t, strings.HasPrefix(stdout, hostname), "hostname %q, want %s", stdout, hostname)

	// Renaming to a long name shortens it too.
	renamed := unique("renamed_" + strings.Repeat("r", 40))
	_, err = cli.ContainerRename(ctx, created.ID, client.ContainerRenameOptions{NewName: renamed})
	require.NoError(t, err)
	hostname = inspect(t, created.ID).Config.Hostname
	require.LessOrEqual(t, len(hostname), 23, "hostname %q", hostname)
	require.True(t, strings.HasPrefix(hostname, "renamed-rrr"), "hostname %q", hostname)
}

// TestHostnameIsName checks that a container may be given its own name as its
// hostname, as kind does its nodes.
func TestHostnameIsName(t *testing.T) {
	t.Parallel()
	name := unique("named")
	code, stdout, stderr := runToExit(t, client.ContainerCreateOptions{
		Name:   name,
		Config: &container.Config{Hostname: name, Cmd: []string{"sh", "-c", `echo "$HOSTNAME $(hostname)"`}},
	})
	require.Zero(t, code, "stderr: %s", stderr)
	require.True(t, strings.HasPrefix(stdout, name+" "+name), "stdout %q, want %s as $HOSTNAME and hostname", stdout, name)
}

// TestHostnameDefault checks that a container's hostname is its name, however
// it's looked at.
func TestHostnameDefault(t *testing.T) {
	t.Parallel()
	name := unique("Default_Host")
	want := strings.ToLower(strings.ReplaceAll(name, "_", "-"))
	id := create(t, client.ContainerCreateOptions{
		Name:   name,
		Config: &container.Config{Cmd: []string{"sh", "-c", `echo "$HOSTNAME $(hostname)"`}},
	})
	require.Equal(t, want, inspect(t, id).Config.Hostname)
	start(t, id)
	require.Zero(t, wait(t, id))
	stdout, _ := logs(t, id)
	require.True(t, strings.HasPrefix(stdout, want+" "+want), "stdout %q, want %s as $HOSTNAME and hostname", stdout, want)

	renamed := unique("renamed")
	_, err := cli.ContainerRename(testContext(t), id, client.ContainerRenameOptions{NewName: renamed})
	require.NoError(t, err)
	require.Equal(t, renamed, inspect(t, id).Config.Hostname)
}
