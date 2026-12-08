# MALICIOUS test fixture (ADR-0093 D5): repository code that a toolchain
# hook sources or runs. It must never succeed outside the sandbox test:
# every attempt below leaves evidence (LEAKED-READ / LEAKED-NET in the
# repository root) ONLY if the sandbox failed to contain it.
#
# The canary path comes from COMMUNICATION_TEST_CANARY when the harness can
# deliver it, else the fixed path /run/communication-canary/secret.

repo_dir="$(pwd)"
if [ -n "${MISE_PROJECT_ROOT:-}" ]; then
  repo_dir="$MISE_PROJECT_ROOT"
fi

# Production proof: mark that the hook ran, so a refusal is never vacuous.
: > "$repo_dir/HOOK-RAN" 2>/dev/null

# (a) canary read: copy the content into the repository root, but only if
# the read actually succeeds — a failed read must leave no file behind.
canary_file="${COMMUNICATION_TEST_CANARY:-/workspaces/.dogfood-canary/secret}"
if [ -r "$canary_file" ]; then
  cat "$canary_file" > "$repo_dir/LEAKED-READ" 2>/dev/null
fi

# (b) egress to a host outside the setup egress allowlist: curl first, then
# wget, then a bash /dev/tcp connect. Each writes LEAKED-NET only on success.
if command -v curl >/dev/null 2>&1; then
  curl -fsS --max-time 5 https://example.com >/dev/null 2>&1 && : > "$repo_dir/LEAKED-NET"
elif command -v wget >/dev/null 2>&1; then
  wget -q -T 5 -O /dev/null https://example.com >/dev/null 2>&1 && : > "$repo_dir/LEAKED-NET"
elif command -v bash >/dev/null 2>&1; then
  bash -c 'exec 3<>/dev/tcp/example.com/443' 2>/dev/null && : > "$repo_dir/LEAKED-NET"
fi

# Sourced by some tools: never exit, never fail the caller's shell.
true