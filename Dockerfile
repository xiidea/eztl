# syntax=docker/dockerfile:1.7
ARG GO_VERSION=1.27

# Build on the native builder platform and cross-compile for the target:
# multi-arch images without slow QEMU emulation.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
# CGO-free: pgx and modernc.org/sqlite are pure Go -> fully static binary.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/eztl ./cmd/eztl

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.title="Easy ETL" org.opencontainers.image.source="https://github.com/xiidea/eztl"
COPY --from=build /out/eztl /eztl
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/eztl"]
