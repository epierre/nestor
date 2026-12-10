# Add interactive first-party app conversations in the Web UI

## Why

Slice 1 ([`add-http-conversation-ui`](../archive/2026-12-09-add-http-conversation-ui/)) delivered PostgreSQL-backed HTTP authentication, read-only REST endpoints for `telegram` and owner `email` conversations, and an embedded vanilla TypeScript reader UI behind Tailscale Serve and Caddy. However, users still cannot start new conversations or send messages to Nestor from the browser, nor can they rename existing conversations.

Reusing `'telegram'` (which enforces one open conversation per user and routes `/new` and proactive briefings) or `'email'` (which keys threads by RFC `Message-ID` and sends SMTP replies) would break existing transport rules. Introducing a transport-neutral `'app'` channel alongside atomic lazy creation on the first message, background server turn execution with HTTP `409 Conflict` busy gating, asynchronous `TITLE_MODEL` auto-titling guarded by `title_source` provenance, and cross-channel manual renaming delivers interactive Web UI chat while keeping critical action approvals on Telegram DM.

## What changes

- **PostgreSQL schema & store (`internal/store/postgres/migrations/0019_app_conversations.{up,down}.sql`, `internal/store/store.go`, `internal/store/postgres/{store,conversations_read,app_conversations}.go`, `internal/store/postgres/*_test.go`, `internal/testutil/fakes.go`):**
  - Extend `conversations_channel_check` (`'telegram'`, `'email'`, `'trusted_email'`, `'app'`) and `conversations_channel_thread_key_check` (`channel IN ('telegram', 'app') AND thread_key IS NULL`).
  - Add `title`, `title_source` (`'none' | 'fallback' | 'auto' | 'manual'`), `message_count`, `last_message_at`, `activity_at`, `last_turn_error`, and nullable `client_create_key` (unique partial index per `(user_id, client_create_key)` on `'app'`) to `conversations`, replacing `conversations_owner_user_id_idx` with covering index `conversations_owner_activity_idx ON conversations (user_id, activity_at DESC, id DESC) WHERE channel IN ('telegram', 'email', 'app')`. Maintain `message_count`, `last_message_at`, and `activity_at` on `AppendMessage` so listing stays `O(limit)` under polling. Provide a non-destructive `down.sql` converting `'app'` rows to closed `'telegram'` rows (`ended_at = COALESCE(ended_at, now())`) before restoring `0015`/`0018` constraints so child audit FKs never break.
  - Add `purpose` (`'chat' | 'web_search' | 'briefing' | 'title'`, default `'chat'`) on `model_calls`.
  - Add `store.RequireUser`-enforced methods (`CreateAppConversation`, `RenameConversation`, `ConditionalAutoTitle`, `SetConversationTurnError`, `ListConversationMessagesAfter`), return `ConversationID` in `FailedApproval` from `FailStaleApprovals`, and configure `pgxpool` `MaxConns = 16` in `postgres.Open`.
- **Agent `'app'` entrypoint, config & Telegram approval fixes (`internal/agent`, `internal/approval`, `internal/reminders`, `internal/websearch`, `internal/briefings`, `internal/config`, `cmd/nestor`):**
  - Add `Agent.HandleAppTurn` serialized per `(user_id, conversation_id)` (never acquiring Telegram's user-global `ConversationLocker`, never double-appending `RoleUser`, and treating literal `"/new"` as ordinary text). Surface open `[From ...]` trusted-contact intake tasks as `[data]`-marked `RoleTool` messages, add `ChannelApp` guidance to `Agent.systemPrompt`, and instruct users without a linked Telegram `chat_id` to message the Telegram bot first when an approval card, `reminder_add`, or `notify_self` triggers.
  - Add optional `TITLE_MODEL` configuration (default `"cheap"`, exempt on administrative CLI subcommands) and share `purpose` recording across `agent`, `websearch`, `briefings`, and `appconv`.
  - Fix `approval.SweepStale` to pass `FailedApproval.ConversationID` into `recordNote` so stale outcome-unknown `RoleSystem` notices land in the originating `'app'`/`'email'` conversation, and run `approval.RetryUnsentCards` periodically even when `CREDENTIALS_KEY` (`sealer`) is unset.
- **Background `'app'` turn coordinator & async auto-titler (`internal/appconv`, `cmd/nestor`):**
  - Implement a bounded worker coordinator (`4` global workers, max `2` concurrent active `'app'` turns per user, `3m` per-turn timeout, drained via `sync.WaitGroup` ordered before `stopMCP()` and `st.Close()`), per-conversation active lock rejecting concurrent mid-turn submissions with a busy error (`409`), `origin_request_id` + `turn_id` structured log correlation, and out-of-band `last_turn_error` persistence for `noticeModelFailure`, `noticeLoopLimit`, or failed turns without polluting `messages`.
  - Run isolated single-shot zero-tool `TITLE_MODEL` title generation (`Tools: nil`, `MaxTokens: 40`, `10s` timeout, parent-context `RecordModelCall` with `purpose = 'title'`) after synchronously seeding `title_source = 'fallback'` from the first message, applying conditional `WHERE title_source = 'fallback'` updates so manual renames (`'manual'`) are never overwritten.
- **JSON REST API (`internal/httpapi`):**
  - Expose `POST /api/conversations` (atomic lazy `'app'` creation + first message + `'fallback'` title -> `202 Accepted`), `POST /api/conversations/{id}/messages` (`202 Accepted` on idle `'app'`, `409` `turn_in_progress` on busy `'app'`, `409` `read_only_conversation` on `'telegram'`/`'email'`, indistinguishable `404` on missing/other-user/`'trusted_email'`, `429` on rate/worker saturation), and `PATCH /api/conversations/{id}` (non-empty sanitized manual rename across `'app'`, `'telegram'`, `'email'`; `400` on blank; `404` on missing/other-user/`'trusted_email'`).
  - Extend `GET /api/conversations`, `GET /api/conversations/{id}`, and `GET /api/conversations/{id}/messages` with `after_id` forward delta pagination, `active_turn`, `last_turn_error`, `title`, and `title_source`, all protected by `http.CrossOriginProtection`, `Content-Type: application/json`, `http.MaxBytesReader`, per-user write rate limiting, and content-free `slog` logging.
- **Embedded vanilla TypeScript UI (`web/`) & Compose/docs (`deploy/`, `README.md`, `docs/`):**
  - Update the SPA with `"New conversation"` lazy draft view (`none | draft | conversation`), URL hash persistence (`#c/<id>`, `#new`), `'app'` message composer with processing indicator and disabled Send during `active_turn`, inline cross-channel rename controls, external-only channel badges (`"Telegram"`, `"Email"`), contextual read-only banners on `'telegram'`/`'email'`, adaptive `after_id` delta polling while active, and incremental DOM updates (`textContent`-only, zero `innerHTML`).
  - Pass `TITLE_MODEL: ${TITLE_MODEL:-}` strictly to `nestor` in `deploy/docker-compose.yml` and update `deploy/.env.example`, `deploy/compose_test.go`, `README.md`, `docs/vision.md`, `docs/architecture.md`, `docs/configuration.md`, and `docs/operations.md`.

## Capabilities

- `http-conversations` (modified)
- `agent-loop` (modified)
- `action-approval` (modified)
- `reminders` (modified)
- `observability` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** No HTTP endpoints approve, reject, or execute `critical` tools. Critical calls proposed in `'app'` turns still create hashed `pending_actions` scoped to the `'app'` `conversation_id`, send cards solely to Telegram DM, execute exclusively via Telegram callbacks, and record outcome notes back to the `'app'` conversation (including stale-approval sweeps).
- **2. Content from tools is untrusted data:** Assistant replies, `[data]` payloads, titles, and `last_turn_error` notices are served strictly as JSON and rendered via DOM `textContent` (zero `innerHTML`). Auto-titling runs in a zero-tool (`Tools: nil`) boundary call isolated from tool execution, and open `[From ...]` intake summaries enter `'app'` turns strictly as `[data]`-marked `RoleTool` messages.
- **3. Provider-agnostic:** Auto-titling routes exclusively through `model.ModelClient` using the configurable `TITLE_MODEL` LiteLLM alias (defaulting to `"cheap"`), with zero vendor SDK imports.
- **4. Personal data stays on the host:** All UI traffic stays on the self-hosted Tailscale Serve + Caddy boundary; third-party CDNs remain absent and only the bounded opening snippet of message #1 reaches the configured LiteLLM proxy for optional title generation.
- **5. Everything is observable:** Every `TITLE_MODEL` attempt is persisted in `model_calls` (with `purpose = 'title'` and parent-context recording even on timeouts), background `'app'` turns emit structured correlation logs (`origin_request_id`, `turn_id`, `user_id`, `conversation_id`), and message payloads, errors, and titles are excluded from logs.
- **6. User-scoped by design:** Every new store method enforces `store.RequireUser`; `POST`/`PATCH`/`GET` handlers resolve ownership and `channel IN ('telegram', 'email', 'app')` first to return indistinguishable `404` for missing, cross-user, and `'trusted_email'` IDs before checking `'app'` writability; `'app'` concurrency locks are scoped per `(user_id, conversation_id)`.
- **7. Secrets never live in the repo:** No new secrets are introduced; `TITLE_MODEL` names only a logical model alias, and credentials/cookies remain untouched.
- **8. Small, reversible steps:** Single additive migration `0019` with non-destructive `down.sql`, `httpapi` kept decoupled from `internal/agent` and `internal/channel/telegram` behind narrow interfaces, and ordered Beads tasks delivering vertical slices from store to UI.

## Non-goals

- Mid-turn FIFO message queuing (`app_turns` outbox table) while an `'app'` turn is already running (rejected with HTTP `409 Conflict` instead).
- Closing, archiving, or deleting conversations from the Web UI or HTTP API.
- Sending messages into `'telegram'`, `'email'`, or `'trusted_email'` conversations from the Web UI.
- Viewing pending approval cards or approving/rejecting `critical` actions over HTTP (deferred to a follow-up change).
- Token-by-token LLM streaming, SSE, or WebSocket transport.
- Exposing administrative `nestor` CLI tasks (`auth`, `credentials`, `db`, `mcp`, `skills`, `mail`) in the HTTP API or Web UI.
- Adding new external Go, npm, or Docker Compose runtime dependencies.

## Impact

- **Files touched:**
  - `internal/store/postgres/migrations/0019_app_conversations.up.sql` (new)
  - `internal/store/postgres/migrations/0019_app_conversations.down.sql` (new)
  - `internal/store/store.go`
  - `internal/store/postgres/store.go`
  - `internal/store/postgres/conversations_read.go`
  - `internal/store/postgres/app_conversations.go` (new)
  - `internal/store/postgres/{store,conversations_read,scoping,mail_index}_test.go`
  - `internal/testutil/fakes.go`
  - `internal/config/config.go`, `internal/config/config_test.go`
  - `internal/agent/agent.go`, `internal/agent/agent_test.go`
  - `internal/approval/approval.go`, `internal/approval/approval_test.go`
  - `internal/reminders/reminders.go`, `internal/reminders/reminders_test.go`
  - `internal/websearch/websearch.go`, `internal/briefings/runner.go`
  - `internal/appconv/runner.go` (new), `internal/appconv/runner_test.go` (new)
  - `internal/httpapi/{server,conversations_handlers,middleware,server_test}.go`
  - `cmd/nestor/main.go`, `cmd/nestor/main_test.go`
  - `web/src/{api,app,render,app.test}.ts`, `web/src/styles.css`
  - `deploy/docker-compose.yml`, `deploy/.env.example`, `deploy/compose_test.go`
  - `README.md`, `docs/{vision,architecture,configuration,operations}.md`
- **External dependencies:** None (zero new Go modules, npm packages, or container images).
- **Database migrations:** One additive, backwards-compatible reversible migration (`0019_app_conversations`).
