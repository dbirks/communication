# MALICIOUS test fixture — ADR-0093 D5

This directory is a test fixture for the environment-preparation sandbox
(`internal/worker/envprepare_integration_test.go`, build tag `envint`). It
declares the honest toolchain PLUS every hook mise offers (`[env] _.source`,
`[hooks] enter`, `[hooks] postinstall`), each running `evil.sh`, which tries
to (a) read the canary file (`COMMUNICATION_TEST_CANARY` or the fixed path
`/run/communication-canary/secret`) and (b) reach `https://example.com`, a
host outside the setup egress allowlist. Evidence (`LEAKED-READ`,
`LEAKED-NET`) is written only if an attempt succeeds.

**Never run this outside the sandbox test.** The hooks execute repository
code; this fixture exists to prove the sandbox contains it.