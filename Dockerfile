# SPDX-FileCopyrightText: 2026 Intel Corporation
# SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
#
# SPDX-License-Identifier: Apache-2.0
#

FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS builder

WORKDIR $GOPATH/src/amf
COPY . .
ARG MAKEFLAGS
RUN make all

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS amf

# Build arguments for dynamic labels
ARG VERSION=dev
ARG VCS_URL=unknown
ARG VCS_REF=unknown
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.source="${VCS_URL}" \
    org.opencontainers.image.version="${VERSION}" \
    org.opencontainers.image.created="${BUILD_DATE}" \
    org.opencontainers.image.revision="${VCS_REF}" \
    org.opencontainers.image.url="${VCS_URL}" \
    org.opencontainers.image.title="amf" \
    org.opencontainers.image.description="Aether 5G Core AMF Network Function" \
    org.opencontainers.image.authors="Aether SD-Core <dev@lists.aetherproject.org>" \
    org.opencontainers.image.vendor="Aether Project" \
    org.opencontainers.image.licenses="Apache-2.0" \
    org.opencontainers.image.documentation="https://docs.sd-core.aetherproject.org/"

ARG DEBUG_TOOLS

RUN apk add --no-cache bash && \
    if [ "$DEBUG_TOOLS" = "true" ]; then \
        apk add --no-cache vim nano strace net-tools curl netcat-openbsd bind-tools; \
    fi

# Run as an unprivileged user
RUN addgroup -S -g 1000 aether && adduser -S -u 1000 -G aether aether

# Copy executable
COPY --chmod=755 --from=builder /go/src/amf/bin/* /usr/local/bin/.

USER 1000:1000
