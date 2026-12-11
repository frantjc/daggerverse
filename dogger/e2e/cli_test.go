//go:build e2e && docker

package e2e

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCLIRun(t *testing.T) {
	t.Parallel()
	require.Equal(t, "hello from dogger\n", mustDocker(t, "run", "--rm", alpine, "echo", "hello from dogger"))
}

func TestCLIExitCode(t *testing.T) {
	t.Parallel()
	code, stdout, stderr := docker(t, "", "run", "--rm", alpine, "sh", "-c", "echo out; echo err >&2; exit 3")
	require.Equal(t, 3, code)
	require.Equal(t, "out\n", stdout)
	require.True(t, strings.HasSuffix(stderr, "err\n"), "stderr %q", stderr)
}

func TestCLIHostname(t *testing.T) {
	t.Parallel()
	code, _, stderr := docker(t, "", "run", "--rm", "--hostname", "custom", alpine, "hostname")
	require.NotZero(t, code, "ran a container with a hostname other than its name")
	require.Contains(t, stderr, "hostname")
}

func TestCLIHostnameIsName(t *testing.T) {
	t.Parallel()
	name := unique("cli-named")
	out := mustDocker(t, "run", "--rm", "--name", name, "--hostname", name, alpine, "hostname")
	require.True(t, strings.HasPrefix(out, name), "hostname %q, want %s", out, name)
}

func TestCLIStdin(t *testing.T) {
	t.Parallel()
	code, stdout, stderr := docker(t, "piped\n", "run", "--rm", "-i", alpine, "cat")
	require.Zero(t, code, "stderr: %s", stderr)
	require.Equal(t, "piped\n", stdout)
}

func TestCLIBuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM "+alpine+"\nARG GREETING\nRUN echo \"$GREETING\" > /greeting\nCMD [\"cat\", \"/greeting\"]\n"), 0o644))
	tag := unique("dogger-e2e-cli") + ":built"
	cleanup(t, "rmi", "-f", tag)
	mustDocker(t, "build", "--build-arg", "GREETING=built", "-t", tag, dir)
	require.Equal(t, "built\n", mustDocker(t, "run", "--rm", tag))
}

func TestCLINetworking(t *testing.T) {
	t.Parallel()
	net1, web, alias := unique("cli-net"), unique("cli-web"), unique("cli-www")
	mustDocker(t, "network", "create", net1)
	cleanup(t, "network", "rm", net1)
	mustDocker(t, "run", "-d", "--name", web, "--network", net1, "--network-alias", alias, "-p", "80", "docker.io/library/nginx:1.29-alpine")
	cleanup(t, "rm", "-f", web)

	// Other containers on the network reach it by name and alias.
	for _, host := range []string{web, alias} {
		code, stdout, stderr := docker(t, "", "run", "--rm", "--network", net1, alpine, "sh", "-c",
			fmt.Sprintf("for i in $(seq 1 30); do wget -qO- http://%s && exit 0; sleep 1; done; exit 1", host))
		require.Zero(t, code, "reach %s: %s", host, stderr)
		require.Contains(t, stdout, "nginx")
	}

	// Its published port is reachable where the Docker Engine API is.
	published := strings.TrimSpace(mustDocker(t, "port", web, "80/tcp"))
	_, port, err := net.SplitHostPort(strings.Split(published, "\n")[0])
	require.NoError(t, err, "docker port printed %q", published)
	u, err := url.Parse(os.Getenv("DOCKER_HOST"))
	require.NoError(t, err)
	addr := "http://" + net.JoinHostPort(u.Hostname(), port)
	require.True(t, eventually(t, 30*time.Second, func() bool {
		res, err := http.Get(addr)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return strings.Contains(string(b), "nginx")
	}), "couldn't reach the published port at %s", addr)
}

func TestCLIExecCpLogs(t *testing.T) {
	t.Parallel()
	name := unique("cli-sleeper")
	mustDocker(t, "run", "-d", "--name", name, alpine, "sh", "-c", "echo started; exec sleep 300")
	cleanup(t, "rm", "-f", name)

	require.Equal(t, "42\n", mustDocker(t, "exec", name, "sh", "-c", "echo $((40 + 2))"))
	code, _, _ := docker(t, "", "exec", name, "sh", "-c", "exit 7")
	require.Equal(t, 7, code)

	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.txt"), filepath.Join(dir, "out.txt")
	require.NoError(t, os.WriteFile(in, []byte("copied\n"), 0o644))
	mustDocker(t, "cp", in, name+":/tmp/in.txt")
	require.Equal(t, "copied\n", mustDocker(t, "exec", name, "cat", "/tmp/in.txt"))
	mustDocker(t, "cp", name+":/tmp/in.txt", out)
	b, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, "copied\n", string(b))

	require.True(t, eventually(t, 30*time.Second, func() bool {
		return strings.Contains(mustDocker(t, "logs", name), "started")
	}), "logs never showed that it started")

	mustDocker(t, "stop", "-t", "1", name)
	require.Equal(t, "exited", strings.TrimSpace(mustDocker(t, "inspect", "-f", "{{.State.Status}}", name)))
	mustDocker(t, "rm", name)
}

func TestCLIVolumes(t *testing.T) {
	t.Parallel()
	vol := unique("cli-data")
	mustDocker(t, "volume", "create", vol)
	cleanup(t, "volume", "rm", "-f", vol)
	mustDocker(t, "run", "--rm", "-v", vol+":/data", alpine, "sh", "-c", "echo persisted > /data/file")
	require.Equal(t, "persisted\n", mustDocker(t, "run", "--rm", "-v", vol+":/data", alpine, "cat", "/data/file"))
}

func TestCLIPsAndInspect(t *testing.T) {
	t.Parallel()
	name, label := unique("cli-ps"), unique("cli-label")
	mustDocker(t, "run", "-d", "--name", name, "--label", label+"=yes", alpine, "sleep", "300")
	cleanup(t, "rm", "-f", name)

	require.Equal(t, name+" running\n", mustDocker(t, "ps", "--filter", "label="+label, "--format", "{{.Names}} {{.State}}"))
	require.Equal(t, "/"+name+" true "+alpine+"\n", mustDocker(t, "inspect", "-f", "{{.Name}} {{.State.Running}} {{.Config.Image}}", name))
}

func TestCLISaveLoad(t *testing.T) {
	t.Parallel()
	tag := unique("dogger-e2e-cli/alpine") + ":saved"
	tarball := filepath.Join(t.TempDir(), "image.tar")
	mustDocker(t, "tag", alpine, tag)
	cleanup(t, "rmi", "-f", tag)
	mustDocker(t, "save", "-o", tarball, tag)
	mustDocker(t, "rmi", tag)
	code, _, _ := docker(t, "", "image", "inspect", tag)
	require.NotZero(t, code, "inspected a removed tag")
	require.Contains(t, mustDocker(t, "load", "-i", tarball), tag)
	require.Equal(t, "loaded\n", mustDocker(t, "run", "--rm", tag, "echo", "loaded"))
}
