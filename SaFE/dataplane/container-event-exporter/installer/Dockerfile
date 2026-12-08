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
RUN GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /container-event-exporter ./dataplane/container-event-exporter/cmd

FROM ${REGISTRY}/library/alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=builder /container-event-exporter /container-event-exporter

EXPOSE 8085
USER 65534
ENTRYPOINT ["/container-event-exporter"]
CMD ["--config=/etc/container-event-exporter/config.yaml", "-v=2"]
