# Plan: implement in the Dagger Engine what dogger's shim does

dogger runs each container as a Dagger service whose entrypoint is dogger's own binary, the shim (`internal/shim`). The shim runs the container's process and serves dogger an API for everything that Dagger can't do with a running service. This plan is for adding those capabilities to the Dagger Engine itself, so that dogger can drop the shim.

References into the engine are to [dagger/dagger](https://github.com/dagger/dagger) at `e4546550cf`.

## What the engine already has

Most of what the shim does exists inside the engine, but isn't exposed through its API:

- `RunningService` (`core/services.go`) has `Exec`, `Wait` and `Stop`. `Exec` runs a command in a running service, and is only used by `Service.terminal`.
- The container service runner (`Service.startContainer`, `core/service.go`) already wires the main process's stdin, stdout and stderr through `ServiceIO`, handles TTY resizes, and has a channel for signalling the process.
- The engine runs Docker-style healthchecks (`newDockerHealthcheck`), though only to decide when a service is ready.
- `Container.asService` takes `noInit`, so the container's process can be PID 1.

What's missing is mostly exposing these, plus two real design problems: streaming I/O, and process lifetime versus service lifetime.

## What the shim does, and where each piece could live in the engine

| Shim job | Engine today | What's needed |
|---|---|---|
| Kill, stop with a custom signal and timeout | Internal signal channel; only `stop(kill)` is exposed (SIGTERM/SIGKILL) | `Service.signal(signal)` and `stop(signal, timeout)` |
| Wait, exit code | `Wait` returns the exit as an *error* | `Service.wait: ServiceExit { exitCode, finishedAt }` returning the exit as a value |
| `exec` (no TTY) | `RunningService.Exec` exists; only `terminal` uses it | `Service.exec(args, env, user, workdir): ExecResult { exitCode, stdout, stderr }` |
| Healthcheck status | Engine runs Docker healthchecks, but only as a readiness gate | `Service.health` returning status, failing streak and log |
| `top` | Nothing | `Service.processes`, read from the container's cgroup |
| `cp` in/out, `export` | Nothing for a running service | `Service.directory(path)`, `file(path)` and `rootfs` as live snapshots, plus `Service.withDirectory`-style writes in place |
| Logs, attach, stdin, TTY, resize, interactive exec | Wired internally; output goes to telemetry, and `terminal` streams over a session attachable | A streaming channel: see design problem 1 |
| Restart while keeping the filesystem, hostname and IP | A service is its process: restarting means a new service | See design problem 2 |
| PID 1 with its own `/proc`, `/dev/console`, writable `/etc/{hosts,resolv.conf,hostname}` with the hostname in it, a cgroup namespace of its own, execs in the main process's namespaces | `noInit` exists; the others don't | Runtime behavior for services, or options on `asService`; see "Compatibility to keep" |

## Design problem 1: streaming

GraphQL calls are request/response, but `docker attach`, `docker logs -f` and interactive `docker exec` are long-lived byte streams in both directions. `Service.terminal` solves this with a session attachable (`engine/session/terminal`): the engine calls back over the client's session gRPC. It isn't known whether that works for nested SDK clients like dogger, which connect from inside a service; that needs checking.

Two options:

- **Upgrade route on the engine's client HTTP API**, e.g. `POST /services/{id}/attach`. A GraphQL call returns a stream ID, and the client upgrades a request to a raw connection. dogger could hand Docker's hijacked connection straight to it, which is very close to how the shim works now. This is the option to propose.
- **Session attachables, like `terminal`.** This reuses existing machinery, but every client has to serve a gRPC callback.

Either way, the engine would also need to keep each process's output with positions and timestamps, so that `logs --since` works and attaching before start never misses output. That's what dogger's `internal/stream.Buffer` does today.

## Design problem 2: process lifetime versus service lifetime

In Docker, a container keeps its filesystem and identity across stops and restarts. In Dagger, a service is content-addressed, de-duplicated, and stops once nobody uses it. The shim hides this: the service stays up and the shim re-runs the process inside it.

Two ways the engine could do it:

- **Restartable main process.** `Service.restart`, or `start` after an exit, re-runs the process in the same mounts and network namespace. This is closest to the shim.
- **Persistent container state.** The service's writable layer is committed on exit, and the next start of "the same container" resumes from it. This is cleaner in concept, but much bigger, and it cuts against Dagger's caching model.

Propose the first, scoped as "a service may outlive its main process until it's stopped explicitly".

## Phases

0. **Design issue upstream.** Settle the two design problems with the Dagger maintainers before writing code; both touch core semantics.
1. **Plain GraphQL, no streaming:** `signal`, `wait` with the exit as a value, non-interactive `exec`, `health`, `processes`, and live `directory`/`file`/`rootfs` with writes in place. This lets dogger drop the shim for kill, stop, wait, non-TTY exec, top, cp, export and healthchecks. These are mostly thin wrappers over code that already exists, so they're the best first PRs. Start with `wait` and `signal`: they're small, they reuse the existing signal channel, and they'd test whether the maintainers are open to the direction.
2. **Streaming:** output retention, attach, stdin, TTY, resize and interactive exec over the chosen channel. This removes the shim from `run`, `attach`, `logs` and `exec -it`.
3. **Lifecycle and runtime behavior:** restartable processes, and the runtime behavior in "Compatibility to keep". Then dogger can drop `shim-init` and most of `internal/shim/etc.go` and `cgroup.go`.
4. **dogger migration:** check the engine version, use the engine APIs where available, and keep the shim as a fallback for older engines until a minimum version can be required.

## Compatibility to keep

Besides its API, the shim gives containers runtime behavior that clients rely on, mostly in privileged containers running an init system and a container runtime of their own. Whatever replaces the shim must keep it, and keep dogger's e2e suite passing, including the tests behind its build tags. Today the shim does each of these for privileged containers only, with CAP_SYS_ADMIN; in the engine, they'd belong to how services run.

- **The main process is PID 1, with a `/proc` of its own.** systemd refuses to be init otherwise, and with only a PID namespace of its own, it sees a `/proc` whose PID 1 is someone else and never starts a unit. The shim starts the process through `dogger shim-init` (`internal/shim/init.go`) in new PID and mount namespaces, which mounts a fresh `/proc` and then becomes the process, since Go can't run code between clone and exec. Engine: with `noInit`, the service's process is PID 1 of its own namespaces. dogger should pass `noInit` unless a container asks for Docker's `--init`, as Docker has no init by default.
- **`/dev/console` is the container's TTY, and stays readable.** systemd writes its status there, and clients wait for it in `docker logs`. systemd only opens the console to write, and once nothing has a pty open, reading it fails and the output ends, so the shim keeps its own handle on the pty until the process exits. Engine: do both whenever a service has a TTY, as runc and containerd do for Docker.
- **Writable `/etc/resolv.conf`, `/etc/hosts` and `/etc/hostname`, with the container's hostname in `/etc/hostname`.** Dagger mounts the first two read-only, and leaves the image's `/etc/hostname`, which systemd sets the hostname from at boot. The shim mounts writable copies, and an `/etc/hostname` of the container's hostname (`internal/shim/etc.go`). Engine: give services their own writable copies, as Docker does. `/etc/hosts` should also map the service's hostname to its address, where Dagger's seems to map it to loopback.
- **Exec'd processes run in the main process's namespaces.** systemd refuses `systemctl` from clients outside its PID namespace, since it can't identify them. The shim starts exec'd processes from a thread that has joined the main process's PID namespace with `setns`, through `shim-init` for a `/proc` of it. Go can't join another process's mount namespace, so exec'd processes don't see mounts made inside the container after it starts. Engine: run exec'd processes in all of the service's namespaces, as `RunningService.Exec` presumably already does.
- **A cgroup namespace of the container's own, whose root has nothing else in it.** Container runtimes in a container enable controllers for their children, which a cgroup with processes in it can't, and systemd units may check for it. The shim moves itself and Dagger's init out of the service's cgroup, enables every controller for its children, and starts the main process in a cgroup of its own in a new cgroup namespace, whose cgroup2 `shim-init` mounts at `/sys/fs/cgroup` (`internal/shim/cgroup.go`). This is Docker's `--cgroupns=private`. Engine: give each service's process a cgroup namespace rooted at a cgroup of its own. The shim does this once per service, so a second run of the main process, e.g. from `docker restart`, starts in a cgroup that the first run may have left children and controllers in; the engine should start each run in a fresh cgroup.
- **Volumes that overlayfs can use as an upper directory.** A container runtime in a container keeps its images' layers on a volume, since overlayfs can't use another overlayfs as its upper directory. dogger's volumes are Dagger cache volumes, which overlayfs rejects (`invalid argument`), so such runtimes need a snapshotter that doesn't use overlayfs, e.g. containerd's `native`, which is slower and uses more disk. Engine: a type of volume for services on a filesystem that overlayfs can use, e.g. a directory on the engine's own disk rather than a snapshot.
- **Container addresses.** `docker inspect` gives a container's addresses, which clients hand to the processes they run. The shim reports them from the container's interfaces. Engine: `Service.addresses`, so dogger doesn't need to ask from inside, including IPv6 ones if Dagger gives services any. dogger records a network's IPv6 and IPAM settings but doesn't enforce them: its networks are only names for which services can reach each other, and every service is on Dagger's one network.
- **Options dogger ignores.** `--init`, `--device`, `--security-opt` and `--cgroupns` are accepted and ignored, against dogger's rule of refusing what it can't do; the shim does the equivalent of `--cgroupns=private` for every privileged container. Map Docker's `--init` to Dagger's init, pass devices through, decide what `InsecureRootCapabilities` covers of `--privileged`, and refuse the rest.
- **Ports published on `127.0.0.1`.** dogger publishes ports on itself, so a port published on `127.0.0.1` is on dogger's loopback, not the client's, and clients that write `127.0.0.1:<port>` into configuration for themselves can't use it.

## Open questions

- Does Dagger want a long-lived, mutable "container" concept at all? Design problem 2 is the crux. If the answer is no, restart and `docker cp` into a stopped container may have to stay in dogger.
- Can nested clients use session attachables? That decides design problem 1.
- Should the hostname-length issue be handled by the engine instead of dogger shortening names longer than 23 characters to make hostnames, for example with shorter domains or a hostname that doesn't include the domain? See `hostnameFor` in `internal/docker/daemon.go`.
