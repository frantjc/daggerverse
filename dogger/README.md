# dogger

dogger serves the Docker Engine API and does what it is asked with Dagger instead of a Docker daemon. This module builds, tests and serves it; the [docker](../docker) module is how it's meant to be used.

## how it works

Dagger can run a container as a service, but can't attach to, exec into, signal or copy files to or from one once it is running, and gives no way to read its exit code. So dogger runs each container's service with its own binary as the entrypoint. This shim (`internal/shim`) runs the container's process and serves dogger an API for everything Dagger can't do. That is how `docker run` streams output as it is written, passes stdin (`-i`) and TTYs (`-t`), and exits with the container's exit code. It is also how `docker exec`, `docker cp`, `docker logs`, `docker stop`/`kill`/`restart`, `docker top` and healthchecks work. For privileged containers, the shim also gives the container's process PID, mount and cgroup namespaces of its own, a console, and writable `/etc` files, as Docker would, which is what lets systemd run in one. [docs/plans/no-shim.md](docs/plans/no-shim.md) is a plan for moving all of this into the Dagger Engine.

Ports published with `-p`/`-P` are published on dogger itself. Each container's service is named after the container, so containers reach each other by name, as on a Docker network. A name too long to be a hostname once Dagger adds its domain, i.e. longer than 23 characters, such as that of Testcontainers' Ryuk, gives the container a shortened hostname: a prefix of the name and a hash of all of it. A privileged container, e.g. a kind node, may still be given the whole name as its hostname: the shim sets it, writes it to `/etc/hostname` and maps it in `/etc/hosts`, while its service's hostname stays shortened. Network aliases and `--link`s are Dagger service bindings, so they only resolve to containers that were already running when the container that uses them started.

Dagger names services in the domain of the Dagger session that starts them, and dogger starts containers' services in the session it connects to: that of whatever runs dogger's service. A client resolves names in its own session's domain and the top-level session's. So a client that dogger is bound to only resolves containers' names when both are started by the top-level session, as with `dagger call -m ./dogger playground terminal`, and not when a module's function starts them, as in a check. It can still reach containers at their IP addresses, though. So dogger labels a running container's published ports with the address that they can be reached at, the container's IP address and the port, as Docker Desktop does (`desktop.docker.io/ports/<port>/<proto>`). kind prefers that label to the published port for the kubeconfig that it writes, so `kubectl` reaches the API server at its node's IP address, which the server's certificate is valid for.

## limitations

- Ports published with `-p`/`-P` are published on dogger's service, not the client, so with the docker module's `bind`'s default alias, `-p 8080:80` is reachable at `docker:8080`. The address that a port is published on is ignored: every port is published on all of dogger's addresses, so one published on `127.0.0.1` is reachable at `docker:<port>` too.
- Bind mounts of the caller's files aren't supported: a bind mount's source is a path in dogger's own container, not the client's. dogger does listen on `/var/run/docker.sock` in its own container, though, so containers that bind-mount the socket for special cases, e.g. Testcontainers' Ryuk, can talk to it. Bind mounts are snapshots, so writes to them aren't seen outside of the container. Use named volumes to share files between containers.
- Each container is reachable from others by its name, as on a Docker network, but network aliases and `--link`s only resolve to containers that were already running when the container that uses them started.
- The client reaches containers by name only when `bind` is called from the top level, e.g. `dagger api call … bind … terminal`. Dagger names a container's service in the domain of the Dagger session that dogger connects to, which is that of whatever starts dogger's service. When `bind` is called from a module's function, e.g. in a check, that isn't a domain that the client searches, so containers' names don't resolve from the client. Published ports are still reachable at `docker:<port>`, and containers at their IP addresses, which `docker inspect` gives.
- Only the classic builder's API is served (clients are told BuildKit isn't supported). `docker buildx` and `docker build` with `DOCKER_BUILDKIT=1` don't work. `docker build` output is Dagger's progress rather than the build's.
- A container's name is its hostname, to which Dagger adds a domain of its own. So names must be able to be hostnames (no dots, and starting and ending with a letter or digit; `_` becomes `-` and capitals become lowercase), where Docker's needn't be. A name longer than 23 characters, e.g. Testcontainers' Ryuk's, gives a container a shortened hostname, a prefix of the name and a hash of it, which creating the container warns of. A container's hostname can only be its name (`--hostname` equal to `--name`), and its domain name (`--domainname`) can't be set. A container with a name that long can only be given the whole of it as its hostname if it is privileged, as kind's nodes are: it then has that hostname, in `/etc/hostname` and `/etc/hosts` too, but other containers reach it by its shortened hostname, or by its name if they start after it, and the client only by the shortened one.
- What can't be done is refused rather than ignored. Creating a container with `--network host`, `none` or `container:…`, `--add-host`, a published UDP port or resource limits (`--memory`, `--cpus`, `--pids-limit` and the like) fails, and `docker pause`, `docker commit`, `docker diff`, `docker update` and `docker system df` aren't implemented.
- Containers that bind the same dogger service in one Dagger session share it, as they would a Docker daemon.
- A container's filesystem is reset when it stops: `docker restart`, `docker stop` then `docker start`, and restarts by a restart policy start it from its image again, with only its volumes and what `docker cp` copied into it. Anything else it wrote is lost. Write what should survive to a volume. A kind node doesn't survive a restart, as its cluster's configuration is in `/etc/kubernetes` and `/kind`. See [a container's filesystem doesn't survive a restart](#a-containers-filesystem-doesnt-survive-a-restart).

## known gaps

### a container's filesystem doesn't survive a restart

Docker keeps a container's writable layer until the container is removed, so what it writes is still there after `docker restart`, `docker stop` then `docker start`, or a restart by its restart policy. dogger doesn't. Each start runs a new Dagger service built from the container's image (`runService` in `internal/docker/run.go`). Only the container's volumes, which are cache volumes, and the archives that `docker cp` copied into it (`c.archives`, which the shim unpacks before running the container's process) carry over. Dagger can't snapshot a running service's filesystem, so everything else the container wrote is lost when it stops.

This matters most for kind. A kind node keeps its cluster's configuration in `/etc/kubernetes` and `/kind` and only `/var` in a volume, so a restarted node boots without its cluster. kind's node handles getting a new IP address on its own, which a restarted container does in Dagger: its entrypoint compares the IP that `getent ahostsv4 $(hostname)` gives with the one it saved in `/kind/old-ipv4`, rewrites the old one in its manifests and kubeconfigs, and regenerates the API server's certificate. `kind export kubeconfig` then writes the new IP from the `desktop.docker.io/ports/6443/tcp` label. So if `/etc/kubernetes` and `/kind` survived, so would the cluster.

A fix that reuses what `docker cp` already does:

1. When the container is stopped, before its process is killed, the shim tars what changed in its filesystem since it started: files under `/` modified after the shim started, leaving out its mounts, `/proc`, `/sys`, `/dev` and `/run`.
2. The shim streams the tarball to dogger, which keeps it as the container's latest layer, replacing the previous one.
3. On the next start, the shim unpacks it, after the `docker cp` archives.

Its gaps:

- Deleted files come back unless the shim also records which paths were removed, e.g. as a list for it to delete after unpacking.
- A container that is killed or crashes, rather than being stopped, saves nothing.
- A container that writes much outside of its volumes makes for big tarballs. A kind node's changes outside of `/var` are probably tens of MB.

The same layer would let dogger implement `docker diff` and `docker commit`, which it refuses for now. A test for it would write a file, restart the container and read the file. A kind test would create a cluster, `docker restart` its node, run `kind export kubeconfig` and wait for `kubectl get nodes` to show the node Ready.

## development

- `binary` builds dogger, `container` is a wolfi container with it installed, and `service` and `bind` serve it, as the docker module does. `dogger serve` logs at info by default; `-d`/`--debug` logs debug messages, including every request, `-v` is a level more verbose each time it's given, and `-q`/`--quiet` logs only errors. `service` always passes `--debug`.
- `playground` is a container with dogger bound to it and the `docker` CLI, [kind](https://kind.sigs.k8s.io), `kubectl` and `curl` installed:

  ```sh
  dagger call -m ./dogger playground terminal
  ```

- `test` runs the unit tests and the end-to-end suite in `e2e/`, with this repository's `go` module, in a container that dogger is bound to, as the docker module binds it. The suite drives dogger through `$DOCKER_HOST` with the Docker Engine API's Go client, the `docker` CLI, `kind` and [testcontainers-go](https://golang.testcontainers.org). `test` is a check:

  ```sh
  dagger call -m ./dogger test
  dagger call -m ./dogger test --run 'TestCLI'
  ```

  The tests that use the `docker` CLI are behind the `docker` build tag, and the one that creates a kind cluster, which takes about a minute, behind the `kind` build tag, and those that use testcontainers-go behind the `testcontainers` build tag. `test` sets all three unless given `--docker=false`, `--kind=false` or `--testcontainers=false`. Ryuk, testcontainers' reaper, runs for the testcontainers-go tests, as it does by default, and one of them checks that it removes what a test process leaves behind. Otherwise, the suite skips itself unless `$DOCKER_HOST` is set and is dogger, so `go test ./...` passes without it.

The tools that `playground` and `test` install, including the Go toolchain that `test` gives the `go` module, are in `mise.toml`, and installed with this repository's `mise` module.
