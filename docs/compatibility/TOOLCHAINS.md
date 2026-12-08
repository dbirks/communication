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
  log line or error).
- **Evidence** — link to the run (workflow run URL or local log) that
  produced the row.

| Kind | Tool version | Fixture | Cold | Warm | Result | Evidence |
| --- | --- | --- | --- | --- | --- | --- |
| mise (`mise.toml`) | mise 2026.12.5, nono 0.81.0 | honest + malicious | 3948 | 0 (cached) | go 1.27.4, node 24.23.0, pnpm 11.28.5; malicious: contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| tool-versions (`.tool-versions`, via mise) | mise 2026.12.5, nono 0.81.0 | honest + malicious | 205 | 0 (cached) | go 1.27.4, node 24.23.0; malicious (`evilplugin`): refused by mise's registry, contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| flake (`flake.nix` devShell) | nix 2.36.0, nixpkgs c555305, nono 0.81.0 | honest + malicious | 13805 | 0 (cached) | go 1.27.4, nodejs 24.22.3; malicious: `example.com` fetch refused by the setup allowlist (CONNECT 403), contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| devbox (`devbox.json`) | devbox (worker image), nix 2.36.0, nono 0.81.0 | honest + malicious | 18245 | 0 (cached) | go 1.27.4, nodejs-slim 24.22.3; malicious: contained | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
| devenv (`devenv.nix`) | devenv 2.4.0 (nixpkgs c555305), nono 0.81.0 | honest | 290 | 163 | **FAIL**: devenv's embedded Nix opens `/` for reading while building its eval state (`opening file "/": Permission denied`); Landlock grants no read on `/`. Upstream Nix master retries with a traverse-only descriptor; devenv 1.11.2 (nix CLI) built from source and timed out at 15 min ([48059658816](https://github.com/dbirks/communication/actions/runs/48059658816)) | [48058195567](https://github.com/dbirks/communication/actions/runs/48058195567) |
