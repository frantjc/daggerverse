package docker

import (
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
