# syntax=docker/dockerfile:1.29
#
# The development and CI toolchain, one stage per check.
#
# Every tool this repository lints, formats or tests with lives here, pinned, so
# a fresh clone needs only docker and task on the host and CI runs the exact
# same versions instead of installing its own. The Taskfile drives the stages
# through `docker buildx build --target`.
#
# Two properties matter and are easy to lose:
#
#   - Cache shape. Tools arrive as released binaries rather than compiled from
#     source, so no check waits on a toolchain build. The module graph is
#     downloaded in a stage that does not sit downstream of the tools, so
#     bumping a linter does not re-download it. The Go build and module caches
#     are shared BuildKit caches keyed per repository.
#   - Linux. Large parts of internal/nvmlnative are behind a `linux && cgo`
#     build tag, so a host toolchain on macOS excludes them from the build
#     entirely and lints nothing at all. Running the checks here is the only way
#     the code CI sees is the code checked locally.
#
# The check toolchain's base images and tool versions live here so CI and local runs stay in sync.
# Because golang is pinned by digest, Renovate groups it with go.mod and
# GOTOOLCHAIN=local inside the image catches any drift.
# renovate: depName=golangci/golangci-lint datasource=github-releases
ARG GOLANGCI_LINT_VERSION=2.16.0
# renovate: depName=mvdan/sh datasource=github-releases
ARG SHFMT_VERSION=3.15.0
# renovate: depName=grafana/dashboard-linter datasource=github-releases
ARG DASHBOARD_LINTER_VERSION=0.5.2
# the single declaration of the goreleaser version: the workflows read it from
# here rather than carrying their own, so the version that validates the release
# config is always the version that performs the release
ARG GORELEASER_VERSION=v2.20.6

FROM koalaman/shellcheck:v0.12.0@sha256:58f379f5dc85dd049c9795f66706745f7cf9c8638f5149f4a5b87c0d42de4149 AS shellcheck-bin
FROM goreleaser/goreleaser:${GORELEASER_VERSION}@sha256:c936fa7223dad39e2f0dfee643bfc14d14a55acc96ae8a7bc68f02633e24a223 AS goreleaser-bin

# released binaries, fetched rather than compiled, so no check waits on a
# toolchain build. The downloads are a linear chain: bumping an earlier tool
# re-fetches the later ones, which is a few seconds and not worth a stage per
# tool.
FROM alpine:3@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS tools
RUN apk add --no-cache curl tar git
ARG TARGETARCH
ARG GOLANGCI_LINT_VERSION
RUN curl -sSfL "https://github.com/golangci/golangci-lint/releases/download/v${GOLANGCI_LINT_VERSION}/golangci-lint-${GOLANGCI_LINT_VERSION}-linux-${TARGETARCH}.tar.gz" \
    | tar -xz -C /usr/local/bin --strip-components=1 "golangci-lint-${GOLANGCI_LINT_VERSION}-linux-${TARGETARCH}/golangci-lint"
ARG SHFMT_VERSION
RUN curl -sSfL -o /usr/local/bin/shfmt "https://github.com/mvdan/sh/releases/download/v${SHFMT_VERSION}/shfmt_v${SHFMT_VERSION}_linux_${TARGETARCH}" \
    && chmod +x /usr/local/bin/shfmt
ARG DASHBOARD_LINTER_VERSION
RUN curl -sSfL "https://github.com/grafana/dashboard-linter/releases/download/v${DASHBOARD_LINTER_VERSION}/dashboard-linter_${DASHBOARD_LINTER_VERSION}_linux_${TARGETARCH}.tar.gz" \
    | tar -xz -C /usr/local/bin dashboard-linter
COPY --from=shellcheck-bin /bin/shellcheck /usr/local/bin/shellcheck
COPY --from=goreleaser-bin /usr/bin/goreleaser /usr/local/bin/goreleaser

# the Go toolchain and the module graph. Deliberately NOT downstream of `tools`:
# a linter bump must not re-download the modules.
# The image ships GOTOOLCHAIN=local, so a go.mod that declares a newer Go fails
# the download here instead of fetching a toolchain behind the pinned digest.
FROM golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4 AS deps
ENV CGO_ENABLED=1
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    go mod download

# only the Go tree: a docs, dashboard or packaging edit must not rerun the Go
# checks
FROM deps AS base
COPY cmd ./cmd
COPY internal ./internal
COPY hack/gen-docs ./hack/gen-docs

FROM base AS lint-golangci-lint
COPY .golangci.yml ./
COPY --from=tools /usr/local/bin/golangci-lint /usr/local/bin/
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    --mount=type=cache,target=/root/.cache/golangci-lint,id=nvidia_gpu_exporter/golangci-lint \
    golangci-lint run --timeout=5m ./...

# the Windows service is behind a build tag that a Linux analysis pass excludes,
# so it needs a pass of its own. Its GPU-tagged counterpart needs no separate
# stage: that tag is set in the linter's own config and so applies above.
FROM base AS lint-golangci-lint-windows
COPY .golangci.yml ./
COPY --from=tools /usr/local/bin/golangci-lint /usr/local/bin/
ENV GOOS=windows
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    --mount=type=cache,target=/root/.cache/golangci-lint,id=nvidia_gpu_exporter/golangci-lint \
    golangci-lint run --timeout=5m ./...

FROM base AS lint-go-mod-tidy
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    go mod tidy --diff

FROM base AS unit-tests
COPY install/slurm ./install/slurm
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    go test -race -coverpkg=./... -coverprofile=/tmp/coverage.out -covermode=atomic -timeout 20m ./...

# the GPU-tagged parity test never runs without hardware, but it must keep
# compiling so it cannot rot between the rare sessions where a GPU exists
FROM base AS lint-gpu-tagged-test
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    go test -run '^$' -tags gpu ./internal/integration/

FROM base AS lint-docs
COPY docs/CONFIGURE.md docs/DEMO.md ./docs/
RUN --mount=type=cache,target=/root/.cache/go-build,id=nvidia_gpu_exporter/go-build \
    --mount=type=cache,target=/go/pkg,id=nvidia_gpu_exporter/go-pkg \
    go run ./hack/gen-docs -check

FROM ghcr.io/igorshubovych/markdownlint-cli:v0.50.1@sha256:a5c590cf2782823187f45dc49c40c0e51c7343133b0a3a49b293767e58f88767 AS lint-markdown
WORKDIR /src
COPY . .
# --dot: without it the tracked markdown under .github/ is skipped entirely
RUN markdownlint --dot .

FROM tools AS lint-shell
WORKDIR /src
COPY . .
RUN find . -name '*.sh' -print0 | xargs -0 shellcheck
RUN find . -name '*.sh' -print0 | xargs -0 shfmt -d -i 2 -ci -sr

# only the dashboards, so unrelated edits leave this cached
FROM tools AS lint-dashboard
WORKDIR /src
COPY docs/grafana ./docs/grafana
RUN dashboard-linter lint --strict docs/grafana/dashboard.json
RUN dashboard-linter lint --strict docs/grafana/dashboard-overview.json

# goreleaser refuses to run outside a repository with a remote, but it only
# reads the config. A synthetic repository satisfies it, which keeps .git out of
# the build context entirely: .git changes on every commit and would otherwise
# invalidate every stage that copies the tree.
FROM tools AS lint-goreleaser
WORKDIR /src
COPY .goreleaser.yml ./
RUN git init -q . \
    && git remote add origin https://github.com/utkuozdemir/nvidia_gpu_exporter.git \
    && goreleaser check

# the workflows, audited offline: the audits that ask GitHub about an action's
# pin are skipped, and Renovate keeps those fresh anyway. Every finding fails
# the stage, and an accepted one carries its reason, in .github/zizmor.yml or
# in an ignore comment on the line. Its own image rather than the tools stage:
# the binary is built against glibc and does not run on alpine.
FROM ghcr.io/zizmorcore/zizmor:1.33.1@sha256:ecd3ffe6158de1322e05a044ed43749bee12b1dccb7e1a7859bc6ac4b2a1c516 AS lint-workflows
WORKDIR /src
COPY .github ./.github
RUN zizmor --offline --config .github/zizmor.yml .github

# the formatters run against a bind-mounted working tree rather than a stage
# export, so this stage carries the tools and the Go toolchain but no sources
FROM deps AS fmt
COPY --from=tools /usr/local/bin/golangci-lint /usr/local/bin/shfmt /usr/local/bin/
