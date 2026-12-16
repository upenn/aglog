# aglog agent integration — decision record (supersedes the typed-Hermes-plugin draft)

**Status:** DECIDED by the user (2026-11-30) and **implemented**: **MCP is the vehicle** for agent querying and knowledge recording. The earlier typed-Hermes-plugin design below is superseded — MCP gives the same typed, discoverable tools to ANY MCP-capable harness with less glue, and Hermes already speaks MCP.

## Decision

1. `aglog mcp` — a stdio MCP server subcommand (official Go SDK `github.com/modelcontextprotocol/go-sdk/mcp`; typed tools, JSON schemas from struct tags; `mcp.StdioTransport{}`).
2. **No daemon**: the harness spawns `aglog mcp` on demand (stdio), exactly as the macOS app spawns `aglog serve` (FR-18). Server lifecycle is never the user's or the agent's problem.
3. Tools are thin wrappers over the existing domain core (transport layer — no logic): `aglog_query` (hybrid search via the Phase 4b migration, term fallback), `aglog_log`, `aglog_know`, `aglog_session` (start/end).
4. Hermes registration: install as an MCP server (command `aglog mcp`) via the harness's MCP support; verify tools appear + a live query round-trip.
5. Task 19's skill stays (education layer, and for harnesses without MCP); the CLI stays for humans and cron. Three thin transports over one domain core: **CLI / HTTP / MCP**.

## Implementation status

`aglog mcp` is implemented in `internal/mcp.go` as a stdio MCP server. It registers `aglog_query`, `aglog_log`, `aglog_know`, `aglog_session`, `aglog_usage`, `aglog_actor_remint`, `aglog_artifact`, and `aglog_link`. The tools remain thin transport wrappers over the existing domain core, preserving the **CLI / HTTP / MCP** layering.

Harnesses register the server with the command `aglog mcp`; harness-side registration is separate from the server implementation. Task 19's skill remains the education layer for harnesses without MCP, and the CLI remains the interface for humans and cron.

---

## Superseded draft (kept for the record)

The original proposal was a Hermes-only plugin whose Python functions wrapped the CLI subprocess (`aglog_query`/`aglog_log`/`aglog_know`/`aglog_session`, plus a `aglog context --json` backend prerequisite). The user's MCP direction achieves the same typed-tool goals universally: one server, any MCP-capable host, no harness-specific glue to maintain. The `context --json` structured-output prerequisite carries over unchanged (the MCP `aglog_query` tool consumes the same structured hits).
