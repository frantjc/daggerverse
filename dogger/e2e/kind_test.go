//go:build kind

package e2e

import (
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestKind checks that kind can create a cluster with dogger and that kubectl
// on the host sees its node get ready, with the commands that the docker
// module's README gives. kind and kubectl must be on $PATH, as the dogger
// module's test function puts them with --kind. The kubeconfig that kind
// writes points at the node's IP address, which dogger labels its published
// API server port with, so kubectl needn't resolve the node's name.
func TestKind(t *testing.T) {
	t.Parallel()
	// The node's name, "<cluster>-control-plane", is at most 23 characters
	// with so short a prefix, so its service's hostname is the whole name,
	// as for kind's default cluster, "kind". TestKindLongName covers a name
	// too long for that, and TestKindPod's prefix is short for the same
	// reason.
	cluster := unique("k")
	node := cluster + "-control-plane"
	run := kindCluster(t, cluster)

	var (
		nodes string
		err   error
	)
	ready := eventually(t, 3*time.Minute, func() bool {
		nodes, err = run("kubectl", "get", "nodes", "--no-headers")
		return err == nil && strings.Contains(nodes, " Ready ")
	})
	if !ready {
		if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
			t.Logf("the client's /etc/resolv.conf: %s", b)
		}
		logNode(t, node)
	}
	require.True(t, ready, "kubectl get nodes: %s", nodes)
}

// TestKindLongName checks that kind can create a cluster whose node's name,
// which kind asks for as its hostname, is too long to be its service's
// hostname, and that kubectl on the host sees its node, by its whole name, get
// ready.
func TestKindLongName(t *testing.T) {
	t.Parallel()
	cluster := unique("long-cluster")
	node := cluster + "-control-plane"
	run := kindCluster(t, cluster)

	var nodes string
	ready := eventually(t, 3*time.Minute, func() bool {
		var err error
		nodes, err = run("kubectl", "get", "nodes", "--no-headers")
		return err == nil && strings.HasPrefix(nodes, node+" ") && strings.Contains(nodes, " Ready ")
	})
	if !ready {
		logNode(t, node)
	}
	require.True(t, ready, "kubectl get nodes: %s", nodes)
}

// TestKindPod checks that a pod runs to completion on a kind cluster, which
// means that the node's containerd pulls its image and runs it, and that
// kubectl on the host gets its logs, which the API server gets from the
// node's kubelet.
func TestKindPod(t *testing.T) {
	t.Parallel()
	// Short, as TestKind's is, so that its node's name isn't shortened.
	cluster := unique("p")
	node := cluster + "-control-plane"
	run := kindCluster(t, cluster)

	const pod, greeting = "hello", "hello from kind on dogger"
	var out string
	// The default service account, which the pod needs, is made a little
	// after the API server answers.
	created := eventually(t, 3*time.Minute, func() bool {
		var err error
		out, err = run("kubectl", "run", pod, "--image", alpine, "--restart", "Never", "--", "echo", greeting)
		return err == nil
	})
	if !created {
		logNode(t, node)
	}
	require.True(t, created, "kubectl run: %s", out)

	out, err := run("kubectl", "wait", "pod/"+pod, "--for", "jsonpath={.status.phase}=Succeeded", "--timeout", "3m")
	if err != nil {
		describe, _ := run("kubectl", "describe", "pod", pod)
		t.Logf("kubectl describe pod: %s", describe)
		logNode(t, node)
	}
	require.NoError(t, err, "kubectl wait: %s", out)

	out, err = run("kubectl", "logs", pod)
	require.NoError(t, err, "kubectl logs: %s", out)
	require.Equal(t, greeting, strings.TrimSpace(out))
}

// kindCluster creates a kind cluster with the given name, which it deletes
// when the test ends, and returns a func that runs a command with the
// cluster's environment, returning its combined output.
func kindCluster(t *testing.T, cluster string) func(args ...string) (string, error) {
	t.Helper()
	for _, tool := range []string{"kind", "kubectl"} {
		_, err := osexec.LookPath(tool)
		require.NoError(t, err, "%s must be on $PATH", tool)
	}

	env := append(os.Environ(),
		// containerd's overlayfs snapshotter can't use the node's /var, a
		// Dagger cache volume, for its upper directories.
		"KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER=native",
		// A kubeconfig of the test's own, rather than ~/.kube/config.
		"KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"),
	)
	run := func(args ...string) (string, error) {
		cmd := osexec.CommandContext(testContext(t), args[0], args[1:]...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Cleanup(func() {
		cmd := osexec.Command("kind", "delete", "cluster", "--name", cluster)
		cmd.Env = env
		_ = cmd.Run()
	})
	// --retain keeps the node if creating the cluster fails, to look at.
	out, err := run("kind", "create", "cluster", "--name", cluster, "--retain")
	if err != nil {
		logNode(t, cluster+"-control-plane")
	}
	require.NoError(t, err, "kind create cluster: %s", tail(out, 4096))
	return run
}

// logNode logs what might say why a kind node didn't come up.
func logNode(t *testing.T, node string) {
	t.Helper()
	if code, logs, _ := docker(t, "", "logs", node); code == 0 {
		t.Logf("%s's logs: %s", node, tail(logs, 4096))
	}
	// What systemd, which runs the node, makes of it.
	if _, state, errOut := docker(t, "", "exec", node, "sh", "-c",
		"hostname; cat /etc/hostname /etc/hosts; ps -eo pid,args; systemctl is-system-running; systemctl --failed --no-pager; journalctl -b --no-pager | tail -n 60"); state != "" || errOut != "" {
		t.Logf("%s's state: %s%s", node, tail(state, 8192), errOut)
	}
}

// tail returns at most the last n bytes of s.
func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}
