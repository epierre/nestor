## MODIFIED Requirements

### Requirement: Critical calls become pending actions
The system SHALL NOT execute a critical tool call when requested; it SHALL normalize empty arguments to `{}`, allow optional `tools.ProposalBinder` tools to freeze server-resolved `bound_json` metadata covered by `ArgsHash` without modifying `args_json`, escape disallowed control and bidirectional characters, enforce a `3900` UTF-16 code unit preview cap before storing or superseding actions, record `rejected` tool calls with `[data]` errors (including sanitized `tools.ErrValidation` causes) on recoverable preview/validation rejections while keeping store errors fatal, and otherwise store a pending action with user, tool, arguments, bound metadata, hash, preview, and expiry.

#### Scenario: Model requests a critical action
- **WHEN** the model calls `notify_self` with text "Dentist at 3pm" during user A's conversation
- **THEN** no message is sent by the tool, a pending action in state proposed owned by user A exists, and the model receives a tool result containing the pending action ID

#### Scenario: Empty critical arguments normalized before persistence
- **WHEN** the model calls a critical tool with empty or whitespace-only arguments that pass schema validation
- **THEN** arguments are normalized to `"{}"` before preview generation, `ArgsHash` computation, `pending_actions` persistence, and `tool_calls` logging

#### Scenario: Oversized critical preview rejected without losing prior proposals
- **WHEN** user A has an existing `proposed` pending action and the model proposes a critical tool call whose final escaped preview exceeds `3900` UTF-16 code units
- **THEN** no new pending action is stored, the earlier pending action remains `proposed` (not superseded), a `rejected` `tool_calls` row is recorded, content-free structured telemetry logs the rejection reason and UTF-16 counts, and the model receives a `[data]` tool error naming the measured and maximum `3900` UTF-16 unit counts in the same turn

#### Scenario: Preview at exact 3900 UTF-16 unit cap succeeds
- **WHEN** the model proposes a critical tool call whose final escaped preview measures exactly `3900` UTF-16 code units (whether ASCII or multi-unit surrogate-pair characters)
- **THEN** the pending action is stored and its approval card is queued for delivery

#### Scenario: Escape expansion counted before preview length cap
- **WHEN** a critical tool preview is shorter than `3900` UTF-16 code units before escaping control or bidirectional characters, but exceeds `3900` UTF-16 code units after escaping them to `\uXXXX` sequences
- **THEN** the proposal is rejected with the oversized-preview error before storing or superseding any pending action

#### Scenario: Store failure during proposal aborts turn
- **WHEN** persisting a valid critical proposal fails due to a database or store error
- **THEN** `HandleMessage` aborts with an error instead of returning a `[data]` tool error to the model

#### Scenario: Recoverable validation error in ProposalBinder surfaces sanitized details without aborting turn
- **WHEN** a `ProposalBinder` tool returns `tools.ErrValidation` (for example, source attachment `part_id` not found or total decoded attachment bytes exceeding `25 MiB`)
- **THEN** no pending action is stored, a `rejected` `tool_calls` row is recorded, and the model receives the sanitized `[data]` validation cause so the conversation turn continues

### Requirement: Approval binds to exact arguments
The system MUST execute an approved action with the user ID, tool name, exact arguments, and `bound_json` metadata stored at proposal time (preserving 3-tuple `ArgsHash` verification when `bound_json` is null, and invoking `BoundExecutor.ExecuteBound` when implemented), and MUST refuse execution if they no longer match the stored hash.

#### Scenario: Tampered arguments
- **WHEN** the arguments or `bound_json` metadata of a proposed action are modified in the database and its user taps Approve
- **THEN** execution is refused, the action becomes failed with an integrity error, and the user is told

## ADDED Requirements

### Requirement: Asynchronous Telegram callback execution and graceful drain
The Telegram channel SHALL claim `proposed -> approved` (or apply rejection, expiry, or hash failure) synchronously via `BeginDecision`, SHALL answer the callback query without stalling `getUpdates`, and SHALL execute approved actions asynchronously in a tracked worker drained on shutdown before posting the settled outcome.

#### Scenario: Approved critical send executes asynchronously without blocking Telegram polling
- **WHEN** user A taps Approve on a proposed `mail_send` action whose execution takes 30 seconds
- **THEN** `BeginDecision` atomically transitions `proposed -> approved`, `answerCallbackQuery` completes immediately, a second Approve tap immediately receives `"This action is no longer pending"`, subsequent Telegram updates continue processing concurrently, and the settled `"Done: ..."` or `"Failed: ..."` message is posted once the background worker finishes

#### Scenario: Graceful shutdown drains in-flight approved execution before closing store
- **WHEN** `SIGTERM` is received while an approved `mail_send` execution goroutine is still running
- **THEN** `telegram.Channel.Wait` blocks shutdown up to the bounded drain deadline until the in-flight execution records its final state in PostgreSQL before closing the database pool
