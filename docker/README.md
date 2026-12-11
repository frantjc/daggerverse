# docker

A Dagger module for running Docker clients (the `docker` CLI, Testcontainers, `kind`, etc.) without Docker-in-Dagger. It serves the Docker Engine API and does what it is asked with Dagger instead of a Docker daemon:

- images are Dagger containers: `docker pull` is `container.from`, `docker build` is `directory.dockerBuild`, `docker push` is `container.publish`;
- containers are Dagger services;
- named volumes are Dagger cache volumes.

It's served by [Dogger](../dogger), which has how it works and how to develop it.

## use

`bind` binds the Docker Engine API to a container as a service and points `$DOCKER_HOST` at it, so that Docker clients in the container use it. Bring your own client, e.g. the `docker` CLI's image:

```sh
dagger api call -m github.com/frantjc/daggerverse/docker bind --container=docker.io/library/docker:29-cli terminal
```

Then, in the terminal, run container through `docker` and send it a request:

```sh
docker run -d -p 8080:8080 docker.io/nginxinc/nginx-unprivileged:1.29-alpine
wget -qO- http://docker:8080
```

"Why `docker`?" - See [limitations](#limitations).

### kind

[kind](https://kind.sigs.k8s.io) works, with a few settings:

```sh
export KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER=native
kind create cluster
kind export kubeconfig --internal
kubectl get nodes
```

- containerd's default snapshotter can't use this module's volumes, so set `KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER=native`;
- the kubeconfig that `kind create cluster` writes has the address that the API server's port is published on, which `kubectl` can't reach, so `kind export kubeconfig --internal` points it at the cluster's node instead;
- cluster names can be at most 9 characters, as a node's name, e.g. `kind-control-plane`, is limited like any container's (see below).

## limitations

- Ports published with `-p`/`-P` are published on the service, not the client, so with the default alias, `-p 8080:80` is reachable at `docker:8080`. A port published on `127.0.0.1` is on the service's loopback, not the client's.
- Bind mounts of the caller's files aren't supported: a bind mount's source is a path in the service's own container, not the client's. The service does listen on `/var/run/docker.sock` in its own container, though, so containers that bind-mount the socket for special cases, e.g. Testcontainers' Ryuk, can talk to it. Bind mounts are snapshots, so writes to them aren't seen outside of the container. Use named volumes to share files between containers.
- Each container is reachable from others by its name, as on a Docker network, but network aliases and `--link`s only resolve to containers that were already running when the container that uses them started.
- Only the classic builder's API is served (clients are told BuildKit isn't supported). `docker buildx` and `docker build` with `DOCKER_BUILDKIT=1` don't work. `docker build` output is Dagger's progress rather than the build's.
- A container's name is its hostname, to which Dagger adds a domain of its own. So names must be able to be hostnames (no dots, and starting and ending with a letter or digit; `_` becomes `-` and capitals become lowercase) of up to 23 characters, where Docker's needn't be. A container's hostname can only be its name (`--hostname` equal to `--name`), and its domain name (`--domainname`) can't be set.
- What can't be done is refused rather than ignored. Creating a container with `--network host`, `none` or `container:…`, `--add-host`, a published UDP port or resource limits (`--memory`, `--cpus`, `--pids-limit` and the like) fails, and `docker pause`, `docker commit`, `docker diff`, `docker update` and `docker system df` aren't implemented.
- Containers that bind the same service in one Dagger session share it, as they would a Docker daemon.
