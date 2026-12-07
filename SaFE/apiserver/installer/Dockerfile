ARG REGISTRY=docker.io
ARG GO_VERSION=1.25.0
ARG GOPROXY
FROM ${REGISTRY}/library/golang:${GO_VERSION} AS builder

ARG GOPROXY

ENV LANG="en_US.UTF-8"
ENV GO111MODULE="on"
ENV GOPROXY=${GOPROXY}
ENV GOROOT="/usr/local/go"
ENV GOBIN="/usr/local/go/bin"
ENV CGO_ENABLED=0
ENV GOPATH="/workspace/primus-safe/go"

COPY ./SaFE /workspace/primus-safe
WORKDIR /workspace/primus-safe
RUN mkdir dist && mkdir dist/logs
# The pod-side reverse-forward multiplexer is embedded in the apiserver and
# injected into a user's container over an exec, so it has to exist before the
# apiserver is compiled and has to cover every architecture a workload may run on.
RUN sh ./apiserver/installer/build-rfwd-mux.sh
RUN GOOS=linux GOARCH=amd64  go build -o dist/apiserver ./apiserver/cmd/main.go
RUN GOOS=linux GOARCH=amd64  go build -o dist/policy-migrate ./apiserver/cmd/policy-migrate

FROM  ${REGISTRY}/library/ubuntu:22.04
ARG APP_HOME=/opt/primus-safe/apiserver
RUN apt-get update
# ca-certificates: without the system's certificate authorities no HTTPS endpoint, such as S3, can be verified.
RUN apt-get install -y sed ca-certificates
COPY --from=builder /workspace/primus-safe/dist ${APP_HOME}
COPY ./SaFE/apiserver/installer/run.sh  ${APP_HOME}

RUN  ls  -l ${APP_HOME} && \
  echo 'umask 0027' | tee -a /etc/bashrc && \
  echo "export HISTSIZE=100" >> /etc/bashrc && \
  echo "export HISTSIZE=100" >> /etc/profile

RUN rm -rf /workspace/primus-safe

EXPOSE 8082
WORKDIR ${APP_HOME}
CMD ["/bin/sh", "run.sh"]
