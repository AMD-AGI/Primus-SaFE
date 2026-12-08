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
RUN GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /vk-log-puller ./dataplane/vk-log-puller/cmd/vk-log-puller

FROM ${REGISTRY}/library/alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=builder /vk-log-puller /vk-log-puller

EXPOSE 9102
USER 65534
ENTRYPOINT ["/vk-log-puller"]
CMD ["--config=/etc/vk-log-puller/config.yaml", "-v=2"]
