package shim

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostsHas(t *testing.T) {
	hosts := []byte("127.0.0.1\tlocalhost dagger\n::1\tlocalhost ip6-localhost\n# 10.0.0.9 commented\n10.0.0.2\tshort-abc123 alias\n")
	for hostname, want := range map[string]bool{
		"localhost":    true,
		"dagger":       true,
		"short-abc123": true,
		"alias":        true,
		"commented":    false,
		"10.0.0.2":     false,
		"long-cluster": false,
	} {
		require.Equal(t, want, hostsHas(hosts, hostname), "hostsHas(%q)", hostname)
	}
}
