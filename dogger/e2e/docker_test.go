//go:build e2e && (docker || kind)

package e2e

import (
	"bytes"
	"errors"
	osexec "os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// These helpers drive dogger with the docker CLI, which must be on $PATH, as
// the dogger module's e2e function puts it for the docker and kind tags.

// docker runs the docker CLI with the given stdin and arguments and returns
// its exit code, stdout and stderr.
func docker(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	cmd := osexec.CommandContext(testContext(t), "docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exitErr := (*osexec.ExitError)(nil); errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stdout.String(), stderr.String()
	}
	require.NoError(t, err, "docker %s", strings.Join(args, " "))
	return 0, stdout.String(), stderr.String()
}

// mustDocker runs the docker CLI with the given arguments, failing the test
// unless it succeeds, and returns its stdout.
func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := docker(t, "", args...)
	require.Zero(t, code, "docker %s: %s", strings.Join(args, " "), stderr)
	return stdout
}

// cleanup runs the docker CLI with the given arguments when the test ends,
// ignoring how it goes.
func cleanup(t *testing.T, args ...string) {
	t.Helper()
	t.Cleanup(func() {
		_ = osexec.Command("docker", args...).Run()
	})
}
