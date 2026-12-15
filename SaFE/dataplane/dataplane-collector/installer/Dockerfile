ARG REGISTRY=docker.io
ARG GO_VERSION=1.25.5
ARG GOPROXY
FROM ${REGISTRY}/library/golang:${GO_VERSION} AS builder

ARG GOPROXY
ARG VERSION=dev
ENV GO111MODULE="on"
ENV GOPROXY=${GOPROXY}
ENV CGO_ENABLED=0

COPY ./SaFE /workspace/primus-safe
WORKDIR /workspace/primus-safe
RUN GOOS=linux GOARCH=amd64 go build \
    -ldflags="-s -w -X github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg.Version=${VERSION}" \
    -o /dataplane-collector ./dataplane/dataplane-collector/cmd

FROM ${REGISTRY}/library/alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=builder /dataplane-collector /dataplane-collector

EXPOSE 8085
USER 65534
ENTRYPOINT ["/dataplane-collector"]
CMD ["--config=/etc/dataplane-collector/config.yaml", "-v=2"]
