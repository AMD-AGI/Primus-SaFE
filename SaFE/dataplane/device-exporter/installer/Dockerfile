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
RUN GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /device-exporter ./dataplane/device-exporter/cmd

FROM ${REGISTRY}/library/ubuntu:22.04

# nsenter (util-linux), lspci (pciutils) and the rdma CLI (iproute2).
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        util-linux \
        pciutils \
        iproute2 \
        rdma-core \
        infiniband-diags \
    && rm -rf /var/lib/apt/lists/*

# amd-smi supplies the GPU inventory; without it the exporter reports no GPUs.
RUN apt-get update && apt-get install -y --no-install-recommends \
        wget gnupg2 python3 python3-pip libdrm2 libdrm-amdgpu1 \
    && mkdir -p /etc/apt/keyrings \
    && wget -qO - https://repo.radeon.com/rocm/rocm.gpg.key | gpg --dearmor -o /etc/apt/keyrings/rocm.gpg \
    && echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/rocm.gpg] https://repo.radeon.com/rocm/apt/6.3 jammy main" \
        > /etc/apt/sources.list.d/rocm.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends amd-smi-lib \
    && pip3 install --no-build-isolation /opt/rocm/share/amd_smi \
    && apt-get purge -y wget gnupg2 \
    && apt-get autoremove -y \
    && rm -rf /var/lib/apt/lists/*

ENV PATH="/opt/rocm/bin:${PATH}"
ENV LD_LIBRARY_PATH="/opt/rocm/lib:/opt/rocm/lib64"

COPY --from=builder /device-exporter /usr/local/bin/device-exporter

EXPOSE 9403
ENTRYPOINT ["device-exporter"]
