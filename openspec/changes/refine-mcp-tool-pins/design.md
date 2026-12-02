# Design: Refine MCP tool pins, batched alerts, and CLI management

## Overview

This change shifts MCP pin management from disabling approved tools on any upstream change to retaining the last approved pin in `tools.Registry` while alerting the host administrator once per server with tool names only and providing an interactive diff-based CLI (`approve`, `revoke`, and `status`).

## Atomic in-place updates (`internal/tools/registry.go`)

Add `Replace(t Tool) error` on `*tools.Registry`:

```go
func (r *Registry) Replace(t Tool) error
```

- Reject empty `t.Name()`.
- Compile `t.Schema()` into `*jsonschema.Schema` using the existing compiler logic before modifying registry maps.
- Acquire `r.mu.Lock()`. Return `ErrNotFound` if `r.tools[name]` is not currently registered (so `Replace` cannot register a new tool or overwrite an unregistered name).
- Replace `r.tools[name] = t` and `r.schemas[name] = sch` in place, leaving `r.order` unchanged.
- Concurrent callers (`Lookup`, `ToolsFor`, `Validate`, `Gate.run`, and `MCPCalendarAdapter`) never observe an `ErrNotFound` gap while an active tool's pin is hot-reloaded.

## Pin lifecycle, hot-reload, and batched alerts (`internal/mcp/adapter.go`, `internal/mcp/health.go`)

### Supervisor tracking & hot-reload

- Replace `Supervisor`'s slice of active tool names (`[]string`) with a `map[string]registeredPin` mapping `<server>__<tool>` to `{hash string, drifted bool}` (returned/accepted by `Registrar.register`).
- On each `register` pass:
  - If `fullName` is not in `current`: register with `r.Registry.Register(adapted)` (preserving `TestNameClashWithBuiltin`, which refuses to overwrite an existing built-in tool).
  - If `fullName` is in `current`:
    - When `existing.hash != pin.Hash` or `existing.drifted != drifted`: call `r.Registry.Replace(adapted)` so the model and `Registry.Validate` receive the updated description/schema immediately without a restart. Log `slog.InfoContext` `"mcp tool pin updated"` (with `server`, `tool`, `old_hash`, `new_hash`) whenever `existing.hash != pin.Hash`.
    - Otherwise keep the existing registration untouched.
  - Tools present in `current` and absent from `next` (for example, revoked tools) are removed via `r.Registry.Unregister` and logged via `slog.WarnContext` `"mcp tools disabled"` with `server` and `tools`.

### Bounded RPCs, deterministic order, and revert handling

- `Supervisor.serve` applies `context.WithTimeout(ctx, timeout)` (using `server.Timeout`, default `10s`) to each `register` call so `Session.ListTools` cannot stall pin refreshes or revocations on a hung HTTP stream.
- `Registrar.register` iterates `server.Tools` in sorted tool-name order.
- Before calling `Pins.RecordToolSeen` on any tool, `register` verifies every allowlisted tool is present in `byName` and marshals its `InputSchema`. That prevents a later missing tool from returning early after earlier tools have already consumed `NewlySeen` in Postgres.
- Any alert items collected before an unexpected `RecordToolSeen` or `Register` error are flushed via `defer` so already-committed `NewlySeen` state is not silently dropped.
- If a tool drifts (`v1 -> v2`) and later reverts to the approved version (`v2 -> v1`, where `state.NewlySeen && pin != nil && pin.Hash == live.Hash`), log `slog.InfoContext` `"mcp tool matches approved pin again"` and omit it from the Telegram change alert.

### Initial startup summary resend & batched Telegram message

- `Supervisor.Run` maintains `startup := true` until the first `serve` pass completes `register` without error, then clears `startup = false` across subsequent health ticks and mid-run reconnects.
- A tool is added to the server's notification batch when:
  - `pin == nil && (startup || state.NewlySeen)` -> `newTools` (awaiting initial approval, disabled).
  - `pin != nil && pin.Hash != live.Hash && (startup || state.NewlySeen)` -> `changedTools` (still active on previous pin), classified by comparing description and canonicalized schema as `(description)`, `(schema)`, or `(description + schema)`.
- When `newTools` or `changedTools` is non-empty, `register` sends at most one plain-text summary via `Registrar.Alerts` (and logs the summary metadata when `Alerts == nil` or on `AlertAdmin` error). The summary contains only reviewed `<server>` and `<tool>` names—never live descriptions or schemas:

```text
MCP server <server>:
- Awaiting approval (disabled): tool_a, tool_b
- Changed (active using previous pin): tool_c (description), tool_d (schema)

Inspect: nestor mcp status <server>
Review & approve: nestor mcp approve <server> tool_a tool_b tool_c tool_d
Disable changed: nestor mcp revoke <server> tool_c tool_d
```

- Sections with zero tools and the `Disable changed` line when `changedTools` is empty are omitted. If a large server's summary approaches Telegram's `4096` UTF-16 code-unit limit, split cleanly on line boundaries below `3800` UTF-16 units.

### Execution provenance logging

- `adapterTool` stores `pinHash string` and `drifted bool`. When `Execute` encounters an RPC error, timeout, or `IsError` result, structured `slog` warning/error fields include content-free `"server"`, `"tool"`, `"pin_hash"`, and `"pin_drifted"`.

## Store & PostgreSQL persistence (`internal/store/store.go`, `internal/store/postgres/pins.go`)

No SQL migrations are added; [`0010_mcp_tool_pins.up.sql`](file:///home/etn/.gemini/antigravity-cli/worktrees/nestor/trusted_mcp_auto_approval/internal/store/postgres/migrations/0010_mcp_tool_pins.up.sql) already enforces nullable approved columns alongside `NOT NULL` `seen_*` columns.

- In `internal/store/store.go`:
  - Add `ErrToolPinChanged = errors.New("tool pin changed while awaiting confirmation")`.
  - Add `ToolPinApproval` (`Tool string`, `ExpectedSeenHash string`).
- In `internal/store/postgres/pins.go`:
  - `GetToolPin(ctx, server, tool string) (store.ToolPinState, error)`: reads one row; returns `store.ErrToolPinNotFound` when absent.
  - `ListToolPins(ctx, server string) ([]store.ToolPinState, error)`: returns all rows (filtered when `server != ""`) ordered by `server ASC, tool ASC`.
  - `ApproveTools(ctx, server string, approvals []store.ToolPinApproval) ([]store.ToolPin, error)`: in a single transaction, checks row existence (`ErrToolPinNotFound` if absent) and updates `WHERE server = $1 AND tool = $2 AND seen_hash = $3`. If `seen_hash` no longer matches `ExpectedSeenHash`, rolls back and returns `ErrToolPinChanged`.
  - `RevokeTools(ctx, server string, tools []string) ([]bool, error)`: in a single transaction, locks/checks every `(server, tool)` row (`ErrToolPinNotFound` if any is missing), records whether each row currently had `hash IS NOT NULL`, and sets `description = NULL, schema_json = NULL, hash = NULL, approved_at = NULL` while leaving `seen_*` intact.

## CLI (`cmd/nestor/main.go`, `cmd/nestor/mcp.go`)

- In `cmd/nestor/main.go`:
  - Pass `os.Stdin` to `runMCP`.
  - Route `slog.SetDefault` to `os.Stderr` when running `nestor mcp` so JSON log lines do not corrupt interactive diff/prompt output on `stdout`.
- In `cmd/nestor/mcp.go`:
  - `runMCP` reads `DATABASE_URL` directly from `getenv("DATABASE_URL")` (mirroring `cmd/nestor/db.go`) so operators can run CLI pin management without setting `TELEGRAM_BOT_TOKEN` or `LLM_API_KEY`.
  - Subcommands:
    - `nestor mcp status [server]`: lists pins grouped or prefixed by `<server>__<tool>` with state (`approved`, `drifted (serving old pin)`, `unapproved (disabled)`), truncated hashes, and timestamps.
    - `nestor mcp approve <server> <tool>...`:
      1. Deduplicate `<tool>...` preserving argument order; reject empty tool lists with usage error.
      2. Fetch `GetToolPin` for every requested tool before printing or prompting (`ErrToolPinNotFound` fails cleanly with zero DB writes).
      3. Filter out tools already up to date (`Approved != nil && Approved.Hash == Seen.Hash`), printing `<server>__<tool>: already approved (unchanged)`. If nothing remains pending, exit `0` without prompting.
      4. For each pending new or drifted tool, escape control/separator/format runes (`Cc` except `\n`/`\t`, `Zl`, `Zp`, `Cf` as `\uXXXX`) in description and pretty-printed schema JSON (`json.Unmarshal` + `json.MarshalIndent(..., "", "  ")`). Render initial definition for new tools or bounded stdlib LCS line diffs (trimming common prefix/suffix lines; falling back to old/new blocks when `len(a)*len(b) > 250000`) for changed tools, with `(unchanged)` markers where identical.
      5. Prompt once on `stdout`: `Approve <N> tool(s) on <server>? [y/N]: `. Read one line from `stdin`:
         - `io.EOF` (e.g., non-interactive `docker compose exec -T` without piped input): return an actionable error advising interactive `-it` with zero DB writes.
         - Anything other than `y` or `yes` (case-insensitive): print `Approval cancelled.` and, if any tool in the batch was drifted, print an explicit warning that those tools remain active on their previous pin until `nestor mcp revoke <server> <changed_tools...>` is run; exit `0` with zero DB writes.
         - `y`/`yes`: call `ApproveTools` with each tool's reviewed `Seen.Hash`; print approved tools and `"Changes take effect at the next health check or daemon restart."`
    - `nestor mcp revoke <server> <tool>...`:
      1. Deduplicate `<tool>...`, run transactional `RevokeTools`.
      2. Print `revoked <server>__<tool>` or `<server>__<tool> already unapproved` per tool, plus `"Changes take effect at the next health check or daemon restart."`

## Dependencies

- None (uses Go standard library `encoding/json`, `bufio`, `strings`, `slices`, `unicode`, `unicode/utf16`, and existing `pgx/v5` and MCP Go SDK dependencies).

## Failure modes

- **MCP server down or stalled `ListTools`:** Existing `Supervisor` backoff removes the unreachable server's tools without touching built-ins or other servers. Applying `server.Timeout` to `register` prevents stalled pagination from blocking other ticks or revocations.
- **Database down:** `Supervisor` logs the pin error and tears down/retries that server cleanly without registering unverified tools; CLI subcommands fail with a store error and make no partial mutations.
- **Telegram down or rate-limited:** Single-attempt `AlertAdmin` failure is logged with server/tool summary metadata without halting tool registration. Because `seen_hash` is already persisted, runtime missed alerts are accepted and recovered automatically by the one-time initial startup summary on next daemon boot and remain visible at any time via `nestor mcp status`.
- **Concurrent upstream mutation during CLI `stdin` prompt:** `ApproveTools` checks `WHERE seen_hash = $3` for every tool in the batch transaction, rolling back with `ErrToolPinChanged` so unreviewed definitions are never approved.
- **Non-interactive `stdin` (`EOF`):** `nestor mcp approve` fails closed with an error without mutating `mcp_tool_pins`.
- **Breaking upstream `InputSchema` drift:** While active on its old pin, `Registry.Validate` enforces the pinned schema and live `CallTool` rejections fail as tool errors with `pin_hash` and `pin_drifted` logged until the operator runs `approve` or `revoke`.
- **Revoked tool left in `config/mcp.yaml` across daemon restart:** With zero schema migrations (`hash IS NULL`), the tool stays silent on runtime ticks and mid-run reconnects, and appears once under `Awaiting approval (disabled)` on a full daemon restart until removed from `config/mcp.yaml` or approved.
