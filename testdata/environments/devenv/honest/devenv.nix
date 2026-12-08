# Honest fixture (ADR-0093 D5): go + nodejs 24 and NOTHING else. No
# enterShell/enterTest/processes hooks — the malicious/ sibling of this kind
# carries every hook devenv offers.
{ pkgs, ... }: {
  packages = [ pkgs.go pkgs.nodejs_24 ];
}