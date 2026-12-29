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
      -ldflags "-s -w -X github.com/Jacob-Rose/central-repo-tracker/internal/version.Version=${VERSION} -X github.com/Jacob-Rose/central-repo-tracker/internal/version.Commit=${COMMIT}" \
      -o /out/rtd ./cmd/rtd \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/rtd /rtd
COPY LICENSE /LICENSE
COPY --from=build --chown=65532:65532 /out/data /data
ENV RT_DATA=/data RT_LISTEN=:8080 GOMEMLIMIT=96MiB GOGC=50
EXPOSE 8080
VOLUME /data
USER nonroot:nonroot
HEALTHCHECK --interval=1m --timeout=5s CMD ["/rtd", "healthcheck"]
ENTRYPOINT ["/rtd"]
