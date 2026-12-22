# syntax=docker/dockerfile:1.7

FROM golang:1.26.12-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0 AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG BUILD_COMMIT=""
ARG WACKYPUB_COMMIT=d8aed561694aa2968bdddf43274355ff7d9cfbe8

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Build wackyweb as a static binary for the target platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X github.com/colinrgodsey/wackyweb/internal/webassets.BuildVersion=${BUILD_COMMIT}" -o /out/wackyweb .

# Build the pinned wackypub CLI binary from its own go.mod/go.sum (used for tcp-bridge
# remote mode and local stdio-serve).
RUN git init /tmp/wackypub && \
    git -C /tmp/wackypub remote add origin https://github.com/colinrgodsey/wackypub.git && \
    git -C /tmp/wackypub fetch --depth 1 origin "${WACKYPUB_COMMIT}" && \
    git -C /tmp/wackypub checkout --detach FETCH_HEAD && \
    cd /tmp/wackypub && \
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
