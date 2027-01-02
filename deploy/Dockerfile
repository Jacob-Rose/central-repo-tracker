# Build from the repo root:  docker build -f deploy/Dockerfile -t repo-tracker .
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w -X github.com/Jacob-Rose/stray/internal/version.Version=${VERSION} -X github.com/Jacob-Rose/stray/internal/version.Commit=${COMMIT}" \
      -o /out/bin/strayd ./cmd/strayd \
 && ln -s strayd /out/bin/rtd \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
# strayd, and its old name rtd, which compose files copied to a NAS still run
# as their health check.
COPY --from=build /out/bin/ /
COPY LICENSE /LICENSE
COPY --from=build --chown=65532:65532 /out/data /data
# The old names, on purpose: a compose file may set either, and STRAY_ wins over
# RT_, so these defaults must be the weaker of the two.
ENV RT_DATA=/data RT_LISTEN=:8080 GOMEMLIMIT=96MiB GOGC=50
EXPOSE 8080
VOLUME /data
USER nonroot:nonroot
HEALTHCHECK --interval=1m --timeout=5s CMD ["/strayd", "healthcheck"]
ENTRYPOINT ["/strayd"]
