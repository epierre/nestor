# Design: Interactive first-party app conversations (`add-app-conversations`)

## Context and architecture overview

Slice 2 extends Slice 1's HTTP REST boundary (`internal/httpapi`) and embedded vanilla TypeScript SPA (`web/`) from read-only inspection to interactive first-party `'app'` conversations while preserving strict isolation from Telegram, email, and receptionist channels:

```text
Browser SPA (web/src/: hash #new / #c/<id>, incremental DOM updates, after_id polling)
  │  POST /api/conversations, POST /api/conversations/{id}/messages,
  │  PATCH /api/conversations/{id}, GET /api/conversations*
  ▼
internal/httpapi (CrossOriginProtection + Auth middleware -> identity.UserID in ctx)
  │  narrow ConversationService interface (zero imports of internal/agent or telegram)
  ▼
internal/appconv.Runner (bounded pool: 4 global / 2 per-user, per-conv mutex -> 409 busy,
  │                     sync.WaitGroup drained before stopMCP()/st.Close(),
  │                     async zero-tool TITLE_MODEL refiner)
  ├──► bot.ContextWithDMChat (narrow DMContextProvider; warns & leaves unlinked if missing)
  ├──► Agent.HandleAppTurn (serialized per conversationID, never intercepts /new,
  │                         surfaces [From ...] intake tasks, ChannelApp prompt guidance)
  └──► store.Store / *postgres.Store (0019 schema: 'app' channel, title/title_source,
                                      activity_at, last_turn_error, model_calls.purpose)
```

Key architectural boundaries:
1. **`internal/httpapi` stays channel- and agent-agnostic:** `httpapi.Server` delegates mutations and active-turn queries through a narrow interface implemented by `internal/appconv.Runner` (or optional in read-only tests), without importing `internal/agent` or `internal/channel/telegram`.
2. **Per-`(user_id, conversation_id)` serialization instead of Telegram's user lock:** `agent.ConversationLocker` remains scoped to Telegram DM and proactive briefings (`Briefings` + `HandleMessage`), so concurrent `'app'` conversations and Telegram/email turns never block each other.
3. **No mid-turn queue table:** Rather than duplicating `briefing_runs` / `email_inbox_events` for queued follow-up messages, `appconv.Runner` holds an in-memory active-turn registry keyed by `conversation_id`, rejects concurrent sends to an active `'app'` conversation with HTTP `409 Conflict`, and stores terminal errors out-of-band on `conversations.last_turn_error`.

## Database schema (`0019_app_conversations`)

### `internal/store/postgres/migrations/0019_app_conversations.up.sql`

```sql
ALTER TABLE conversations
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check
        CHECK (channel IN ('telegram', 'email', 'trusted_email', 'app')),
    DROP CONSTRAINT conversations_channel_thread_key_check,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel IN ('telegram', 'app') AND thread_key IS NULL)
        OR (channel IN ('email', 'trusted_email') AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    ),
    ADD COLUMN title text NOT NULL DEFAULT '' CHECK (char_length(title) <= 200),
    ADD COLUMN title_source text NOT NULL DEFAULT 'none'
        CHECK (title_source IN ('none', 'fallback', 'auto', 'manual')),
    ADD COLUMN message_count integer NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    ADD COLUMN last_message_at timestamptz,
    ADD COLUMN activity_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN last_turn_error text NOT NULL DEFAULT '',
    ADD COLUMN client_create_key text
        CHECK (client_create_key IS NULL OR char_length(client_create_key) BETWEEN 1 AND 128);

UPDATE conversations c
SET message_count = COALESCE(agg.message_count, 0),
    last_message_at = agg.last_message_at,
    activity_at = COALESCE(agg.last_message_at, c.started_at)
FROM (
    SELECT m.user_id,
           m.conversation_id,
           count(*)::integer AS message_count,
           max(m.created_at) AS last_message_at
    FROM messages m
    WHERE m.role IN ('user', 'assistant', 'system', 'tool')
    GROUP BY m.user_id, m.conversation_id
) agg
WHERE agg.user_id = c.user_id AND agg.conversation_id = c.id;

UPDATE conversations
SET activity_at = started_at
WHERE last_message_at IS NULL;

DROP INDEX IF EXISTS conversations_owner_user_id_idx;
CREATE INDEX conversations_owner_activity_idx
    ON conversations (user_id, activity_at DESC, id DESC)
    WHERE channel IN ('telegram', 'email', 'app');

CREATE UNIQUE INDEX conversations_app_client_create_key_uniq
    ON conversations (user_id, client_create_key)
    WHERE channel = 'app' AND client_create_key IS NOT NULL;

ALTER TABLE model_calls
    ADD COLUMN purpose text NOT NULL DEFAULT 'chat'
        CHECK (purpose IN ('chat', 'web_search', 'briefing', 'title'));
```

### `internal/store/postgres/migrations/0019_app_conversations.down.sql`

```sql
ALTER TABLE model_calls
    DROP COLUMN IF EXISTS purpose;

DROP INDEX IF EXISTS conversations_app_client_create_key_uniq;
DROP INDEX IF EXISTS conversations_owner_activity_idx;

-- Preserve child audit rows in messages, model_calls, tool_calls, pending_actions, and briefing_runs
-- by converting 'app' conversations to closed 'telegram' conversations before tightening CHECKs.
UPDATE conversations
SET channel = 'telegram',
    ended_at = COALESCE(ended_at, now()),
    client_create_key = NULL
WHERE channel = 'app';

CREATE INDEX conversations_owner_user_id_idx
    ON conversations (user_id, id DESC)
    WHERE channel IN ('telegram', 'email');

ALTER TABLE conversations
    DROP COLUMN IF EXISTS client_create_key,
    DROP COLUMN IF EXISTS last_turn_error,
    DROP COLUMN IF EXISTS activity_at,
    DROP COLUMN IF EXISTS last_message_at,
    DROP COLUMN IF EXISTS message_count,
    DROP COLUMN IF EXISTS title_source,
    DROP COLUMN IF EXISTS title,
    DROP CONSTRAINT conversations_channel_thread_key_check,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel = 'telegram' AND thread_key IS NULL)
        OR (channel IN ('email', 'trusted_email') AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    ),
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check
        CHECK (channel IN ('telegram', 'email', 'trusted_email'));
```

### Store invariants & `pgxpool` sizing

- `AppendMessage` atomically updates `conversations` (`message_count = message_count + 1`, `last_message_at = GREATEST(...)`, `activity_at = GREATEST(...)`) inside one SQL statement/transaction, allowing `ListConversations` and `GetConversationSummary` to paginate via `conversations_owner_activity_idx` in `O(limit)` without full-table `LATERAL count(*)` scans across every conversation.
- `postgres.Open` configures `pgxpool.ParseConfig` with `MaxConns = 16` (up from the 4-connection default on small hosts) so concurrent background `'app'` turns, HTTP polling, Telegram, mail intake, and schedulers never starve each other.
- `ListConversations` and `GetConversationSummary` compute effective title as `COALESCE(NULLIF(c.title, ''), subj.subject, '')` across `channel IN ('telegram', 'email', 'app')`, so manually renamed `'email'` threads show the custom title while unrenamed `'email'` threads continue displaying `email_messages.subject`.
- `TestUnscopedCallReturnsError` (`internal/store/postgres/scoping_test.go`) and `FakeStore` (`internal/testutil/fakes.go`) cover all new `store.Store` methods (`CreateAppConversation`, `RenameConversation`, `ConditionalAutoTitle`, `SetConversationTurnError`, `ListConversationMessagesAfter`). `mail_indexer_role` holds zero privileges on modified columns/tables (`TestMailIndexerRoleLeastPrivilege`).

## REST API & DTO contract (`internal/httpapi`)

All mutating endpoints run under `http.NewCrossOriginProtection()`, `requireJSONContentType`, `http.MaxBytesReader`, and per-user rate limiting (`KeyedLimiter` reused from `internal/httpauth`, e.g. burst `10`, `1/sec` refill).

1. **Extended `ConversationSummary` DTO:**
   Adds `"title_source"` (`""` / `"none"` / `"fallback"` / `"auto"` / `"manual"`), `"active_turn"` (`bool`), and `"last_turn_error"` (`string`, non-empty when the last async `'app'` turn failed with `noticeModelFailure`, `noticeLoopLimit`, or interruption). `ended_at` remains `null` for `'app'` conversations (UI renders the `"Active"` badge **only** when `channel === "telegram" && ended_at === null`).
2. **`POST /api/conversations` (Atomic lazy creation + Turn 1 start):**
   - Body (`<= 64 KiB`): `{"message": "...", "client_message_id": "<optional-uuid>"}`.
   - Validates `message` after trimming (`1..16384` UTF-8 runes, valid UTF-8, no NUL bytes; `400 bad_request` otherwise).
   - Atomically checks `(user_id, client_create_key)` idempotency, creates the `'app'` conversation with `title = fallbackTitle(message)` (`<= 60` sanitized runes via `store.SanitizeConversationTitle`) and `title_source = 'fallback'`, appends the first `RoleUser` message, clears `last_turn_error`, and enqueues Turn 1 + async `TITLE_MODEL` refinement on `appconv.Runner`.
   - Returns `202 Accepted` with `{"conversation": {...}, "user_message": {...}}` (or `200 OK` if an idempotent replay matched an existing `client_message_id`).
3. **`POST /api/conversations/{id}/messages` (Follow-up `'app'` turn):**
   - Body (`<= 64 KiB`): `{"message": "...", "client_message_id": "<optional>"}`.
   - Ownership & readable-channel check (`channel IN ('telegram', 'email', 'app')`) runs **first**: missing, other-user, or `'trusted_email'` IDs return the identical `404 {"error":{"code":"not_found",...}}`.
   - If `channel != "app"`, returns `409 {"error":{"code":"read_only_conversation","message":"messages cannot be sent to this conversation channel"}}`.
   - If an active turn is already running for `{id}`, returns `409 {"error":{"code":"turn_in_progress","message":"a response is already in progress for this conversation"}}` before touching `messages`.
   - On worker/rate-limit saturation, returns `429 rate_limited` before touching `messages`.
   - Otherwise appends `RoleUser`, clears `last_turn_error`, starts the background turn, and returns `202 Accepted` with `{"conversation": {...}, "user_message": {...}}`.
4. **`PATCH /api/conversations/{id}` (Manual rename across `'app'`, `'telegram'`, `'email'`):**
   - Body (`<= 4 KiB`): `{"title": "..."}`.
   - Ownership & `channel IN ('telegram', 'email', 'app')` check returns identical `404` on missing, foreign, or `'trusted_email'` IDs.
   - Sanitizes with `store.SanitizeConversationTitle`; rejects empty/whitespace-only or `> 120`-rune titles with `400 bad_request`.
   - Updates `title` and sets `title_source = 'manual'`, returning `200 {"conversation": {...}}`.
   - `PUT` and `DELETE` on `/api/conversations` and `/api/conversations/{id}` continue returning `405 method_not_allowed`.
5. **`GET /api/conversations/{id}/messages` (`before_id` or `after_id`):**
   - Adds optional `after_id` (`> 0`) for chronological forward delta polling (`id > after_id ORDER BY id ASC LIMIT limit+1`); rejects queries specifying both `before_id` and `after_id` with `400 bad_request`.
   - Response includes `messages`, `has_more`, `next_before_id`, `conversation` (carrying `title`, `title_source`, `active_turn`, `last_turn_error`), enabling single-request UI delta + title + turn-status sync.

## Background turn execution, shutdown drain, and auto-titling (`internal/appconv`, `internal/agent`, `internal/approval`)

- **Worker pool & container memory headroom (`512m`):** `appconv.Runner` bounds concurrent turns via a global semaphore (`maxGlobalWorkers = 4`) and a per-user active count (`maxPerUserTurns = 2`), plus a per-`conversation_id` active map (`active[convID]`). Each turn runs under a fresh correlation `request_id` (`obs.WithRequestID`), carrying `origin_request_id` and `turn_id` in structured logs (`"app turn enqueued"`, `"app turn started"`, `"app turn finished"`, `"app turn failed"`), with a `3m` per-turn execution timeout.
- **Shutdown drain order in `cmd/nestor/main.go`:** Register `appRunner.Wait(drainCtx)` in `defer` **after** `defer stopMCP()` and `defer st.Close()` in source order so Go's LIFO `defer` execution drains active `'app'` turns and auto-title calls *before* tearing down MCP supervisors or PostgreSQL pools.
- **`Agent.HandleAppTurn`:** Validates `identity.UserFrom(ctx)`, loads the existing conversation's `started_at` (without re-inserting `RoleUser` or acquiring `ConversationLocker`), skips synchronous `resendCards` so Telegram HTTP timeouts cannot stall web turns, sets `approval.WithTurn(ctx)` and `store.WithConversation(ctx, convID)`, calls `appendTrustedIntakeContext` so pending `[From ...]` intake tasks appear as `[data]` `RoleTool` messages, adds `ChannelApp` guidance in `Agent.systemPrompt`, and calls `runConversation(..., store.ChannelApp)`.
  - Distinguishes normal replies from `noticeModelFailure` / `noticeLoopLimit` via a structured outcome return so `appconv.Runner` persists failure notices to `conversations.last_turn_error` rather than `messages`.
- **Telegram DM routing & approval fixes:**
  - `appconv.Runner` calls injected `dmCtx(ctx, user)` (`bot.ContextWithDMChat`) before invoking `HandleAppTurn`. If DM resolution fails (no linked Telegram identity / chat yet), it logs `slog.WarnContext(..., "reason", "dm_chat_unavailable")` and runs the turn anyway—non-Telegram tools succeed, while `reminder_add`, `notify_self`, or a critical proposal returns a clear message instructing the user to message the Telegram bot first.
  - `store.FailedApproval` and `FailStaleApprovals` add `ConversationID *int64` so `approval.SweepStale` writes stale `"outcome unknown"` `RoleSystem` notices back to the originating `'app'` (or `'email'`) conversation rather than always falling back to Telegram.
  - `approval.RetryUnsentCards` runs on a periodic sweep in `cmd/nestor/main.go` independently of `if sealer != nil` (`CREDENTIALS_KEY`).
- **Async `TITLE_MODEL` auto-titling (`internal/config`, `internal/appconv`):**
  - `TITLE_MODEL` in `internal/config/config.go` defaults to `"cheap"` (reusing `deploy/litellm.yaml`'s existing alias, exempt on `auth`/`credentials`/`db`/`mcp`/`skills` CLI subcommands, and wired strictly to `nestor` in `deploy/docker-compose.yml`).
  - Launches on the `appconv.Runner` `WaitGroup` immediately after `POST /api/conversations` commits `'fallback'`. Calls `modelClient.Complete` with `Tools: nil`, `MaxTokens: 40`, `Timeout: 10s`, and the first 500 runes of the user's message framed purely as untrusted text to summarize. Records every attempt in `model_calls` (`purpose = 'title'`) using the non-canceled parent/DB context so timed-out calls are always audited. Sanitizes and caps the generated title to 80 runes; if empty or failed, logs `"app auto-title fallback"` and keeps `'fallback'`. Otherwise updates Postgres via `ConditionalAutoTitle` (`WHERE id = $1 AND user_id = $2 AND title_source = 'fallback'`), logging `"app auto-title skipped manual override"` if the user already renamed it.

## Frontend state & incremental DOM patching (`web/src/`)

- **View state & URL sync (`app.ts`):** Replace `selectedId: number | null` with an explicit view mode (`none | draft | conversation`) synchronized with `window.location.hash` (`#new`, `#c/<id>`) so browser refreshes restore the active conversation and resume polling if `active_turn` is true.
- **UI layout & channel consistency (`render.ts`, `styles.css`):**
  - Primary sidebar button `"New conversation"` enters local draft mode without network calls; rapid sends while creation is in flight lock/disable the draft form until `POST /api/conversations` resolves with `conversation.id`.
  - Channel badges appear **only** on external channels (`"Telegram"`, `"Email"`); `'app'` shows no channel badge. `"Active"` badge continues marking live `'telegram'` chats with clearer label `"Live on Telegram"`. Remove the workspace-wide `"Read-only archive"` copy and show contextual read-only notices only on `'telegram'` and `'email'` transcripts.
  - Inline rename form (`input` + Save/Cancel) appears in the transcript header for `'app'`, `'telegram'`, and `'email'` conversations, blocking empty/whitespace saves client-side and displaying `400` server errors cleanly.
  - Composer shows in `'draft'` and `'app'` views, disables Send while `active_turn` is true, renders a CSS processing indicator respecting `@media (prefers-reduced-motion: reduce)`, and shows `last_turn_error` notices out-of-band below the transcript.
- **Incremental DOM updates & adaptive polling:** Replace full `root.replaceChildren(...)` redraws during workspace polling with targeted updates to the sidebar list, header title/status, message list (`after_id` append), and error/processing indicator so in-progress composer drafts, rename inputs, `<details>` `[data]` blocks, and scroll position stay intact. Poll `GET /api/conversations/{id}/messages?after_id=<lastID>` every `1s` (backing off when hidden via `document.visibilityState`) while `active_turn` is true or while `title_source === "fallback"` on a newly created conversation (bounded to ~15s for title refinement), stopping automatically once idle.

## External dependencies

None. Zero new Go modules, npm packages, or Docker images are introduced (`pgxpool`, `http.NewCrossOriginProtection`, `golang.org/x/time/rate`, TypeScript, esbuild, Vitest, and LiteLLM proxy are all already present).

## Failure modes

- **Model provider / LiteLLM down or slow:**
  - Main `'app'` turn: `Agent.runConversation` logs each failed attempt in `model_calls` (`purpose = 'chat'`, `status = 'error'`) and returns `noticeModelFailure`; `appconv.Runner` persists `conversations.last_turn_error = noticeModelFailure` (never writing to `messages`) and clears `active_turn`. Next UI poll displays the error notice and re-enables Send.
  - Auto-title: `model_calls` records `purpose = 'title'`, `status = 'error'` using parent DB context; `appconv.Runner` emits a structured warning and leaves the synchronous `'fallback'` title untouched.
- **PostgreSQL down:**
  - `POST /api/conversations`, `POST .../messages`, `PATCH .../conversations/{id}`, and `GET` reads fail closed with HTTP `500 internal_error` before launching any background goroutine or acquiring active-turn locks.
  - Mid-turn store errors log a correlated error, attempt best-effort `last_turn_error` persistence, and always release the worker semaphore and active-turn lock cleanly.
- **Telegram API unreachable or user has no Telegram `chat_id`:**
  - Detached `'app'` turns do not call synchronous `resendCards`, so Telegram network hangs never block Web UI replies. Unsent approval cards remain `card_sent_at IS NULL` and are retried by the unconditional `approval.RetryUnsentCards` background sweep.
  - When `ContextWithDMChat` fails (user has not yet messaged the Telegram bot), `'app'` turns still answer normal queries and read/reversible tools, while `reminder_add`, `notify_self`, or critical proposals log a warning and return an actionable notice instructing the user to message the Telegram bot first.
- **Browser refresh, tab switch, or concurrent request flood:**
  - Detached turns finish on the server and persist replies/errors in Postgres; `#c/<id>` reload resumes `after_id` sync immediately.
  - Concurrent `POST .../messages` on a busy `'app'` conversation fails fast with `409 turn_in_progress`; per-user write throttling or saturated worker slots fail fast with `429 rate_limited` before DB insertion.
- **Daemon `SIGTERM` / OOM restart during an active `'app'` turn:**
  - On graceful `SIGTERM`, `cmd/nestor` cancels turn execution after a bounded `WaitGroup` drain before `stopMCP()` and `st.Close()`. On hard kill/restart, the pre-seeded `'fallback'` title is already durable in Postgres, in-memory `active_turn` resets to `false` (no permanently stuck UI spinner), and the user sees their persisted message ready to re-send if no assistant reply was committed.
