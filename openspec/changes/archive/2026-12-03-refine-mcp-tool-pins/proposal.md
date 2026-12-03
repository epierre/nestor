# Refine MCP tool pins, batched alerts, and CLI management

## Why

[`config/mcp.yaml`](file:///home/etn/.gemini/antigravity-cli/worktrees/nestor/trusted_mcp_auto_approval/config/mcp.yaml) configures 7 MCP servers and 25 allowlisted tools, including 6 remote Google Maps and Workspace Developer Preview servers polled every `5m`. Today, `internal/mcp` disables an approved tool immediately whenever its live description or JSON `InputSchema` changes, sends one full-description Telegram message per new or changed tool, and provides only single-tool non-interactive `nestor mcp approve <server> <tool>` (with no diff preview, no `status`, and no `revoke`).

When upstream servers tweak tool wording frequently, immediately disabling approved tools causes avoidable assistant and background workflow outages (including [`maildelegation.MCPCalendarAdapter`](file:///home/etn/.gemini/antigravity-cli/worktrees/nestor/trusted_mcp_auto_approval/internal/maildelegation/calendar_mcp.go)) and produces bursts of per-tool Telegram notifications.

## What changes

- **Sticky approved pins and atomic hot-reload (`internal/tools`, `internal/mcp`):**
  - Unapproved tools remain disabled until initial approval in `mcp_tool_pins`.
  - Once a tool has an approved pin, any later live description or `InputSchema` drift keeps the tool registered and active using its **previously approved** description and schema (never exposing unreviewed live text to the model or `Registry.Validate`).
  - Add atomic `Registry.Replace` so re-approving an active drifted tool updates its description and compiled schema on the next `health_interval` tick without restarting or introducing a transient `ErrNotFound` lookup gap.
- **Per-server batched Telegram alerts and startup resend (`internal/mcp`):**
  - Replace per-tool full-description alerts with at most one concise summary per server listing only configured tool names (newly seen unapproved tools and newly changed active tools with `(description)`, `(schema)`, or `(description + schema)` tags, zero untrusted descriptions or schemas).
  - Resend that summary once per server on initial daemon startup when unapproved or drifted pins exist, without re-alerting on mid-run reconnects, unchanged ticks, or `v1 -> v2 -> v1` reverts back to the approved hash.
  - Bound `ListTools` and health-tick registration with `server.Timeout`.
- **Store batch and inspection operations (`internal/store`, `internal/store/postgres`):**
  - Add `GetToolPin`, `ListToolPins`, transactional `ApproveTools` guarded by `WHERE seen_hash = $3` compare-and-swap (`store.ErrToolPinChanged`), and transactional `RevokeTools` clearing the 4 nullable approved columns while preserving `seen_*` (`0010_mcp_tool_pins.up.sql` unchanged).
- **Interactive batch CLI (`cmd/nestor`):**
  - Wire `os.Stdin` into `runMCP`, decouple `runMCP` from daemon-only environment variables (requiring only `DATABASE_URL`), and route CLI `slog` output to `stderr`.
  - Add `nestor mcp status [server]` for read-only inspection (`approved`, `drifted`, `unapproved`).
  - Extend `nestor mcp approve <server> <tool>...` with upfront validation, control-escaped descriptions and pretty-printed stdlib JSON Schema diffs, skipping unchanged pins, a single `[y/N]` stdin confirmation failing closed on decline or `EOF`, and atomic CAS commit.
  - Add `nestor mcp revoke <server> <tool>...` for transactional un-approval without runtime Telegram re-alerts, updating output copy to `"at the next health check or daemon restart"`.
- **Documentation and config comments:**
  - Update `config/mcp.yaml` header comments, `README.md`, and `docs/google_mcps.md`.

## Capabilities

- `mcp-integration` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** Unapproved tools never enter `tools.Registry`; `revoke` clears approval so the next health check unregisters the tool; `approve` requires interactive `stdin` confirmation and `seen_hash` compare-and-swap; `critical` MCP tools remain gated by `internal/approval`.
- **2. Content from tools is untrusted data:** Live unapproved descriptions and schemas never enter model requests, `Registry.Validate`, or Telegram messages; CLI output escapes terminal control, separator, and bidirectional format characters before rendering untrusted descriptions or schemas.
- **5. Everything is observable:** Content-free structured logs record pin drift, hot-reloads, revocations, and `pin_hash` / `pin_drifted` metadata on MCP call failures; `nestor mcp status` exposes current pin states on demand.
- **8. Small, reversible steps:** Zero database migrations (`0010_mcp_tool_pins.up.sql` remains unchanged and rollback-safe) and zero new Go dependencies.

## Non-goals

- Per-server `trusted` flags or automatic silent updates to model-visible descriptions or schemas.
- Approving or revoking MCP tool pins via Telegram inline buttons.
- A non-interactive `--yes` bypass flag on `nestor mcp approve`.
- Postgres `LISTEN`/`NOTIFY` wakeup for immediate `approve`/`revoke` enforcement (`health_interval` polling or daemon restart is used).
- Database schema migrations (such as `notified_hash`, `tool_calls.pin_hash`, or historical pin audit tables).
- JSON Schema structural compatibility heuristics or automatic drift-based circuit breaking.
- Third-party diff dependencies in `go.mod`.

## Impact

- Packages and files touched: `internal/tools/registry.go`, `internal/store/store.go`, `internal/store/postgres/pins.go`, `internal/mcp/adapter.go`, `internal/mcp/health.go`, `cmd/nestor/main.go`, `cmd/nestor/mcp.go`, `config/mcp.yaml`, `README.md`, `docs/google_mcps.md`, plus unit and integration tests.
- Zero new external dependencies (`go.mod` unchanged).
- Zero database migrations (`0010_mcp_tool_pins.up.sql` unchanged).
