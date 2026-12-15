// Package e2e tests dogger end to end, as a Docker client sees it, through
// the Docker Engine API at $DOCKER_HOST. Run it in a Dagger container that
// dogger is bound to, e.g. with the dogger module's test function:
//
//	dagger call -m ./dogger test
//
// Unless $DOCKER_HOST is set and dogger answers there, the suite skips
// itself, so that go test ./... passes without dogger, and the suite doesn't run
// against Docker, where the tests of what is particular to dogger would fail.
//
// The tests that use the Docker Engine API's Go client are always built. The
// docker build tag adds those that use the docker CLI, which must be on
// $PATH, and the kind tag adds the test that kind, which must be on $PATH
// too, along with the docker CLI, can create a cluster. The testcontainers
// tag adds those that use testcontainers-go.
package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

const alpine = "docker.io/library/alpine:3.22"

// cli is the client that every test uses.
var cli *client.Client

func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

// runSuite runs the tests against dogger at $DOCKER_HOST, or skips them, and
// returns their exit code.
func runSuite(m *testing.M) int {
	if os.Getenv("DOCKER_HOST") == "" {
		fmt.Println("skipping dogger's end-to-end suite: $DOCKER_HOST is not set")
		return 0
	}

	// TestMain has no test, so no t.Context().
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var err error
	cli, err = client.New(client.FromEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "create Docker client:", err)
		return 1
	}

	// dogger may still be starting.
	for {
		if _, err = cli.Ping(ctx, client.PingOptions{}); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "dogger never answered:", err)
			return 1
		case <-time.After(time.Second):
		}
	}

	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "get Docker info:", err)
		return 1
	}
	if name := info.Info.OperatingSystem; name != "dogger" {
		fmt.Printf("skipping dogger's end-to-end suite: $DOCKER_HOST is %s, not dogger\n", name)
		_ = cli.Close()
		return 0
	}

	if err := pull(ctx, alpine); err != nil {
		fmt.Fprintln(os.Stderr, "pull", alpine+":", err)
		return 1
	}

	defer cli.Close()
	return m.Run()
}

// testContext returns a context that ends with the test or after a generous
// timeout, whichever comes first.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func pull(ctx context.Context, ref string) error {
	res, err := cli.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		return err
	}
	defer res.Close()
	return res.Wait(ctx)
}

// create creates a container that is removed when the test ends.
func create(t *testing.T, opts client.ContainerCreateOptions) string {
	t.Helper()
	ctx := testContext(t)
	if opts.Config == nil {
		opts.Config = &container.Config{}
	}
	if opts.Image == "" && opts.Config.Image == "" {
		opts.Image = alpine
	}
	res, err := cli.ContainerCreate(ctx, opts)
	require.NoError(t, err, "create container")
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.WithoutCancel(t.Context()), res.ID, client.ContainerRemoveOptions{Force: true})
	})
	return res.ID
}

func start(t *testing.T, id string) {
	t.Helper()
	_, err := cli.ContainerStart(testContext(t), id, client.ContainerStartOptions{})
	require.NoError(t, err, "start container")
}

// run creates and starts a container that is removed when the test ends.
func run(t *testing.T, opts client.ContainerCreateOptions) string {
	t.Helper()
	id := create(t, opts)
	start(t, id)
	return id
}

// wait waits for the container to exit and returns its exit code.
func wait(t *testing.T, id string) int64 {
	t.Helper()
	res := cli.ContainerWait(testContext(t), id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case w := <-res.Result:
		require.Nil(t, w.Error, "wait for container")
		return w.StatusCode
	case err := <-res.Error:
		require.NoError(t, err, "wait for container")
		return 0
	}
}

// logs returns the container's stdout and stderr.
func logs(t *testing.T, id string) (string, string) {
	t.Helper()
	rc, err := cli.ContainerLogs(testContext(t), id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	require.NoError(t, err, "container logs")
	defer rc.Close()
	var stdout, stderr bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, &stderr, rc)
	require.NoError(t, err, "demultiplex container logs")
	return stdout.String(), stderr.String()
}

// runToExit runs a container to its exit and returns its exit code, stdout
// and stderr.
func runToExit(t *testing.T, opts client.ContainerCreateOptions) (int64, string, string) {
	t.Helper()
	id := run(t, opts)
	code := wait(t, id)
	stdout, stderr := logs(t, id)
	return code, stdout, stderr
}

// sh runs a shell script in a container of alpine to its exit.
func sh(t *testing.T, script string) (int64, string, string) {
	t.Helper()
	return runToExit(t, client.ContainerCreateOptions{Config: &container.Config{Cmd: []string{"sh", "-c", script}}})
}

// exec runs a command in a running container and returns its exit code,
// stdout and stderr.
func exec(t *testing.T, id string, cmd ...string) (int, string, string) {
	t.Helper()
	ctx := testContext(t)
	created, err := cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: cmd, AttachStdout: true, AttachStderr: true})
	require.NoError(t, err, "create exec")
	attached, err := cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	require.NoError(t, err, "attach to exec")
	defer attached.Close()
	var stdout, stderr bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, &stderr, attached.Reader)
	require.NoError(t, err, "demultiplex exec output")
	inspected, err := cli.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
	require.NoError(t, err, "inspect exec")
	return inspected.ExitCode, stdout.String(), stderr.String()
}

func inspect(t *testing.T, id string) container.InspectResponse {
	t.Helper()
	res, err := cli.ContainerInspect(testContext(t), id, client.ContainerInspectOptions{})
	require.NoError(t, err, "inspect container")
	return res.Container
}

// eventually retries f until it returns true or the timeout passes.
func eventually(t *testing.T, timeout time.Duration, f func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// tarball makes a tarball of the given files, keyed by name.
func tarball(t *testing.T, files map[string]string) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return &buf
}

// untar reads a tarball into a map of entry names to contents.
func untar(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	files := map[string]string{}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files
		}
		require.NoError(t, err, "read tarball")
		b, err := io.ReadAll(tr)
		require.NoError(t, err, "read tarball entry %s", hdr.Name)
		files[strings.TrimPrefix(hdr.Name, "./")] = string(b)
	}
}

// unique returns a name that no other test uses, short enough to name a
// container.
func unique(prefix string) string {
	return fmt.Sprintf("%s-%06x", prefix, rand.Uint32()&0xffffff)
}
