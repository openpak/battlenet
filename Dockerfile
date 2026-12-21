# syntax=docker/dockerfile:1
# OpenPak Battle.net server:
#   - /battlenet : web tier (geo, telemetry-in, account), BGS gateway, D2R-services, D2R game-server
#   - /d2engine  : clean-room 5-act Diablo II simulation engine (MIT libd2; loads game data at
#                  runtime from BATTLENET_D2_DATA_DIR — zero proprietary assets baked into this image)
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build-go
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/battlenet ./cmd/battlenet

FROM --platform=$BUILDPLATFORM alpine:3.21@sha256:a8560b36e8b8210634f77d9f7f9efd7ffa463e380b75e2e74aff4511df3ef88c AS build-engine
ARG BUILDARCH TARGETARCH
RUN apk add --no-cache curl xz tar
WORKDIR /work
RUN set -eu; \
    case "$BUILDARCH" in \
      amd64) ZIG_ARCH="x86_64";  ZIG_SHA="3581863e3cbcfd0fce0efc682ce7e9e93da96668a977791d356a26d2a7e9b17a" ;; \
      arm64) ZIG_ARCH="aarch64"; ZIG_SHA="a1546d5646eb184437918d6635ca6b762a0e889eac09cef720ee7a1ed3fe7795" ;; \
      *) echo "unsupported build arch: $BUILDARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://ziglang.org/download/0.17.1/zig-${ZIG_ARCH}-linux-0.17.1.tar.xz" -o /tmp/zig.tar.xz; \
    echo "${ZIG_SHA}  /tmp/zig.tar.xz" | sha256sum -c -; \
    mkdir -p /opt/zig && tar -xJf /tmp/zig.tar.xz --strip-components=1 -C /opt/zig && rm -f /tmp/zig.tar.xz
COPY engine /work/engine
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) ZIG_TARGET="x86_64-linux-musl" ;; \
      arm64) ZIG_TARGET="aarch64-linux-musl" ;; \
      *) echo "unsupported target arch: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    cd /work/engine && /opt/zig/zig build -Dtarget="$ZIG_TARGET" -Doptimize=ReleaseSafe && \
    cp zig-out/bin/d2engine /out-d2engine

FROM gcr.io/distroless/static@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a
COPY --from=build-go /out/battlenet /battlenet
COPY --from=build-engine /out-d2engine /d2engine
USER nonroot:nonroot
EXPOSE 21500 21501 21503
ENTRYPOINT ["/battlenet"]
