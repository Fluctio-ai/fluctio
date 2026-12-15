# --- Stage 1: Build web UI ---
FROM node:22-alpine AS web-builder
WORKDIR /src/web
# Pin pnpm: `latest` started pulling v11, which made
# pnpm-workspace.yaml's onlyBuiltDependencies allow-list ineffective
# under --frozen-lockfile (v11 wants an interactive `pnpm approve-builds`
# step that has nowhere to run in a non-TTY Docker build), failing the
# image build with ERR_PNPM_IGNORED_BUILDS on msw/sharp/unrs-resolver.
RUN corepack enable && corepack prepare pnpm@10.15.0 --activate
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ .
# STATIC_EXPORT=1 is required: next.config.ts only sets output: "export"
# when this is on (it's off for `next dev` so dynamic chat routes work).
# Without it no web/out is produced and the COPY below fails. Makefile's
# build-web and scripts/dev-build.sh set the same flag.
RUN STATIC_EXPORT=1 pnpm build

# --- Stage 2: Build Go binary ---
FROM golang:1.25-alpine AS go-builder
RUN apk add --no-cache git python3
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Embed the built web UI
COPY --from=web-builder /src/web/out internal/setup/web
# Refresh the embedded model-meta table from models.dev at image build time
# so new models / updated limits ship without a manual script run. Only
# lives in the builder stage (python3 is not in the final runtime image).
# Best-effort: set FLUCTIO_REFRESH_MODEL_META=0 for offline/reproducible
# builds; on network/parse failure keep the committed snapshot and continue.
ARG FLUCTIO_REFRESH_MODEL_META=1
RUN if [ "$FLUCTIO_REFRESH_MODEL_META" = "1" ]; then \
        python3 scripts/extract_model_meta.py --refresh || \
        echo "WARN: model-meta refresh failed; using committed internal/config/model_meta.json"; \
    fi
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
# Stamp BOTH symbol sets — `main.*` for the legacy `fluctio version` CLI
# consumer and `internal/buildinfo.*` for the agent runtime + the About
# page in the web UI. Mirrors the Makefile / scripts/release.sh ldflags
# so a docker-built image identifies itself the same way the released
# binary does; without the buildinfo line the About page silently shows
# "dev" on every published image (the symptom that triggered this fix).
RUN CGO_ENABLED=0 go build \
    -ldflags "-s -w \
      -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE} \
      -X github.com/fluctio-ai/fluctio/internal/buildinfo.Version=${VERSION} \
      -X github.com/fluctio-ai/fluctio/internal/buildinfo.Commit=${COMMIT} \
      -X github.com/fluctio-ai/fluctio/internal/buildinfo.Date=${DATE}" \
    -o /fluctio ./cmd/fluctio

# --- Stage 3: Runtime ---
FROM alpine:3.21
# docker-cli: the agent's `exec` sandbox spawns sibling containers on the
# HOST daemon via /var/run/docker.sock (see deploy/docker/docker-compose.yml).
# Without docker-cli in the image, sandbox creation fails with
# `exec: "docker": executable file not found in $PATH`.
# nodejs+npm: stdio MCP servers run as gateway subprocesses — without node,
# `npx`-based servers fail to start and mcp.NewManager silently skips them
# (only a Warn in the log; no tools appear in chat).
RUN apk add --no-cache ca-certificates tzdata docker-cli nodejs npm
COPY --from=go-builder /fluctio /usr/local/bin/fluctio

# Default data directory. Override at runtime with FLUCTIO_HOME, but the
# default value here lets `docker run fluctio/fluctio` work with no env.
ENV FLUCTIO_HOME=/data/.fluctio \
    HOME=/data
RUN mkdir -p /data/.fluctio /data/.fluctio/skills
VOLUME /data/.fluctio

# Bundle built-in skills
COPY skills/ /data/.fluctio/skills/

EXPOSE 18953
ENTRYPOINT ["fluctio"]
CMD ["gateway"]
