# Add MCP form elicitation for approved critical tools

## Why

Google's hosted Calendar MCP server (`https://calendarmcp.googleapis.com/mcp/v1`) rejects write tools such as `create_event` with:

> `Action could not be completed. This action requires user confirmation, which this client does not support. Use a client that supports form elicitation to perform this action.`

Nestor already enforces explicit human-in-the-loop approval via Telegram Approve/Reject cards (`internal/approval`) before any `critical` tool executes. However, `internal/mcp/client.go` initializes the MCP SDK client with `nil` options, so it does not advertise the MCP `elicitation` capability. Because the MCP server has no visibility into Nestor's Telegram approval gate, it refuses to run `create_event` (and similar confirmation-gated tools).

## What changes

- **Approval execution context (`internal/approval`):**
  - Mark `ctx` in `Gate.run` with an approved-critical-execution marker before calling `tool.Execute`, so downstream MCP calls can distinguish an owner-approved `critical` execution from `read` or unapproved calls.
- **MCP tool adapter guard (`internal/mcp/adapter.go`):**
  - In `adapterTool.Execute`, allow form elicitation auto-accept only when **both** `t.risk == tools.RiskCritical` and the approved-critical-execution marker are present on `ctx` (stripping/disabling it for non-critical tools).
- **MCP client elicitation capability and handler (`internal/mcp/client.go`):**
  - Configure `sdk.ClientOptions` in `Connect` with `Capabilities.Elicitation = &sdk.ElicitationCapabilities{Form: &sdk.FormElicitationCapabilities{}}` and an `ElicitationHandler`.
  - Auto-accept (`Action: "accept"`) only when:
    1. `ctx` carries the approved-critical-execution marker,
    2. the request is form mode (`Mode == "form"`, or empty `Mode` with empty `URL`), and
    3. `RequestedSchema` is a confirmation form (no required fields, or every required field is a boolean or has a schema `default`).
  - Decline (`Action: "decline"`) in all other cases (`read` tools, unapproved context, `url`-mode elicitation, or forms requiring non-boolean input without a default).
  - Emit only content-free structured logs (outcome and reason, never `ElicitParams.Message`, schema text, or field values).

## Capabilities

- `action-approval` (modified)
- `mcp-integration` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** Auto-accepting MCP form elicitation is strictly gated on an approved `critical` execution context originating from `internal/approval.Gate.run` and `t.risk == tools.RiskCritical`; unapproved or `read`-risk calls always decline.
- **2. Content from tools is untrusted data:** `ElicitParams.Message` and `RequestedSchema` from an MCP server are never logged, never shown to the model as system/user instructions, and never used to bypass `internal/approval`.
- **5. Everything is observable:** Content-free structured logs record elicitation decisions (accepted vs. declined and reason) without leaking untrusted server text.
- **8. Small, reversible steps:** Scoped to `internal/approval` and `internal/mcp` with zero new dependencies and zero database migrations.

## Non-goals

- Forwarding MCP `elicitation/create` prompts or forms to Telegram for interactive user input.
- Supporting MCP `url`-mode elicitation.
- Auto-filling arbitrary non-confirmation forms (for example, required free-text or numeric fields with no schema `default`).
- Changing `config/mcp.yaml`, `deploy/docker-compose.yml`, or database schemas.

## Impact

- Packages/files modified: `internal/approval/approval.go`, `internal/approval/approval_test.go`, `internal/mcp/adapter.go`, `internal/mcp/adapter_test.go`, `internal/mcp/client.go`, `internal/mcp/client_test.go`.
- Zero new Go dependencies (`github.com/modelcontextprotocol/go-sdk v1.8.0` already provides `ElicitationHandler` and `FormElicitationCapabilities`).
- Zero database migrations.
