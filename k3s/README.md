# k3s

A Dagger module for running an ephemeral [k3s](https://k3s.io/) cluster as a Dagger service, without Docker-in-Dagger. Useful for testing against a real Kubernetes cluster, e.g. with admission webhooks, aggregated APIs or workloads built in the same pipeline.

Everything a cluster needs is given before it starts, so a cluster is fully described by its inputs:

- `withContainer` loads a container into the cluster's container runtime under an image reference, like `kind load`, so that Pods can run it without pulling it.
- `withManifest`, `withManifests` and `withKustomization` apply manifests as the cluster starts, through k3s's auto-deploying manifests.

## use

Start a cluster and talk to it:

```sh
dagger api call -m github.com/frantjc/daggerverse/k3s cluster bind --container=docker.io/rancher/k3s:v1.36.6-k3s1 with-exec --args=kubectl,get,nodes stdout
```

`bind` binds the cluster to a container under an alias (`k3s` by default) and points `$KUBECONFIG` at it. To reach it some other way, e.g. through a tunnel, start `service` with the same alias and use `kubeConfig`, connecting to wherever the service is reachable and verifying kube-apiserver's certificate against the alias as the server name.

kube-apiserver accepts connections before it is ready, so wait for `/readyz` before using it.
