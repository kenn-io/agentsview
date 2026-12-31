FROM --platform=$BUILDPLATFORM oven/bun:1.4.5 AS frontend-build

WORKDIR /src/frontend

COPY frontend/package.json frontend/bun.lock frontend/bunfig.toml ./
RUN bun install --frozen-lockfile

COPY frontend/ ./
COPY internal/importer/browser_requests/ /src/internal/importer/browser_requests/
RUN bun run build

FROM golang:1.27.5-bookworm AS build

ENV GOPROXY="https://proxy.golang.org|direct"

# The Go Bookworm image already includes the C/C++ toolchain and CA bundle.

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

# sqlite-vec's cgo bindings (pulled in via go.kenn.io/kit/vector/sqlitevec)
# #include "sqlite3.h", which this image does not ship. Compile them against
# the header of the exact SQLite amalgamation that mattn/go-sqlite3 bundles
# and statically links, so header and linked library always match.
# "-O2 -g" restates Go's built-in default, which setting CGO_CFLAGS would
# otherwise replace, leaving the SQLite amalgamation unoptimized (2-3x
# slower queries).
RUN mkdir -p /sqlite-include \
    && cp "$(go list -m -f '{{.Dir}}' github.com/mattn/go-sqlite3)/sqlite3-binding.h" /sqlite-include/sqlite3.h
ENV CGO_CFLAGS="-O2 -g -I/sqlite-include"

COPY . ./
COPY --from=frontend-build /src/frontend/dist ./internal/web/dist

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=

RUN go run ./internal/pricing/cmd/litellm-snapshot -restore

RUN CGO_ENABLED=1 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -tags fts5 -trimpath -buildvcs=false \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
      -o /out/agentsview ./cmd/agentsview

RUN /out/agentsview --version

# Kennembed, which AgentsView downloads to run local search models, needs the C++
# libraries that the "cc" base adds.
FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd AS runtime-base

# Collect the SSH client, directories, and user that the runtime image adds to
# its base. Keep this on the Debian release that the base is built from.
FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS runtime-files

RUN apt-get update \
    && apt-get install -y --no-install-recommends openssh-client

# Kennembed is not in the image, so nothing else notices if the base loses the
# C++ library that it needs.
RUN --mount=type=bind,from=runtime-base,target=/base \
    test -e /base/usr/lib/*/libstdc++.so.6

# OpenSSH runs ProxyJump, ProxyCommand, and "Match exec" from a user's config
# through /bin/sh, so dash comes along. Skip libraries that the base has.
RUN --mount=type=bind,from=runtime-base,target=/base \
    mkdir -p /runtime/usr/bin /runtime/etc/ssh \
    && cp /usr/bin/ssh /usr/bin/dash /runtime/usr/bin/ \
    && ln -s dash /runtime/usr/bin/sh \
    && cp /etc/ssh/ssh_config /runtime/etc/ssh/ \
    && ldd /usr/bin/ssh /usr/bin/dash > /tmp/libraries \
    && awk '$2 == "=>" {print "/usr" $3}' /tmp/libraries | sort -u > /tmp/library-paths \
    && while read -r library; do \
        [ -e "/base$library" ] || cp -L --parents "$library" /runtime || exit 1; \
    done < /tmp/library-paths \
    && cp /base/etc/passwd /base/etc/group /runtime/etc/ \
    && echo 'agentsview:x:1000:1000::/home/agentsview:/sbin/nologin' >> /runtime/etc/passwd \
    && echo 'agentsview:x:1000:' >> /runtime/etc/group

# A new named volume mounted at /data takes the owner of this directory.
RUN mkdir -p /runtime/agents \
    && install -d -o 1000 -g 1000 /runtime/data \
    && install -d -o 1000 -g 1000 /runtime/home/agentsview

FROM runtime-base

COPY --from=runtime-files /runtime/ /

# Docbank, the content store under the data directory, finds its lock
# directory through the passwd entry of the effective uid. Runtimes that pick
# an arbitrary non-root uid (Kubernetes runAsUser, docker --user) have no such
# entry, so point it at the data volume, which must already be writable.
ENV AGENTSVIEW_DATA_DIR=/data \
    DOCBANK_LOCK_DIR=/data/docbank-locks \
    AGENTSVIEW_MODE=serve \
    AGENTSVIEW_HOST=0.0.0.0 \
    AGENTSVIEW_REQUIRE_AUTH=true \
    AGENTSVIEW_NO_BROWSER=true

COPY --from=build /out/agentsview /usr/local/bin/agentsview

# Check that the dynamic loader finds every library in the finished image.
RUN ["/usr/local/bin/agentsview", "--version"]
RUN ["/usr/bin/ssh", "-V"]

EXPOSE 8080

USER 1000:1000

ENTRYPOINT ["/usr/local/bin/agentsview"]
CMD []
