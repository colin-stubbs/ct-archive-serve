# Base images are pinned by digest; Dependabot (docker ecosystem) keeps the
# tags and digests current.
FROM docker.io/golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS build

WORKDIR /src

# Copy go.mod and go.sum first for better layer caching
COPY go.mod go.sum ./

# Download dependencies (cached layer if go.mod/go.sum unchanged)
RUN go mod download

# Copy source code
COPY cmd/ ./cmd/
COPY internal/ ./internal/

ENV CGO_ENABLED=0

# Version reported by -version, the startup log and ct_archive_serve_build_info.
# image.yml passes the release tag (v1.2.3) or <branch>-<commit>.
ARG VERSION=""

RUN go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ct-archive-serve ./cmd/ct-archive-serve && \
  mkdir -p /out/archive

# Runtime: distroless static (no shell, package manager or curl), so the
# image carries little beyond the static binary, CA certificates and tzdata.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/ct-archive-serve /ct-archive-serve
# Default CT_ARCHIVE_PATH (mount the archive here), owned by nobody as before.
COPY --from=build --chown=65534:65534 /out/archive /var/log/ct/archive

USER 65534:65534

EXPOSE 8080

# The binary checks itself: GET http://127.0.0.1:8080/logs.v3.json must
# answer 200 with a log list.
HEALTHCHECK --interval=30s --timeout=10s --start-period=10s --retries=3 \
  CMD ["/ct-archive-serve", "-healthcheck"]

ENTRYPOINT ["/ct-archive-serve"]
