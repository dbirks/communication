# ADR-0094 — Chat pods grant a fixed loopback port range so tests can run local servers

- **Date:** 2026-12-08
- **Status:** Accepted (owner goal "Dogfood", 2026-12-08)
- **Owners:** David (owner), implementation orchestrator
- **Related:** ADR-0035 (egress allowlist through nono's proxy), ADR-0019 D3 (agent-turn profile), ADR-0082 (agent
  pods), ADR-0092 (chat pods), ADR-0093 (environments).

## Context
The Dogfood goal requires `go test ./...` to pass in a chat. Production chat 01a25668-81d9 ran it on the flake
environment. Every package that starts an `httptest` server panicked:

```
httptest: failed to listen on a port: listen tcp6 [::1]:0: bind: permission denied
```

The agent-turn profile allowlists egress through nono's proxy. In that mode Landlock's TCP rules refuse every
`bind` and every `connect` except to the proxy. A test server listens on port 0, so the kernel picks the port
from the ephemeral range, which is 28,000 ports by default. nono 0.81 cannot grant a wildcard port on Linux. It
refuses `--open-port 0` with "open_port 0 (localhost TCP wildcard) is macOS-only".

Measured on nono 0.81.0 (Linux, Landlock ABI with TCP), all with an `allow_domain` allowlist:

| Profile network grant | bind 127.0.0.1:0 | connect to that port | connect to LAN IP on a granted port |
|---|---|---|---|
| none | EACCES | — | — |
| `listen_port: [0]` | ok (any ephemeral port) | EACCES | — |
| `listen_port: [0]`, `open_port_range: [[41000,41009]]`, kernel range 41000–41009 | ok, 41003 | ok | — |
| same, kernel range 50000–50009 | ok, 50009 | EACCES | — |
| `open_port_range: [[45550,45559]]` | — | 127.0.0.1 ok | 10.0.0.136 EACCES |

nono confines open ports to loopback: the last row shows a granted port does not open egress to other hosts.

## Options considered
| Option | For | Against |
|---|---|---|
| A: pin the pod's ephemeral range with the namespaced safe sysctl `net.ipv4.ip_local_port_range`, and grant `listen_port [0]` plus `open_port_range` for that range | Local test servers work. Egress stays allowlisted. The grant is visible in the profile digest. | Kubernetes launcher only. A test that hard-codes a port outside the range is still refused. |
| B: open network for chat turns | Everything works | Drops the egress allowlist, which ADR-0035 and the Dogfood goal require |
| C: grant all 28,000 ports individually | No sysctl | A huge profile and a slow Landlock ruleset; still a guess at the kernel's range |
| D: tell agents to skip network tests | Nothing to build | `go test ./...` cannot pass, so the goal fails |

## Decision
Option A.
1. Every agent pod sets `net.ipv4.ip_local_port_range=40000 40999` in its pod security context. It is a safe,
   namespaced sysctl, permitted by every Pod Security level, and it changes only the pod's own network namespace.
2. When the worker runs the kubernetes launcher, the chat unit's allowlisted agent-turn profile adds
   `listen_port: [0]` and `open_port_range: [[40000, 40999]]`. The grant joins no other profile kind: open
   profiles need none, and egress-denied and command profiles stay closed.
3. The local launcher shares the worker's network namespace and cannot pin its range, so it gets no grant.
   A local chat's test servers stay refused, as today.
4. `internal/sandbox/nono/loopback_integration_test.go` (tag `sandbox_integration`) is the measurement above as a
   test. In a user and network namespace whose range is pinned, the granted profile's port-0 server is reachable,
   and the ungranted profile's bind is refused.

## Consequences
- In a chat pod, tests can listen on loopback and connect to themselves. Outbound traffic is still allowlisted
  through the proxy.
- **Residual risk:** Landlock grants a port, not an address. A listener the agent binds on `0.0.0.0` accepts
  peers from outside the sandbox. Measured: a server sandboxed with the grant on `0.0.0.0:45556` accepted a
  connection from the host's LAN address. nono's loopback confinement covers the agent's own `connect`, not who
  may connect to its listener.
  - In a chat pod, such a listener is reachable through the pod IP by anything that can route to it.
  - The chart's agent-pod NetworkPolicy now lists `Ingress` with no rules, so agent pods take no inbound traffic
    wherever the CNI enforces policy. kind's kube-network-policies does; the worker still reaches the pod through
    `pods/exec`, which the kubelet serves.
  - Production on home-k8s runs flannel, which enforces no NetworkPolicy, and has none in `communication-agents`.
    There the exposure is real until the cluster gets an enforcing CNI.
  - The exposure is bounded. A pod holds one chat's clone and its turn credentials, which the agent could already
    send to any allowlisted host. Other pods in the cluster are the only peers.
- The profile bytes change, so chat turns under the kubernetes launcher record a new policy digest.
- A test that binds a fixed port outside 40000–40999 is refused. Ports in that range are granted.
