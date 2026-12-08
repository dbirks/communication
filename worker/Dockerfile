# syntax=docker/dockerfile:1
# Worker execution image (ADR-0007): Go control-plane binary in worker mode
# plus the Node runtime and pinned ACP adapters the launchers spawn
# (worker/launchers.yaml, internal/agent/acp/launchers.go), and — from M3 —
# the two execution-plane binaries a unit needs before it can launch anything:
# the nono sandbox and the APM package manager.
#
# Version pinning rule (04-agent-runtime compatibility): every dependency here
# is an exact version *and* a verified digest. Upgrades are deliberate, reviewed
# changes to this file, never floating tags.
#
# The standalone harness CLIs (@anthropic-ai/claude-code, @openai/codex)
# that this file used to install globally are deliberately gone: both
# adapters spawn their *own* bundled harness runtimes, not PATH binaries —
# observed in the adapter sources at these pins (re-read from the published
# dist bundles when the pins moved): claude-agent-acp 0.106.0
# resolves `CLAUDE_CODE_EXECUTABLE ?? claudeCliPath()`, and claudeCliPath()
# resolves the platform binary bundled inside @anthropic-ai/claude-agent-sdk
# (never a PATH lookup); codex-acp 2.6.0 spawns `CODEX_PATH` only when set
# and otherwise `require.resolve("@openai/codex/bin/codex.js")` from its own
# node_modules. Keeping the global CLIs shipped ~690 MB of duplicate native
# binaries that no process ever executed. Harness *authentication* is
# unaffected: it rides CLAUDE_CONFIG_DIR / CODEX_HOME (compose.harness.yml),
# which the bundled runtimes read the same way. The real-agent proof
# (communication doctor --acp claude plus a live two-turn conversation) was
# re-run against this image before shipping it.
#
# Base image: trixie, not bookworm, because of one measured dependency. APM
# 0.34.0 bundles libpython3.12, which needs GLIBC_2.38 (observed in the release
# tarball when the pin moved — objdump on _internal/libpython3.12.so.1.0); bookworm ships 2.36 and
# the binary dies at import with
#   Failed to load Python shared library ... version `GLIBC_2.38' not found
# trixie ships 2.41. This was verified by running the actual binary in both
# images, not by reading a release note. nono 0.81.0 needs only GLIBC_2.34 and
# would have run on bookworm; the base is chosen by the stricter requirement.

# Stage 1: build the Go binary. No toolchain survives into the final image.
FROM golang:1.27.4-trixie AS gobuild
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# .dockerignore excludes ui/dist; the worker never serves the UI, but
# ui/embed.go still needs a file to satisfy //go:embed all:dist.
RUN mkdir -p ui/dist && touch ui/dist/.gitkeep
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/communication ./cmd/communication
# The devenv preparation's LD_PRELOAD shim (worker/nixroot/nix-root-opath.c):
# retries a denied directory open of "/" as O_PATH, as upstream Nix does, so
# devenv's embedded Nix can build its eval state under Landlock. The gcc is
# the golang image's own; nothing new is installed.
RUN gcc -shared -fPIC -O2 -Wall -Wextra -o /out/nix-root-opath.so worker/nixroot/nix-root-opath.c -ldl

# Stage 2: install the pinned adapters off-line from the final image, so the
# npm cache (~600 MB at these pins) never lands in any shipped layer.
FROM node:24-trixie-slim AS npmdeps
ARG CLAUDE_ACP_VERSION=0.107.0
ARG CODEX_ACP_VERSION=2.6.0
ARG PI_VERSION=1.5.2
ARG PI_ACP_VERSION=0.0.34
RUN --mount=type=cache,target=/root/.npm \
    npm install -g --omit=dev --no-update-check --no-fund --no-audit \
      "@agentclientprotocol/claude-agent-acp@${CLAUDE_ACP_VERSION}" \
      "@agentclientprotocol/codex-acp@${CODEX_ACP_VERSION}" \
      "@earendil-works/pi-coding-agent@${PI_VERSION}" \
      "pi-acp@${PI_ACP_VERSION}"

# Stage 2b: fetch and verify the execution-plane binaries.
#
# Both digests are checked against what the project observed, and the check is
# `sha256sum -c` rather than a visual comparison: a worker image whose sandbox
# binary is not the binary that was probed would make every
# docs/compatibility/SANDBOX.md row a claim about some other build.
#
#   nono v0.81.0  — matches the published SHA256SUMS.txt for that release
#                   (downloaded, `sha256sum`-ed and cross-checked 2026-11-12).
#                   The probe matrix in docs/compatibility/SANDBOX.md ran on the
#                   v0.80.0 build (tarball sha256 6da665b6…f17037f, recorded
#                   there); that evidence predates this pin and is unchanged.
#   apm v0.34.0   — matches the release's own apm-linux-x86_64.tar.gz.sha256
#                   (downloaded, `sha256sum`-ed and cross-checked 2026-11-12).
#                   docs/compatibility/APM.md's provenance line records the
#                   superseded 0.34.0 vendor.
#   gh v2.104.0   — matches the release's own gh_2.104.0_checksums.txt (cli/cli
#                   v2.104.0, published 2026-11-12); downloaded, `sha256sum`-ed
#                   and cross-checked 2026-11-12, the same source the apm pin used.
#   mise v2026.12.5 — matches the release's own SHASUMS256.txt (jdx/mise
#                   v2026.12.5); downloaded, `sha256sum`-ed and cross-checked
#                   2026-12-08 (the release's `latest` tag on that date).
#   devbox v0.23.0 — matches the release's own checksums.txt (jetify-com/devbox
#                   0.23.0); downloaded, `sha256sum`-ed and cross-checked
#                   2026-12-08 (the release's `latest` tag on that date).
#   mise and devbox are the environment-preparation binaries ADR-0093 points
#   4-5 pins into the image; their data/cache live on the node toolchain volume,
#   not in this image, and nix/devenv are deliberately NOT added here.
#
# The musl nono build is deliberately NOT used even though it would have no glibc
# dependency at all: the probe matrix ran against the gnu build, and ADR-0019's
# contract is about the binary that was tested. Swapping the libc flavor of a
# sandbox to make a Dockerfile tidier is exactly the kind of unverified
# substitution the compatibility tables exist to prevent.
FROM node:24-trixie-slim AS executionbin
ARG NONO_VERSION=0.81.0
ARG NONO_SHA256=7ecc33ff9c349bdfa84b4496e7a7555f67bcc33f1e125c7df9efb653c6c4e569
ARG APM_VERSION=0.34.0
ARG APM_SHA256=4487af55604b4fa6f4587f3ee6e833b44ce99c491f11069790e4e13e297cde8c
ARG GH_VERSION=2.104.0
ARG GH_SHA256=98cb101ad87dbbd3f6b2f2bfcbd43197ccd07643140121d8a9cfaa91eadbc24e
ARG MISE_VERSION=2026.12.5
ARG MISE_SHA256=5fb1852d53073644a6024edab1cb9740b71f4ed84fda402eb605f20e2ecc0db3
ARG DEVBOX_VERSION=0.23.0
ARG DEVBOX_SHA256=c6a853f6b7b4bb3d575299528459a534d5a70fa5ff84210c39dfc1899c32a108
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
# Offline release-asset cache: scripts/fetch-release-assets.sh pre-populates
# .release-assets/ at the repo root (git-ignored except the committed .keep, so
# this COPY succeeds even on a checkout that never ran the script, and the
# .dockerignore deliberately does NOT exclude the directory). Every asset the
# fetch lands here is used INSTEAD of the release-CDN download below — and the
# download was never trusted anyway: the same `sha256sum -c` verification runs
# over the cached file, so a corrupt or substituted copy fails the build
# exactly like a bad download. Keyed by hashFiles('worker/Dockerfile') in CI.
COPY .release-assets/ /tmp/release-assets/
# Every release fetch below carries the retry flag set because GitHub's
# release-asset CDN returns 504 Gateway Time-outs intermittently (observed on
# the nono v0.80.0 tarball: the same URL alternating 200/504, three image
# builds failed on it). `--retry-all-errors` is what makes `-f` retries work at
# all — plain `--retry` only covers transient errors, and a 504 turned into a
# curl exit 22 by `-f` is not one. The digests below are unchanged and still
# verified with `sha256sum -c`: retries affect fetching, never verification.
RUN set -eu; \
    mkdir -p /out; \
    cd /tmp; \
    fetch() { \
      if [ -s "/tmp/release-assets/$2" ]; then \
        echo "release-assets: using build-context copy of $2"; \
        cp "/tmp/release-assets/$2" "$1"; \
      else \
        curl -fsSL --retry 8 --retry-all-errors --retry-delay 15 --retry-max-time 600 --connect-timeout 20 -o "$1" "$3"; \
      fi; \
    }; \
    fetch nono.tgz "nono-v${NONO_VERSION}-x86_64-unknown-linux-gnu.tar.gz" \
      "https://github.com/nolabs-ai/nono/releases/download/v${NONO_VERSION}/nono-v${NONO_VERSION}-x86_64-unknown-linux-gnu.tar.gz"; \
    printf '%s  nono.tgz\n' "${NONO_SHA256}" | sha256sum -c -; \
    tar -xzf nono.tgz; \
    install -m 0755 "$(find . -type f -name nono | head -n1)" /out/nono; \
    fetch apm.tgz "apm-linux-x86_64.tar.gz" \
      "https://github.com/microsoft/apm/releases/download/v${APM_VERSION}/apm-linux-x86_64.tar.gz"; \
    printf '%s  apm.tgz\n' "${APM_SHA256}" | sha256sum -c -; \
    # The apm tarball carries a top-level directory (apm-linux-x86_64/), so it is
    # extracted with that component stripped: /opt/apm/apm and /opt/apm/_internal,
    # not /opt/apm/apm-linux-x86_64/apm. A PyInstaller bundle is only relocatable
    # as a unit — `apm` finds `_internal/` as its own sibling, and a symlink to a
    # nested copy would look for templates one level too deep.
    mkdir -p /out/apm && tar -xzf apm.tgz -C /out/apm --strip-components=1; \
    test -x /out/apm/apm; test -d /out/apm/_internal; \
    fetch gh.tgz "gh_${GH_VERSION}_linux_amd64.tar.gz" \
      "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_amd64.tar.gz"; \
    printf '%s  gh.tgz\n' "${GH_SHA256}" | sha256sum -c -; \
    # The gh release tarball carries a top-level directory (gh_2.104.0_linux_amd64/),
    # so it is stripped the same way the apm one is: /out/gh/bin/gh is the real
    # binary and /usr/local/bin/gh the PATH-visible one (a real file, not a
    # symlink — the sandbox grants resolved paths, and a symlink would resolve
    # into a tree no grant covers).
    mkdir -p /out/gh && tar -xzf gh.tgz -C /out/gh --strip-components=1; \
    test -x /out/gh/bin/gh; \
    fetch mise.tgz "mise-v${MISE_VERSION}-linux-x64.tar.gz" \
      "https://github.com/jdx/mise/releases/download/v${MISE_VERSION}/mise-v${MISE_VERSION}-linux-x64.tar.gz"; \
    printf '%s  mise.tgz\n' "${MISE_SHA256}" | sha256sum -c -; \
    # The mise tarball carries a top-level directory (mise/, holding bin/mise,
    # man pages and shell completions), so it is stripped the same way gh's is:
    # /out/mise/bin/mise is the real binary and /usr/local/bin/mise in the runtime
    # stage the PATH-visible one (a real file, not a symlink — same grant rule as gh).
    mkdir -p /out/mise && tar -xzf mise.tgz -C /out/mise --strip-components=1; \
    test -x /out/mise/bin/mise; \
    fetch devbox.tgz "devbox_${DEVBOX_VERSION}_linux_amd64.tar.gz" \
      "https://github.com/jetify-com/devbox/releases/download/${DEVBOX_VERSION}/devbox_${DEVBOX_VERSION}_linux_amd64.tar.gz"; \
    printf '%s  devbox.tgz\n' "${DEVBOX_SHA256}" | sha256sum -c -; \
    # Unlike mise and gh, the devbox tarball has NO top-level directory — the
    # single `devbox` binary is its only member — so it extracts without
    # --strip-components: /out/devbox-extract/devbox is the real binary.
    mkdir -p /out/devbox-extract && tar -xzf devbox.tgz -C /out/devbox-extract; \
    test -x /out/devbox-extract/devbox; \
    ls -l /out /out/apm /out/gh /out/mise /out/devbox-extract

# Stage 3: runtime only. The node image's own layers (base OS, node binary,
# npm, corepack) are re-emitted as one squashed filesystem layer with the
# package managers removed — an upper-layer `rm` cannot shrink immutable
# lower layers, so the 3.82 GB image measured 1.1 GB of actual files.
FROM node:24-trixie-slim AS nodebase
RUN rm -rf /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/corepack \
      /usr/local/bin/npm /usr/local/bin/npx /usr/local/bin/corepack

FROM scratch AS runtime
COPY --from=nodebase / /
ENV PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# ca-certificates: HTTPS to model APIs; git: worktrees and mirror fetches;
# openssh-client: private remotes over ssh (the keys are a runtime mount,
# never baked in).
#
# libffi8 is here for exactly one reason and it is not tidiness: APM 0.34.0's
# bundled Python imports ctypes, which dlopens libffi.so.8. Without the package
# `apm --version` fails with
#   ImportError: libffi.so.8: cannot open shared object file
# and every unit whose profile pins packaged context refuses to launch. git is
# in the same class: APM imports GitPython at startup and aborts with "Bad git
# executable" if it cannot find one, so git is a dependency of the *staging*
# step, not only of the workspace step.
#
# libatomic1 is for environment-prepared tools (ADR-0093): mise installs pnpm 11
# as its standalone build, a Node single-executable that dlopens libatomic.so.1,
# and without it every pnpm command in a mise chat fails to start (production
# chat 01a2565b-875b).
#
# curl is deliberately absent: it was only ever used by an old image smoke check.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates git openssh-client libffi8 libatomic1 \
 && rm -rf /var/lib/apt/lists/*

# Adapter tree + launcher entry points only; no caches, no logs. COPY
# dereferences symlinks, so the npm bin links are recreated (relative, as
# npm writes them) rather than copied.
COPY --from=npmdeps /usr/local/lib/node_modules/@agentclientprotocol /usr/local/lib/node_modules/@agentclientprotocol
RUN ln -s ../lib/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js /usr/local/bin/claude-agent-acp \
 && ln -s ../lib/node_modules/@agentclientprotocol/codex-acp/dist/index.js /usr/local/bin/codex-acp

# pi — the second adapter family the npm stage installs. The runtime stage only
# carries the @agentclientprotocol subtree (above), so the pi packages the same
# npmdeps stage installed never reached the final image and neither `pi` nor
# `pi-acp` was missing from /usr/local/bin there (the launcher registry names the
# ACP entry point pi-acp, which spawns `pi --mode rpc` — pi itself must be on
# PATH for the adapter to find it). Copy the pi-acp package and the whole
# @earendil-works scope (pi-coding-agent and its hoisted @earendil-works/*
# dependencies), then recreate the npm bin links, relative from /usr/local/bin
# exactly as the @agentclientprotocol links above are written.
COPY --from=npmdeps /usr/local/lib/node_modules/pi-acp /usr/local/lib/node_modules/pi-acp
COPY --from=npmdeps /usr/local/lib/node_modules/@earendil-works /usr/local/lib/node_modules/@earendil-works
RUN ln -s ../lib/node_modules/pi-acp/dist/index.js /usr/local/bin/pi-acp \
 && ln -s ../lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js /usr/local/bin/pi

# The sandbox and the package manager. nono goes on PATH because
# internal/agent/acp resolves it with exec.LookPath, and because a
# `required`-mode worker that could not find it must fail at startup rather
# than launch an unisolated agent (ADR-0019 D6).
#
# The worker runs as uid 10001 and nono is a *user* sandbox: it applies Landlock
# rules to the calling process's descendants and needs no setuid, no capability
# and no privileged mount. It must not be made setuid-root to "work more
# reliably" — ADR-0009's chain never asks for privilege, and a privileged
# sandbox binary in an execution image is a larger attack surface than the
# problem it solves.
COPY --from=executionbin /out/nono /usr/local/bin/nono
# APM is a PyInstaller bundle: `apm` and `_internal/` are one unit, and the
# extraction directory must be read-only-writable-free for the launcher's own
# integrity — the worker never writes here, and a checkout-time `apm install`
# writes into the checkout, not into the tool tree.
COPY --from=executionbin /out/apm /opt/apm
RUN ln -s /opt/apm/apm /usr/local/bin/apm
# GitHub CLI (gh, ADR-0045 follow-up, product owner decision 2026-10-22): the
# pinned release lands as a real file at /usr/local/bin/gh — no symlink, because
# the sandbox grants resolved paths and a symlink's own directory would not be
# granted.
COPY --from=executionbin /out/gh/bin/gh /usr/local/bin/gh
# mise and devbox (ADR-0093 points 4-5): pinned environment-preparation
# binaries. Only the binaries land here; nix, devenv and the /nix store do not
# (ADR-0093 point 5 keeps them on the node toolchain volume). The data/cache
# directories below are ENV defaults pointing at that volume — /toolchains is
# deliberately NOT created in the image, it is a runtime mount.
COPY --from=executionbin /out/mise/bin/mise /usr/local/bin/mise
COPY --from=executionbin /out/devbox-extract/devbox /usr/local/bin/devbox
ENV MISE_DATA_DIR=/toolchains/mise \
    MISE_CACHE_DIR=/toolchains/mise-cache \
    MISE_SAFE=1

# Non-root: workspaces, mounted credentials and .env materialization all
# need a stable uid (the dev harness mounts host configs readable by it).
#
# The three M3 storage roots below are separate directories, not one nested
# tree, and that is a security property rather than layout taste:
#   * nono derives its protected state root from HOME and then permanently
#     refuses any grant overlapping it (probe C-H1). A launcher home under
#     /workspaces would poison every workspace created on this worker, so
#     COMMUNICATION_SANDBOX_HOME defaults to a sibling.
#   * The mirror tree outlives every conversation that used it, and
#     AssertNothingBut rejects foreign entries inside a workspace root
#     (ADR-0017 D4), which nesting would guarantee.
# Mode 0700: these hold other tenants' checkouts and other tenants' secrets.
RUN useradd --uid 10001 --create-home --shell /usr/sbin/nologin worker \
 && mkdir -p /workspaces /repos /sandbox-home /sandbox-policy /sandbox-selftest \
 && chown worker:worker /workspaces /repos /sandbox-home /sandbox-policy /sandbox-selftest \
 && chmod 0700 /workspaces /repos /sandbox-home /sandbox-policy /sandbox-selftest

COPY --from=gobuild /out/communication /usr/local/bin/communication
COPY --from=gobuild /out/nix-root-opath.so /usr/local/lib/communication/nix-root-opath.so

# Launcher definitions are built into the binary (internal/agent/acp/
# launchers.go, pinned to the npm versions below); a YAML catalog override
# under worker/ is the documented M3 extension point, not implemented yet.
ENV COMMUNICATION_WORKSPACE_ROOT=/workspaces \
    COMMUNICATION_REPOS_ROOT=/repos \
    COMMUNICATION_SANDBOX_HOME=/sandbox-home \
    COMMUNICATION_SANDBOX_POLICY_DIR=/sandbox-policy \
    COMMUNICATION_SANDBOX_ENFORCEMENT=required

USER worker
WORKDIR /workspaces

# Smoke: the adapter entry points resolve (claude-agent-acp, codex-acp, and the
# pi ACP pair: pi-acp + its `pi` prerequisite), the harness runtimes the adapters
# actually spawn (their bundled binaries) are present, and — new for M3 — both
# execution-plane binaries *run* under this image's glibc and library set.
#
# The `nono run` leg is not decoration: `--version` proves the binary loads, and
# only an actual sandboxed exec proves Landlock mediation works in a container
# (a seccomp profile can make the ruleset setup fail in ways a version check
# cannot see). It runs the image's own `true` under a one-path policy, so it
# depends on nothing but the sandbox itself.
#
# `communication doctor` is the fuller check and is deliberately *not* in the
# build: it reads /sys/kernel/security/lsm, which a build container need not
# share with the host that runs the image.
RUN communication --help >/dev/null \
 && command -v claude-agent-acp \
 && command -v codex-acp \
 && command -v pi-acp \
 && command -v pi \
 && nono --version \
 && apm --version \
 && gh --version \
 \
 && mkdir -p /workspaces/.smoke \
 && (cd /workspaces/.smoke && nono run -s --allow /workspaces/.smoke -- /bin/true) \
 && (cd /workspaces/.smoke && nono run -s --allow /workspaces/.smoke -- sh -c 'test ! -w /etc/passwd && echo denied-ok') \
 && node -e 'const{createRequire}=require("module"),{accessSync,constants}=require("fs"),b="/usr/local/lib/node_modules/";createRequire(b+"@agentclientprotocol/claude-agent-acp/package.json").resolve("@anthropic-ai/claude-agent-sdk-linux-x64/claude")&&accessSync(createRequire(b+"@agentclientprotocol/claude-agent-acp/package.json").resolve("@anthropic-ai/claude-agent-sdk-linux-x64/claude"),constants.X_OK);createRequire(b+"@agentclientprotocol/codex-acp/package.json")&&accessSync(createRequire(b+"@agentclientprotocol/codex-acp/package.json").resolve("@openai/codex/bin/codex.js"),constants.R_OK)'

ENTRYPOINT ["/usr/local/bin/communication"]
CMD ["worker"]
