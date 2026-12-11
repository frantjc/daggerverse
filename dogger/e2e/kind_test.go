//go:build e2e && kind

package e2e

import (
	"os"
	osexec "os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestKind checks that kind can create a cluster with dogger and that its
// node gets ready. kind must be on $PATH, as the dogger module's e2e
// function puts it with --kind.
func TestKind(t *testing.T) {
	t.Parallel()
	const kind = "kind"
	// The node's name, "<cluster>-control-plane", must be short enough to be
	// its hostname.
	cluster := unique("k")
	node := cluster + "-control-plane"

	t.Cleanup(func() {
		_ = osexec.Command(kind, "delete", "cluster", "--name", cluster).Run()
	})
	cmd := osexec.CommandContext(testContext(t), kind, "create", "cluster", "--name", cluster, "--wait", "3m", "--retain", "-v", "1")
	// containerd's overlayfs snapshotter can't use the node's /var, a Dagger
	// cache volume, for its upper directories.
	cmd.Env = append(os.Environ(), "KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER=native")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("kind create cluster: %s", out)
		if code, logs, _ := docker(t, "", "logs", node); code == 0 {
			t.Logf("%s's logs: %s", node, tail(logs, 4096))
		}
		// What systemd, which runs the node, makes of it.
		if _, state, errOut := docker(t, "", "exec", node, "sh", "-c",
			"hostname; cat /etc/hostname /etc/hosts; ps -eo pid,args; systemctl is-system-running; systemctl --failed --no-pager; journalctl -b --no-pager | tail -n 60"); state != "" || errOut != "" {
			t.Logf("%s's state: %s%s", node, tail(state, 8192), errOut)
		}
	}
	require.NoError(t, err, "kind create cluster")

	nodes := mustDocker(t, "exec", node, "kubectl", "--kubeconfig", "/etc/kubernetes/admin.conf", "get", "nodes", "--no-headers")
	require.Contains(t, nodes, " Ready ")
}

// tail returns at most the last n bytes of s.
func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}
