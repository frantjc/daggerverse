//go:build testcontainers

package e2e

import (
	"context"
	"io"
	"net/http"
	"os"
	osexec "os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"
	tcwait "github.com/testcontainers/testcontainers-go/wait"
)

// These tests drive dogger with testcontainers-go, which finds it by
// $DOCKER_HOST. Ryuk, testcontainers' reaper, runs for them, as it does by
// default for testcontainers' users, but each test terminates what it starts
// all the same. testcontainers reads whether Ryuk is disabled once per
// process, so TestTestcontainersRyuk, which depends on it being enabled, says
// so for the process of its own that it runs.

const nginx = "docker.io/library/nginx:1.29-alpine"

// TestTestcontainersHTTP checks that a container's published port is where
// testcontainers says it is once its wait strategy passes.
func TestTestcontainersHTTP(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	ctr, err := testcontainers.Run(ctx, nginx,
		testcontainers.WithExposedPorts("80/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute, tcwait.ForHTTP("/").WithPort("80/tcp")),
	)
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)

	endpoint, err := ctr.PortEndpoint(ctx, "80/tcp", "http")
	require.NoError(t, err)
	res, err := http.Get(endpoint)
	require.NoError(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Contains(t, string(b), "nginx")
}

// TestTestcontainersWaitForLog checks that testcontainers sees a container's
// logs, as its log wait strategy needs to, and that it can exec in and copy
// files to and from it.
func TestTestcontainersWaitForLog(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	ctr, err := testcontainers.Run(ctx, alpine,
		testcontainers.WithCmd("sh", "-c", "echo ready; exec sleep 300"),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute, tcwait.ForLog("ready")),
	)
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)

	code, out, err := ctr.Exec(ctx, []string{"sh", "-c", "echo $((40 + 2))"}, tcexec.Multiplexed())
	require.NoError(t, err)
	require.Zero(t, code)
	b, err := io.ReadAll(out)
	require.NoError(t, err)
	require.Equal(t, "42\n", string(b))

	require.NoError(t, ctr.CopyToContainer(ctx, []byte("copied\n"), "/tmp/in.txt", 0o644))
	rc, err := ctr.CopyFileFromContainer(ctx, "/tmp/in.txt")
	require.NoError(t, err)
	defer rc.Close()
	b, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.Equal(t, "copied\n", string(b))
}

// ryukLabel, when set, makes TestTestcontainersRyuk the child process that it
// runs: one with Ryuk, that leaves a container with this label behind.
const ryukLabel = "DOGGER_E2E_RYUK_LABEL"

// TestTestcontainersRyuk checks that Ryuk, testcontainers' reaper, which
// mounts the Docker socket, works with dogger: that it removes what a test
// process leaves behind once that process exits. testcontainers reads whether
// Ryuk is disabled once per process, so the test runs itself again, with Ryuk,
// in a process that starts a container and exits without removing it.
func TestTestcontainersRyuk(t *testing.T) {
	if label := os.Getenv(ryukLabel); label != "" {
		ctr, err := testcontainers.Run(testContext(t), alpine,
			testcontainers.WithCmd("sleep", "300"),
			testcontainers.WithLabels(map[string]string{label: "yes"}),
		)
		require.NoError(t, err)
		_ = ctr // Left for Ryuk.
		return
	}

	t.Parallel()
	ctx := testContext(t)
	label := unique("tc-ryuk")
	filters := make(client.Filters).Add("label", label+"=yes")
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		res, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err == nil {
			for _, c := range res.Items {
				_, _ = cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
			}
		}
	})

	cmd := osexec.CommandContext(ctx, os.Args[0], "-test.run", "^"+regexp.QuoteMeta(t.Name())+"$", "-test.count", "1", "-test.v")
	cmd.Env = append(os.Environ(),
		ryukLabel+"="+label,
		"TESTCONTAINERS_RYUK_DISABLED=false",
		"TESTCONTAINERS_RYUK_RECONNECTION_TIMEOUT=5s",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "test with Ryuk: %s", out)

	var left []string
	reaped := eventually(t, 2*time.Minute, func() bool {
		res, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		require.NoError(t, err)
		left = left[:0]
		for _, c := range res.Items {
			left = append(left, c.ID)
		}
		return len(left) == 0
	})
	require.True(t, reaped, "Ryuk didn't remove %v; test with Ryuk: %s", left, out)
}

// TestTestcontainersNetwork checks that containers on a network that
// testcontainers creates reach each other by alias.
func TestTestcontainersNetwork(t *testing.T) {
	t.Parallel()
	ctx := testContext(t)
	nw, err := network.New(ctx)
	testcontainers.CleanupNetwork(t, nw)
	require.NoError(t, err)

	alias := unique("tc-www")
	web, err := testcontainers.Run(ctx, nginx,
		network.WithNetwork([]string{alias}, nw),
		testcontainers.WithExposedPorts("80/tcp"),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute, tcwait.ForListeningPort("80/tcp")),
	)
	testcontainers.CleanupContainer(t, web)
	require.NoError(t, err)

	curl, err := testcontainers.Run(ctx, alpine,
		network.WithNetwork(nil, nw),
		testcontainers.WithCmd("sh", "-c", "for i in $(seq 1 30); do wget -qO- http://"+alias+" && exit 0; sleep 1; done; exit 1"),
		testcontainers.WithWaitStrategyAndDeadline(time.Minute, tcwait.ForExit()),
	)
	testcontainers.CleanupContainer(t, curl)
	require.NoError(t, err)

	state, err := curl.State(ctx)
	require.NoError(t, err)
	rc, err := curl.Logs(ctx)
	require.NoError(t, err)
	defer rc.Close()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.Zero(t, state.ExitCode, "reach %s: %s", alias, b)
	require.True(t, strings.Contains(string(b), "nginx"), "logs %q", b)
}
