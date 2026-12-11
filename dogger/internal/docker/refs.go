package docker

import (
	"strings"

	"github.com/distribution/reference"
)

// parseRef parses an image reference, qualifying it as Docker does, e.g.
// "alpine" as "docker.io/library/alpine:latest".
func parseRef(s string) (reference.Named, error) {
	r, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return nil, err
	}
	return reference.TagNameOnly(r), nil
}

// tagOf returns the reference's tag, if it has one.
func tagOf(r reference.Named) string {
	if t, ok := r.(reference.Tagged); ok {
		return t.Tag()
	}
	return ""
}

// digestOf returns the reference's digest, if it has one.
func digestOf(r reference.Named) string {
	if d, ok := r.(reference.Digested); ok {
		return d.Digest().String()
	}
	return ""
}

// familiar shortens a reference as Docker displays them, e.g.
// "docker.io/library/alpine:latest" as "alpine:latest", or returns it as is if
// it can't be parsed.
func familiar(s string) string {
	r, err := reference.ParseNormalizedNamed(s)
	if err != nil {
		return s
	}
	return reference.FamiliarString(r)
}

// normalizeRef qualifies a reference, or returns it as is if it can't be
// parsed.
func normalizeRef(s string) string {
	r, err := parseRef(s)
	if err != nil {
		return s
	}
	return r.String()
}

// registryHost returns the registry that Dagger knows a registry address, such
// as a credential's server address, as.
func registryHost(addr string) string {
	addr = strings.TrimPrefix(strings.TrimPrefix(addr, "https://"), "http://")
	addr, _, _ = strings.Cut(addr, "/")
	switch addr {
	case "", "index.docker.io", "registry-1.docker.io", "docker.io":
		return "docker.io"
	}
	return addr
}
