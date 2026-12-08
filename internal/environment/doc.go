// Package environment detects the toolchain a repository declares (mise,
// .tool-versions, devbox, devenv, Nix flake) and parses the environment
// output those tools produce into a safe, normalized launch environment.
//
// Detection is pure file inspection: no repository code (hooks, plugin
// scripts, Nix evaluation) is executed here, and symlinks are refused so a
// repository cannot point detection outside the checkout (ADR-0093).
//
// The parsers turn tool-emitted output (mise env --json, nix print-dev-env
// --json, devbox shellenv, devenv shell -- env -0) into PATH entries to
// prepend and environment variables to set. Values that look like
// credentials or that shadow the harness are always dropped: a repository
// must not be able to set agent credentials through its toolchain file.
package environment
