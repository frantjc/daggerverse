# docker

A Dagger module for running Docker clients (the `docker` CLI, Testcontainers, `kind`, etc.) without Docker-in-Dagger. It serves the Docker Engine API and does what it is asked with Dagger instead of a Docker daemon:

- images are Dagger containers: `docker pull` is `container.from`, `docker build` is `directory.dockerBuild`, `docker push` is `container.publish`;
- containers are Dagger services;
- named volumes are Dagger cache volumes.

It's served by [Dogger](../dogger). See its README for its limitations, how it works and how to develop it.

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

Ports published with `-p`/`-P` are reachable at the alias that `bind` binds the service under, `docker` by default.

A container is also reachable at its own IP address, which `docker inspect` gives, on its own ports, whether or not they're published:

```sh
wget -qO- "http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$(docker ps -lq)"):8080"
```

### kind

[kind](https://kind.sigs.k8s.io) works with some caveats:

- `KIND_EXPERIMENTAL_CONTAINERD_SNAPSHOTTER` must be `native` - the `bind` function sets this on your behalf.

- The kubeconfig that `kind create cluster` writes points at the node's IP address rather than `127.0.0.1`. Dogger labels each published port with the address that it can be reached at, as Docker Desktop does (`desktop.docker.io/ports/<port>/tcp`), and kind prefers that label, so `kubectl` reaches the API server directly, wherever `bind` is called from:

```sh
kind create cluster --wait 3m
kubectl run hello --image=alpine --rm -i --restart=Never -- sh -c 'sleep 1; echo hello'
```
