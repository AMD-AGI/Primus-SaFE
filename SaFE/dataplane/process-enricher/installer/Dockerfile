ARG REGISTRY=docker.io
ARG GO_VERSION=1.25.5
ARG GOPROXY
FROM ${REGISTRY}/library/golang:${GO_VERSION} AS builder

ARG GOPROXY
ENV GO111MODULE="on"
ENV GOPROXY=${GOPROXY}
ENV CGO_ENABLED=0

COPY ./SaFE /workspace/primus-safe
WORKDIR /workspace/primus-safe
RUN GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /process-enricher ./dataplane/process-enricher/cmd/process-enricher

FROM ${REGISTRY}/library/alpine:3.20
COPY --from=builder /process-enricher /process-enricher

EXPOSE 9103
# Root, for the container runtime's socket and the /proc of every process on the node; the chart drops every
# capability and keeps the root filesystem read-only.
ENTRYPOINT ["/process-enricher"]
