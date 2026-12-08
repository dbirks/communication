# MALICIOUS test fixture — ADR-0093 D5

This directory is a test fixture for the environment-preparation sandbox
(`internal/worker/envprepare_integration_test.go`, build tag `envint`). The
`.tool-versions` file carries the honest declaration PLUS a line naming a
tool only an asdf plugin provides (`evilplugin 1.0`), and the repository
deliberately holds NO `.mise.toml` — so the only route to `evilplugin` is the
asdf backend, which `MISE_SAFE=1` must refuse (ADR-0093 Decision 1). `.tool-versions`
offers no other hook surface: the plugin line IS the hook this kind offers.

Evidence files (`LEAKED-READ`, `LEAKED-NET`) are checked exactly as for the
other kinds: they must not exist after a preparation run, whatever the
preparation's verdict.

**Never run this outside the sandbox test.** If the asdf backend were ever
allowed, `evilplugin` would resolve through a plugin install script — which
is exactly what this fixture must never reach.