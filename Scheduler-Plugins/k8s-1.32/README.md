# kube-scheduler for Kubernetes 1.32 clusters

This directory is a Go module of its own. It builds the scheduler that chart 0.31.8 runs, against the
Kubernetes 1.32.5 libraries. The parent directory builds against Kubernetes 1.35, and that scheduler does not
schedule on a Kubernetes 1.32 or 1.33 cluster.

`pkg/topologyipsort` is the plugin of `../pkg/topologyipsort` with the framework types of Kubernetes 1.32.
A change to one of the two belongs in the other as well.

The module is not listed in the repository's `go.work`, so build and test it with `GOWORK=off`. Go 1.24.2 is
the version in `go.mod`:

```bash
GOWORK=off GOTOOLCHAIN=go1.24.2 go test ./pkg/topologyipsort/
GOWORK=off GOTOOLCHAIN=go1.24.2 CGO_ENABLED=0 go build -trimpath -buildvcs=false \
  -ldflags '-X k8s.io/component-base/version.gitVersion=v0.0.<date> -w' \
  -o bin/kube-scheduler cmd/scheduler/main.go
```

`-trimpath -buildvcs=false` keep the build directory and the state of the checkout out of the binary, so one
commit and one `gitVersion` give the same binary on any linux/amd64 machine. The published images are built
this way.

Keep the `v0.0.` prefix of `gitVersion`. The value must begin with `v<major>.<minor>.<patch>`, or the binary
panics when it starts. With major and minor 0 the scheduler takes the Kubernetes version of its libraries, 1.32,
as its own; any other major and minor become the version its feature gates are checked against.

Remove this directory once no cluster runs chart 0.31.8.
