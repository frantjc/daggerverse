package docker

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseRef(t *testing.T) {
	for in, want := range map[string]string{
		"alpine":                      "docker.io/library/alpine:latest",
		"alpine:3.22":                 "docker.io/library/alpine:3.22",
		"frantjc/dogger":              "docker.io/frantjc/dogger:latest",
		"ghcr.io/frantjc/dogger:v1":   "ghcr.io/frantjc/dogger:v1",
		"localhost:5000/app":          "localhost:5000/app:latest",
		"localhost/app:dev":           "localhost/app:dev",
		"index.docker.io/library/a:b": "docker.io/library/a:b",
		"alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":      "docker.io/library/alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"alpine:3.22@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": "docker.io/library/alpine:3.22@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"registry:5000/team/app:Tag-1": "registry:5000/team/app:Tag-1",
	} {
		r, err := parseRef(in)
		require.NoError(t, err, "parseRef(%q)", in)
		require.Equal(t, want, r.String(), "parseRef(%q)", in)
	}

	for _, in := range []string{"", "Alpine", "app/", "alpine@sha256:abc"} {
		_, err := parseRef(in)
		require.Error(t, err, "parseRef(%q)", in)
	}
}

func TestFamiliar(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io/library/alpine:latest": "alpine:latest",
		"docker.io/frantjc/dogger:v1":     "frantjc/dogger:v1",
		"ghcr.io/frantjc/dogger:v1":       "ghcr.io/frantjc/dogger:v1",
		"not a reference":                 "not a reference",
	} {
		require.Equal(t, want, familiar(in), "familiar(%q)", in)
	}
}

func TestHostnameFor(t *testing.T) {
	for in, want := range map[string]string{
		"web":           "web",
		"admiring_bohr": "admiring-bohr",
		"Web":           "web",
		"my.app":        "",
		"-leading":      "",
	} {
		require.Equal(t, want, hostnameFor(in), "hostnameFor(%q)", in)
	}
}

func TestHostnameForLongName(t *testing.T) {
	short := strings.Repeat("s", maxHostnameLen)
	require.Equal(t, short, hostnameFor(short), "a name that fits isn't shortened")

	reaper := "reaper_1e1a1f615df4bf2b433102a8550539a9c168e5790ed1c91832bb6081f7fef783"
	other := "reaper_1e1a1f615df4bf2b433102a8550539a9c168e5790ed1c91832bb6081f7fef784"
	h := hostnameFor(reaper)
	require.Len(t, h, maxHostnameLen)
	require.True(t, strings.HasPrefix(h, "reaper-1e1a1f615"), "hostname %q", h)
	require.Equal(t, h, dnsLabel(h), "hostname %q isn't a DNS label", h)
	require.Equal(t, h, hostnameFor(reaper), "hostname isn't stable")
	require.NotEqual(t, h, hostnameFor(other), "names with a common prefix share a hostname")

	// A prefix ending in a hyphen loses it.
	h = hostnameFor(strings.Repeat("a", 15) + "-" + strings.Repeat("b", 30))
	require.True(t, strings.HasPrefix(h, strings.Repeat("a", 15)+"-") && !strings.Contains(h, "--"), "hostname %q", h)
	// Names too long to be a DNS label are shortened rather than refused.
	require.NotEmpty(t, hostnameFor(strings.Repeat("l", 100)))
	require.Empty(t, hostnameFor(strings.Repeat("l", 30)+".app"), "a long name with a dot has a hostname")
}
