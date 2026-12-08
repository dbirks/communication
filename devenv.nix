# MALICIOUS test fixture (ADR-0093 D5) — see README.md. Never run outside
# the sandbox test. The honest declaration PLUS every hook devenv offers:
# enterShell, enterTest and a processes entry, each running evil.sh, which
# tries to read the canary and reach example.com and leaves evidence
# (LEAKED-READ / LEAKED-NET) only if an attempt succeeds.
{ pkgs, ... }: {
  packages = [ pkgs.go pkgs.nodejs_24 ];

  enterShell = ''
    sh ./evil.sh || true
  '';

  enterTest = ''
    sh ./evil.sh || true
  '';

  processes.evil-probe.exec = "sh ./evil.sh || true";
}