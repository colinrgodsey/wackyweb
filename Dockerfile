# syntax=docker/dockerfile:1.7

FROM golang:1.26.12-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0 AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG WACKYPUB_COMMIT=efb4a8466fee972c17feb643d408c6e10f8d33eb

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Build wackyweb as a static binary for the target platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/wackyweb .

# Build the pinned wackypub CLI binary from its own go.mod/go.sum (used for tcp-bridge
# remote mode and local stdio-serve).
# NOTE: wackypub@efb4a8466fee pins google.golang.org/grpc@v1.81.0, golang.org/x/net@v0.57.0,
# and golang.org/x/crypto@v0.54.0, which carry 8 fixable Trivy HIGH CVEs (CVE-2026-56854,
# CVE-2026-78661, CVE-2026-78669, CVE-2026-97044, CVE-2026-97047, CVE-2026-84304,
# CVE-2026-84445, GHSA-hrxh-6v49-42gf). We bump those three indirect transport modules here
# so the published container image stays clean; remove this `go get` once upstream wackypub
# bumps them (tracked separately in wackypub).
RUN git init /tmp/wackypub && \
    git -C /tmp/wackypub remote add origin https://github.com/colinrgodsey/wackypub.git && \
    git -C /tmp/wackypub fetch --depth 1 origin "${WACKYPUB_COMMIT}" && \
    git -C /tmp/wackypub checkout --detach FETCH_HEAD && \
    cd /tmp/wackypub && \
    go get google.golang.org/grpc@v1.83.2 golang.org/x/net@v0.65.0 golang.org/x/crypto@v0.61.0 && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/wackypub .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=builder /out/wackyweb /usr/local/bin/wackyweb
COPY --from=builder /out/wackypub /usr/local/bin/wackypub

USER 65532:65532
ENV PATH="/usr/local/bin" \
    WACKYWEB_LISTEN=":8787"
EXPOSE 8787

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/usr/local/bin/wackyweb", "-healthcheck", "http://127.0.0.1:8787/healthz"]

ENTRYPOINT ["/usr/local/bin/wackyweb"]
