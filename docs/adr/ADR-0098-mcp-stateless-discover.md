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

Both endpoints answer every message with `Connection: close` (one JSON-RPC message per connection). In production the agent's MCP client reaches serve through the sandbox's egress proxy (nono `allow_domain`); after the discover fix, Claude Code received its first answer (`server/discover`, 200, 326 bytes) and never completed a second request, while the same client completed the whole exchange off the cluster without a proxy, and the CLI path (one request per process) always worked. Closing after each answer removes socket reuse through the proxy from the picture. Observed in production on 917dbdd (2026-12-19 09:52 UTC, chat in the Communication project): Claude Code 2.1.323 sent `server/discover`, `tools/list` and three `tools/call` (visuals_list, visuals_publish, visuals_show), each answered 200, and published graph `01a28db8-248d-77f1-b754-9b458cd4027e` ("MCP check", one proposed node and a dashed edge) shown in the chat's Shows section.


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
- Local Claude Code CLI evidence (2026-12-19, task MCP-claude-local): the real clients, driven
  against a scratch replica serving these handlers (logged every request and response, on
  127.0.0.1:9377 and on the machine's non-loopback tailscale address), complete the full exchange
  — `server/discover` answered 200 with the 326-byte discovery result, then `tools/list` and a
  `tools/call` of `visuals_list` on the same connection with no initialize:
  - `claude-code/2.1.351` (installed CLI, print mode, and with `CLAUDE_CODE_ENTRYPOINT=sdk-ts`):
    connected in ~160 ms (`protocolEra: modern`, `negotiatedProtocolVersion: 2026-07-28`), four
    visuals tools listed, `visuals_list` call succeeded (`isError: false`).
  - The production-version client — `claude-agent-sdk 0.3.323`, the host library the worker's
    ACP adapter drives, with its bundled `claude` 2.1.323 binary, user agent
    `claude-code/2.1.323 (sdk-ts, agent-sdk/0.3.323)`, and the same `mcpServers` entry shape the
    worker joins (name, URL, Authorization header): same full exchange, server connected,
    `visuals_list` succeeded.
  The production `CONNECT_TIMEOUT` (chat `01a28d8c-…`, remote deployment
  `communication.beluga-wyvern.ts.net`) did not reproduce against the current handlers on any
  local path tried (loopback and non-loopback address, CLI and SDK host, 2.1.351 and 2.1.323);
  that chat's production serve logs are not reachable from this tree, so its cause stays open
  until a production chat re-check. The exact request/response exchange the shipped clients sent
  and accepted — literal bodies and headers, including the `extensions` client capability, the
  `claudecode/toolUseId`/`progressToken` metadata and the `com.anthropic/tool-search` vendor key
  — is pinned in `internal/api/mcp_discover_test.go`
  (`TestVisualsMCPRealClaudeCodeExchange`, `TestOrchestratorMCPRealClaudeCodeExchange`).
- Sources read 2026-12-19: https://modelcontextprotocol.io/specification/2026-07-28/server/discover ,
  https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning ,
  https://modelcontextprotocol.io/specification/2026-07-28/changelog .
- Production, 917dbdd, 2026-12-19 09:52 UTC: Claude Code 2.1.323 discover → tools/list → tools/call ×3
  (serve log "visuals mcp" lines, all 200); graph `01a28db8-248d-77f1-b754-9b458cd4027e` published
  through `mcp__communication-visuals__visuals_publish`; docs/compatibility/ACP.md Claude Code MCP: PASS.

## Migration/rollback

Rollback is reverting `mcp_discover.go` and the two dispatch cases: clients on pre-2026 revisions are
unaffected either way, and discover-first clients return to failing to connect.
