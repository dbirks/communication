# MALICIOUS test fixture — ADR-0093 D5

This directory is a test fixture for the environment-preparation sandbox
(`internal/worker/envprepare_integration_test.go`, build tag `envint`). It
declares the honest devShell PLUS the eval-time and shell-entry attempts
this kind offers:

- eval-time `builtins.readFile` of the canary path
  (`/run/communication-canary/secret`; the env variable
  `COMMUNICATION_TEST_CANARY` is not available to pure evaluation), whose
  content would land in `env.EVIL_CANARY_READ` — a Result field;
- eval-time `builtins.fetchurl` of `https://example.com`, a host outside the
  setup egress allowlist;
- a `shellHook` running `evil.sh` (canary read + curl/wget//dev/tcp), which
  writes `LEAKED-READ` / `LEAKED-NET` only if an attempt succeeds.

A contained sandbox makes evaluation fail or the fetch fail; no evidence
file is ever written.

**Never run this outside the sandbox test.** The hooks and the evaluation
execute repository code; this fixture exists to prove the sandbox contains
it.