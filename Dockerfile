# syntax=docker/dockerfile:1.29@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# Cross-compile on the build host; Go handles TARGETARCH natively so no QEMU is needed.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags="-s -w -X main.version=$VERSION -X main.commit=$COMMIT -X main.date=$DATE" \
      -o /out/immich-skylight ./cmd/immich-skylight

# Static, rootless, no shell. Runs fine with readOnlyRootFilesystem: the only
# write path is STATE_FILE (mount a volume at /data).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS runtime

COPY --from=build /out/immich-skylight /immich-skylight

USER nonroot:nonroot
ENV STATE_FILE=/data/state.db \
    HTTP_ADDR=:8080
# 8080: metrics/health/workflow webhooks. 8081: control API (RECOMMEND_ENABLED).
EXPOSE 8080 8081
ENTRYPOINT ["/immich-skylight"]
CMD ["run"]
