# go

A Dagger module for building, testing, and maintaining Go projects. It sets up a `golang` container for the Go version your `go.mod` asks for (its series' newest patch, or the exact patch if gomod's pinned image is older), with shared module/build caches, and exposes functions for common Go workflows: `build`, `test`, `fmt`, `vet`, `staticcheck`, `vulncheck`, `tidy`, and `generate`. Tools such as `staticcheck` are built apart from your source, so they stay cached across edits.

## use

Build a binary for Linux/arm64:

```sh
dagger api call -m github.com/frantjc/daggerverse/go build --goos linux --goarch arm64 export --path ./myapp
```

`generate` (and the other commands) only mount the files gomod finds to be part of the Go module. If a `go:generate` tool reads other files, such as its own configuration, add them with the `include` setting (patterns are relative to the workspace root):

```toml
[modules.go.settings]
include = ["buf.yaml", "buf.gen.yaml", "buf.lock", "api/proto/**"]
```

To build, test and analyze files behind build tags, e.g. `//go:build integration`, set the `tags` setting. `test` also takes tags of its own, in addition to these:

```toml
[modules.go.settings]
tags = ["integration"]
```

`test` also takes `--run`, `--count` and `--timeout`, as `go test` takes `-run`, `-count` and `-timeout`. Pass `--count 1` when tests depend on something `go test` can't see change, such as a service, so that it doesn't report a cached result:

```sh
dagger call -m github.com/frantjc/daggerverse/go test --run 'TestIntegration' --count 1 --timeout 20m
```
