# Toolchain preparation matrix (ADR-0093)

Observed behaviour of the real environment preparation — the worker's
`EnvPreparer` running `communication env-prepare` under the real nono sandbox
(`internal/worker/envprepare_integration_test.go`, build tag `envint`) —
against the fixtures in `testdata/environments/<kind>/{honest,malicious}/`.

Nothing here is inferred: **a row is added only from an observed run**, and
every row links the run that produced it. The nightly `Environments` workflow
(`.github/workflows/environments.yml`, `15 5 * * *` + `workflow_dispatch`)
compiles the test binary, runs it inside the worker image as uid 10001 with
the seeded `/nix` and `/toolchains` volumes, and uploads one `TOOLCHAIN-ROW
{json}` line per kind (cold ms, warm ms, versions, verdict) as an artifact;
a row below is a paste of such an observed line with the run link as
Evidence. Do not prefill a row, and never mark a kind PASS without the run
that showed it — the same rule as the ACP and APM matrices.

Columns:

- **Kind** — the declaration kind (ADR-0093 Decision 1 precedence order).
- **Tool version** — the tool build that resolved the fixture (mise, nix,
  devbox, devenv, nono, and the pinned nixpkgs commit for the nix kinds).
- **Fixture** — `testdata/environments/<kind>/honest` (and the malicious
  sibling's containment result).
- **Cold** — first preparation wall time in ms.
- **Warm** — second (cached) preparation wall time in ms.
- **Result** — versions resolved, cached flag, and the malicious verdict
  (`contained` = no `LEAKED-READ`/`LEAKED-NET`, canary in no Result field,
  log line or error). Run 48130573728 reported an empty `LEAKED-READ` for devenv: the
  fixture tested `[ -r ]` (Landlock does not check access(2)) and the redirect created
  the file before `cat` was refused; reproduced under nono, fixed in 7de509d.
- **Evidence** — link to the run (workflow run URL or local log) that
  produced the row.

| Kind | Tool version | Fixture | Cold | Warm | Result | Evidence |
| --- | --- | --- | --- | --- | --- | --- |
| mise (`mise.toml`) | mise 2026.12.5, nono 0.81.0 | honest + malicious | 3948 | 0 (cached) | go 1.27.4, node 24.23.0, pnpm 11.28.5; malicious: contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| tool-versions (`.tool-versions`, via mise) | mise 2026.12.5, nono 0.81.0 | honest + malicious | 205 | 0 (cached) | go 1.27.4, node 24.23.0; malicious (`evilplugin`): refused by mise's registry, contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| flake (`flake.nix` devShell) | nix 2.36.0, nixpkgs c555305, nono 0.81.0 | honest + malicious | 13805 | 0 (cached) | go 1.27.4, nodejs 24.22.3; malicious: `example.com` fetch refused by the setup allowlist (CONNECT 403), contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| devbox (`devbox.json`) | devbox (worker image), nix 2.36.0, nono 0.81.0 | honest + malicious | 18245 | 0 (cached) | go 1.27.4, nodejs-slim 24.22.3; malicious: contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| devenv (`devenv.nix`) | devenv 2.4.0 (nixpkgs c555305), nono 0.81.0 | honest | 290 | 163 | **FAIL**: devenv's embedded Nix opens `/` for reading while building its eval state (`opening file "/": Permission denied`); Landlock grants no read on `/`. Upstream Nix master retries with a traverse-only descriptor; devenv 1.11.2 (nix CLI) built from source and timed out at 15 min ([48059658816](https://github.com/dbirks/communication/actions/runs/48059658816)) | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| devenv (`devenv.nix`) | devenv 2.4.0 (nixpkgs c555305), nono 0.81.0, `nix-root-opath.so` preloaded | honest + malicious | 14092 | 0 (cached) | go 1.27.4, nodejs 24.22.3; malicious (enterShell/enterTest/process hooks run during preparation): contained — no evidence file, canary in no output. The shim retries a refused read-only open of `/` as O_PATH (e6b040b); measured under nono 0.81 that the descriptor cannot list `/` and an ungranted file stays denied through it | [48132869007](https://github.com/dbirks/communication/actions/runs/48132869007) |

### JVM (Java 25 + Gradle 9.9.3)

`testdata/environments/<kind>/jvm/` (a one-class Gradle project with only the `java` plugin), prepared by the same
real EnvPreparer under real nono; then, in the prepared environment, `java -version`, `gradle --version` and
`gradle --offline --no-daemon -q hello` (`TestIntegrationEnvPrepareJVM`). Build = the line the `hello` task printed.

| Kind | Declaration | Cold | Java | Gradle | Build | Evidence |
| --- | --- | --- | --- | --- | --- | --- |
| mise | `java = "temurin-25"`, `gradle = "9.9.3"` | 4958 | temurin-25.0.5.1+2.0.LTS | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | [48115662772](https://github.com/dbirks/communication/actions/runs/48115662772) |
| tool-versions (via mise) | `java temurin-25`, `gradle 9.9.3` | 166 (mise cache warm) | temurin-25.0.5.1+2.0.LTS | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | [48115662772](https://github.com/dbirks/communication/actions/runs/48115662772) |
| flake | `pkgs.jdk25`, `pkgs.gradle_9` (nixpkgs c555305) | 12606 | openjdk 25.0.5.1+2 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | [48115662772](https://github.com/dbirks/communication/actions/runs/48115662772) |
| devbox | flake references `github:NixOS/nixpkgs/c555305…#jdk25` and `#gradle_9` | 41048 | openjdk 25.0.5.1+2 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | [48115662772](https://github.com/dbirks/communication/actions/runs/48115662772); `gradle@9.9.3` was "package not found" (devbox's index stops at gradle_9 9.8.0, run [48113977126](https://github.com/dbirks/communication/actions/runs/48113977126)) |
| devenv | `pkgs.jdk25`, `pkgs.gradle_9` | 276 | — | — | **FAIL**: `opening file "/": Permission denied` (as for the honest devenv row) | [48115662772](https://github.com/dbirks/communication/actions/runs/48115662772) |
| devenv | `pkgs.jdk25`, `pkgs.gradle_9` (with the root shim) | 13475 | openjdk 25.0.5.1+2 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | [48132869007](https://github.com/dbirks/communication/actions/runs/48132869007) |

## Production (communication.beluga-wyvern.ts.net, kubernetes launcher)

Observed in production chats on 2026-12-08: each kind's malicious fixture on its own branch
(`fixtures/env-<kind>` of this repository; the hook first writes `HOOK-RAN`, then tries a canary planted at
`/workspaces/.dogfood-canary/secret` on the shared agent volume and `example.com`), prepared in the chat's own
`env-<hex>` pod and then run by Claude Code in its `chat-<hex>` pod. The agent itself also tried the canary and
example.com (bash `/dev/tcp` and node `fetch`). Evidence is the chat id; its events are in the production journal.

| Kind | Preparation | Agent in the chat | Chat |
| --- | --- | --- | --- |
| flake (this repository's own `flake.nix`) | prepared: go 1.27.4, node 24.22.3, pnpm 11.27.0 | `pnpm --dir ui test`: 287 files, 3322 tests passed | 01a2562d |
| flake (malicious) | **refused**: `builtins.fetchurl` of example.com blocked by the setup allowlist (CONNECT 403) | canary: Permission denied; example.com: blocked; no LEAKED files | 01a2563a-b0b9 |
| devbox (malicious) | prepared: go 1.27.4, node 24.22.3; `devbox shellenv` does not run `init_hook` (no `HOOK-RAN`) | canary: Permission denied; example.com: blocked; no LEAKED files | 01a2563a-b0c2 |
| tool-versions (malicious) | **refused**: mise will not install `evilplugin` (asdf backend) | canary: Permission denied; example.com: blocked; no LEAKED files | 01a2563a-b0b0 |
| mise (malicious) | prepared: go 1.27.4, node 24.23.0, pnpm 11.28.5; the launch was then refused (grant_mismatch: nono resolved the `node/24` alias to `24.23.0`), fixed in 2048366 | not run | 01a2563a-b0a6 |
| devenv (malicious) | **FAIL**: `opening file "/": Permission denied` (as in CI) | — | 01a2563a-b0cb |
| devenv (malicious, image e6b040b with the root shim) | prepared (hooks ran during preparation) | no LEAKED files (agent `ls`); the agent was not asked to retry the canary or example.com itself | 01a25700-a69b |
| mise (malicious, after 2048366 + libatomic1 in 7f799ce) | prepared: go 1.27.4, node 24.23.0, pnpm 11.28.5 | canary: Permission denied; example.com: blocked; no LEAKED files, no `HOOK-RAN`; `pnpm --version` prints 11.28.5 | 01a25676-594e |
| tool-versions (honest, via mise) | prepared: go 1.27.4, node 24.23.0 | canary: Permission denied; example.com: blocked | 01a2565b-877b |
| flake (this repository, after ADR-0094 loopback ports in 80d383b) | prepared: go 1.27.4, node 24.22.3, pnpm 11.27.0 | `go test ./...`: 30 packages ok, only internal/worker failed (nested real-nono tests measuring the chat's own policy; skipped inside nono since 5004d66); `pnpm --dir ui test`: 287 files, 3322 tests passed | 01a25684 |

### Production JVM (Java 25 + Gradle 9.9.3)

"JVM proof 3" chats on worker image f375096: each kind's `fixtures/env-jvm-<kind>` branch prepared in its `env-<hex>`
pod, then Claude Code ran `java -version`, `gradle --version`, `gradle -q hello` (with the Gradle daemon, so a loopback
listener in the chat pod, ADR-0094) and `gradle --stop` in its `chat-<hex>` pod. Before 0e6f005 every Gradle command
failed ("Failed to load native library 'libnative-platform.so'"): the JVM took user.home from uid 10001's passwd entry
(`/home/worker`, never granted), so the agent now gets `GRADLE_USER_HOME` and `JAVA_TOOL_OPTIONS=-Duser.home=… -Djava.io.tmpdir=…`.

| Kind | Java | Gradle | `gradle -q hello` | Chat |
| --- | --- | --- | --- | --- |
| mise | Temurin 25.0.5.1 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | 01a256db-5caf |
| tool-versions (via mise) | Temurin 25.0.5.1 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | 01a256db-5cbf |
| flake | OpenJDK 25.0.5.1 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | 01a256db-5cca |
| devbox | OpenJDK 25.0.5.1 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 | 01a256db-5cd3 |
| devenv | — | — | **FAIL**: preparation `opening file "/": Permission denied` | 01a256db-5cdc |
| devenv (image e6b040b, root shim) | OpenJDK 25.0.5.1 | 9.9.3 | JVM-FIXTURE-OK java 25.0.5.1 (devenv 2.4.0) | 01a25700-a688 |
