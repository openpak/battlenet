# syntax=docker/dockerfile:1
# The Battle.net web tier: geo, telemetry-in and account for every Blizzard
# title a redirected console runs. Plain HTTP inside the pod network — Traefik
# terminates the guest's TLS for the three hostnames, the same arrangement as
# the among-us front.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/battlenet ./cmd/battlenet

FROM gcr.io/distroless/static@sha256:4c2cd1dee442c9a99924a378c7c126fac8fef14771579ef567c3f2bdd7a5122a
COPY --from=build /out/battlenet /battlenet
USER nonroot:nonroot
EXPOSE 21500 21501
ENTRYPOINT ["/battlenet"]
