# Environment preparation only. Applications and corpora are mounted per run.
ARG GO_IMAGE=golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
ARG PYTHON_IMAGE=ghcr.io/astral-sh/uv:0.9.30-python3.13-bookworm-slim@sha256:531f855bda2c73cd6ef67d56b733b357cea384185b3022bd09f05e002cd144ca
FROM oven/bun:1.4.5@sha256:3aa040e5445efa09d75bb428a64ba50db13e2b3ac9b6b0c7f145615f62b2ee18 AS bun
FROM ${GO_IMAGE} AS go

FROM ${PYTHON_IMAGE} AS builder
ARG DEBIAN_SNAPSHOT=20261023T000000Z
COPY --from=go /usr/local/go /usr/local/go
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
ENV PATH="/usr/local/go/bin:/usr/local/bin:${PATH}" GOTOOLCHAIN=local
COPY snapshot-apt.sh /snapshot-apt.sh
RUN bash /snapshot-apt.sh "$DEBIAN_SNAPSHOT" && \
    apt-get install -y --no-install-recommends gcc g++ make git curl ca-certificates libsqlite3-dev
WORKDIR /src
USER 1000:1000

FROM ${PYTHON_IMAGE} AS runtime
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
ARG DEBIAN_SNAPSHOT=20261023T000000Z
ENV PLAYWRIGHT_BROWSERS_PATH=/opt/browsers
COPY snapshot-apt.sh /snapshot-apt.sh
RUN bash /snapshot-apt.sh "$DEBIAN_SNAPSHOT" && \
    apt-get install -y --no-install-recommends postgresql postgresql-client curl python3
WORKDIR /opt/playwright
COPY package.json bun.lock bunfig.toml ./
RUN bun install --frozen-lockfile && bun run playwright install --with-deps chromium && \
    sha256sum bun.lock > /opt/playwright/lock.sha256
# PostgreSQL only starts on files its own user owns, and initdb needs a user
# with a name. Captures run as the worker's numeric user, so keep a readable
# cluster for each run to copy.
RUN ln -s /usr/lib/postgresql/*/bin /opt/postgresql-bin && \
    install -d -o postgres -g postgres /opt/postgresql && \
    su postgres -c '/opt/postgresql-bin/initdb --auth=trust --locale=C.UTF-8 /opt/postgresql' && \
    chmod -R a+rX /opt/postgresql
WORKDIR /work
USER 1000:1000
