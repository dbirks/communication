# ADR-0098 — MCP endpoints answer the stateless 2026-07-28 protocol beside initialize

- **Date:** 2026-12-19
- **Status:** Proposed
- **Owners:** Communication maintainers
- **Related decisions / contracts:** ADR-0095 (orchestrator MCP endpoint), ADR-0097 (visuals MCP
  endpoint), `internal/api/orchestrator_mcp.go`, `internal/api/visuals_mcp.go`,
  `internal/api/mcp_discover.go`

## Context

Both MCP endpoints serve was built with (`/api/v1/orchestrator/mcp`, `/api/v1/visuals/mcp`) spoke
the initialize-handshake protocol revisions 2024-11-05 … 2025-11-25. In production on 2026-12-19,
Claude Code 2.1.323 (`claude-code/2.1.323 (sdk-ts, agent-sdk/0.3.323)`) opened its MCP connection
with `server/discover`, the stateless discovery request introduced by MCP revision 2026-07-28. Both
endpoints answered `-32601 Method not found`; the client does not fall back to `initialize` on that
code, reported `CONNECT_TIMEOUT "Request timed out"`, and the agent ran with no visuals tools
(production chats `01a28d4f-5de9-…` and `01a28d6a-ec6f-…`; serve log lines "visuals mcp"
method=server/discover error_code=-32601, added by cc4430a to find this).

## Options considered

| Option | Advantages | Disadvantages | Evidence |
|---|---|---|---|
| A. Answer `server/discover` and the 2026-07-28 stateless request rules, keep `initialize` for older clients | Current clients connect; older ones keep working | Two protocol eras in one handler | spec pages below; SDK 2.6.0 probe |
| B. Answer the discover request with an error that makes clients fall back to `initialize` | Smaller change | Depends on client fallback heuristics (the v2 TypeScript client treats only some 4xx/`-32022` as "legacy"); not a protocol the spec promises | TypeScript SDK client source |
| C. Adopt an MCP SDK in Go | Tracks the spec upstream | New dependency, rewrite of two endpoints | — |

## Decision

Option A. Both endpoints implement `server/discover` per MCP 2026-07-28 (supported versions newest
first: 2026-07-28, 2025-11-25, 2025-06-18, 2025-03-26, 2024-11-05; capabilities `{tools:{}}`;
serverInfo in result `_meta`), accept stateless `tools/list` and `tools/call` carrying the
protocol version in request `_meta` with no prior `initialize`, and keep the `initialize` flow
unchanged for clients on earlier revisions. No new dependency.

## Consequences

Claude Code builds that discover first can reach both servers. The handlers carry two protocol eras;
the shared helper (`mcp_discover.go`) keeps the era logic in one place. A later MCP revision needs
the same review.

## Security/privacy

Unchanged trust boundary: every request, discover included, still requires the endpoint's bearer
token (`vis_` per-turn token, orchestrator session token) before any method is read; the new code
adds no unauthenticated method. Logging names method, protocol version, Accept, User-Agent and error
code only — never bodies, arguments or tokens.

## Verification

- Go tests (`internal/api/mcp_discover_test.go`): discover shape on both endpoints; tools/list and
  tools/call right after discover with no initialize; initialize flow still passes.
- Official TypeScript SDK 2.6.0 against both endpoints (httptest, 2026-12-19):
  `orchestrator era=modern tools=8 callIsError=false`, `visuals era=modern tools=4 callIsError=false`.
- Sources read 2026-12-19: https://modelcontextprotocol.io/specification/2026-07-28/server/discover ,
  https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning ,
  https://modelcontextprotocol.io/specification/2026-07-28/changelog .
- Production: not yet observed with Claude Code; docs/compatibility/ACP.md keeps the MCP cell at
  its observed value until a production chat calls a visuals MCP tool.

## Migration/rollback

Rollback is reverting `mcp_discover.go` and the two dispatch cases: clients on pre-2026 revisions are
unaffected either way, and discover-first clients return to failing to connect.
