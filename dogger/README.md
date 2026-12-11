# dogger

dogger serves the Docker Engine API and does what it is asked with Dagger instead of a Docker daemon. This module builds, tests and serves it; the [docker](../docker) module is how it's meant to be used.

## how it works

Dagger can run a container as a service, but can't attach to, exec into, signal or copy files to or from one once it is running, and gives no way to read its exit code. So dogger runs each container's service with its own binary as the entrypoint. This shim (`internal/shim`) runs the container's process and serves dogger an API for everything Dagger can't do. That is how `docker run` streams output as it is written, passes stdin (`-i`) and TTYs (`-t`), and exits with the container's exit code. It is also how `docker exec`, `docker cp`, `docker logs`, `docker stop`/`kill`/`restart`, `docker top` and healthchecks work. For privileged containers, the shim also gives the container's process PID, mount and cgroup namespaces of its own, a console, and writable `/etc` files, as Docker would, which is what lets systemd run in one. [docs/plans/no-shim.md](docs/plans/no-shim.md) is a plan for moving all of this into the Dagger Engine.

Ports published with `-p`/`-P` are published on dogger itself. Each container's service is named after the container, so containers reach each other by name, as on a Docker network. Network aliases and `--link`s are Dagger service bindings, so they only resolve to containers that were already running when the container that uses them started.

## development

- `binary` builds dogger, `container` is a wolfi container with it installed, and `service` and `bind` serve it, as the docker module does. `dogger serve` logs at info by default; `-d`/`--debug` logs debug messages, including every request, `-v` is a level more verbose each time it's given, and `-q`/`--quiet` logs only errors. `service` always passes `--debug`.
- `playground` is a container with dogger bound to it and the `docker` CLI, [kind](https://kind.sigs.k8s.io) and `kubectl` installed:

  ```sh
  dagger call -m ./dogger playground terminal
  ```

- `test` runs the unit tests, with this repository's `go` module.
- `e2e` runs the end-to-end suite in `e2e/`, which drives dogger through `$DOCKER_HOST` with the Docker Engine API's Go client, the `docker` CLI and `kind`, and is a check:

  ```sh
  dagger call -m ./dogger e2e
  dagger call -m ./dogger e2e --run 'TestCLI'
  ```

  The tests that use the `docker` CLI are behind the `docker` build tag, and the one that creates a kind cluster, which takes about a minute, behind the `kind` build tag. `e2e` sets both unless given `--docker=false` or `--kind=false`.

The tools that `playground` and `e2e` install, including Go for `e2e`, are in `mise.toml`, and installed with this repository's `mise` module.
