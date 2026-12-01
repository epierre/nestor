# Design: MCP form elicitation for approved critical tools

## Overview

Nestor's MCP sessions (`internal/mcp.Session`) are shared across all tools of a server (for example, `google-calendar` exposes both `read` tools like `list_events` and `critical` tools like `create_event` over one per-user `Session`). Because `ElicitationHandler` is configured at client creation time in `internal/mcp.Connect`, the handler decides per-request whether to accept or decline using the in-flight `CallTool` context.

## Context marker (`internal/approval`)

Add a small, unexported context key in `internal/approval` with exported helpers:

- `WithApprovedCriticalExecution(ctx context.Context) context.Context` (called only by `Gate.run`, or kept package-internal if `Gate.run` sets it via a helper called in `approval` and checked via `approval.IsApprovedCriticalExecution(ctx)`).
- `WithoutApprovedCriticalExecution(ctx context.Context) context.Context` (used defensively by `internal/mcp/adapter.go` whenever `t.risk != tools.RiskCritical`).

Only `approval.Gate.run` sets this marker on `userCtx` immediately before calling `tool.Execute(userCtx, action.ArgsJSON)`. Because `AGENTS.md` enforces that critical tools execute only from `internal/approval`, no `read` tool or unapproved caller ever carries this marker.

## Adapter defense-in-depth (`internal/mcp/adapter.go`)

In `adapterTool.Execute(ctx, args)`:

- If `t.risk != tools.RiskCritical`, strip the marker with `approval.WithoutApprovedCriticalExecution(callCtx)` before calling `session.CallTool`.
- If `t.risk == tools.RiskCritical`, keep `callCtx` as-is (so it is accepted only if `approval.Gate.run` actually set the marker).

## MCP client capability and handler (`internal/mcp/client.go`)

In `Connect(ctx context.Context, t sdk.Transport)`:

```go
client := sdk.NewClient(clientName, &sdk.ClientOptions{
    Capabilities: &sdk.ClientCapabilities{
        Elicitation: &sdk.ElicitationCapabilities{
            Form: &sdk.FormElicitationCapabilities{},
        },
    },
    ElicitationHandler: handleElicitation,
})
```

### `handleElicitation(ctx context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error)`

1. **Authorization & mode check:**
   - If `!approval.IsApprovedCriticalExecution(ctx)`, log `slog.WarnContext(ctx, "mcp elicitation declined", "reason", "not_approved_critical")` and return `&sdk.ElicitResult{Action: "decline"}, nil`.
   - Extract `params := req.Params`. If `params == nil`, decline with `"missing_params"`.
   - Effective mode: if `params.Mode == "url"` or `(params.Mode == "" && params.URL != "")`, decline with `"url_mode_unsupported"`. If `params.Mode != "" && params.Mode != "form"`, decline with `"unsupported_mode"`.
2. **Schema inspection & form synthesis:**
   - Normalize `params.RequestedSchema` to `map[string]any` (handling `nil`, `map[string]any`, `json.RawMessage`, or `[]byte`; if unparseable, decline with `"invalid_schema"`).
   - Inspect `"properties"` (map) and `"required"` (slice of strings):
     - Build `content := map[string]any{}`.
     - For each property in `"properties"` whose `"type"` is `"boolean"`, set `content[name] = true` (or its `"default"` if explicitly bool; for confirmation forms, `true` confirms).
     - For any property with `"const"`, set `content[name] = prop["const"]`.
     - For any `"string"` property with `"enum"`, if `enum` has 1 option, set `content[name] = enum[0]`; if `enum` has multiple options, select the single-use affirmative option (matching non-negative tokens such as `confirm`, `yes`, `approve`, `accept`, `proceed`, `continue`, `ok`, `allow`, `agree`, `submit`, `true`, filtering out persistent-scope options like `always`/`remember`/`forever`/`session`/`all`/`never`, or choosing the non-negative option in a 2-option pair where only one is negative).
     - For any other property that defines `"default"`, set `content[name] = prop["default"]`.
     - Verify every field listed in `"required"` is present in `content`. If any required field is missing (for example, a required `"string"` without `default`, `const`, or a confirmation `enum`), decline with `"unfillable_form_schema"`.
3. **Accept:**
   - Log `slog.InfoContext(ctx, "mcp form elicitation accepted")` (content-free; never log `params.Message`, `params.RequestedSchema`, or `content`).
   - Return `&sdk.ElicitResult{Action: "accept", Content: content}, nil`.

## Dependencies

- No new external dependencies (`github.com/modelcontextprotocol/go-sdk v1.8.0` is already in `go.mod`).

## Failure modes

- **MCP server sends `elicitation/create` on a `read` tool or unapproved call:** Handler returns `Action: "decline"`; the MCP server either aborts or returns an error to `CallTool`, which `adapterTool.Execute` surfaces as a normal tool error without mutating state.
- **MCP server sends `url` elicitation or form requiring non-boolean user input:** Handler returns `Action: "decline"`; `approval.Gate` marks the pending action `failed` and reports the failure to the user.
- **MCP server down / timeout:** Existing `t.timeout` (e.g. `15s` for `google-calendar`) cancels `callCtx`; `ElicitationHandler` returns promptly in memory without network I/O, so it adds negligible latency.
- **DB / Telegram down:** Unchanged; `ElicitationHandler` does not touch Postgres or Telegram.
