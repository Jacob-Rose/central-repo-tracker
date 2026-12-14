# Build from the repo root:  docker build -f deploy/Dockerfile -t repo-tracker/rtd .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=none
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X repotracker/internal/version.Version=${VERSION} -X repotracker/internal/version.Commit=${COMMIT}" \
      -o /out/rtd ./cmd/rtd

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/rtd /rtd
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/rtd"]
