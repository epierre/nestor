# Operations

## Running the stack

You need Docker with the Compose plugin, a Telegram bot token from
[@BotFather](https://t.me/BotFather), your numeric Telegram ID, and a Gemini API key (plus an
Anthropic API key only if you enable an Anthropic model in [`deploy/litellm.yaml`](../deploy/litellm.yaml)),
running the stack defined in [`deploy/docker-compose.yml`](../deploy/docker-compose.yml) from
[`deploy/.env.example`](../deploy/.env.example).

```sh
cp deploy/.env.example deploy/.env   # then replace every value (including CREDENTIALS_KEY and MAIL_INDEXER_POSTGRES_PASSWORD)
docker compose -f deploy/docker-compose.yml --profile build build skill-runner pdf-extractor
docker compose -f deploy/docker-compose.yml up -d --build
```

Because [`mail-indexer`](../cmd/mail-indexer/main.go) connects to PostgreSQL with a dedicated
least-privilege `mail_indexer` role, provision that database role once from
`MAIL_INDEXER_POSTGRES_PASSWORD` (read via stdin via [`cmd/nestor/db.go`](../cmd/nestor/db.go))
after Postgres and Nestor are up, then restart `mail-indexer`:

```sh
grep '^MAIL_INDEXER_POSTGRES_PASSWORD=' deploy/.env | cut -d= -f2- | \
  docker compose -f deploy/docker-compose.yml exec -T nestor /nestor db provision-mail-indexer
docker compose -f deploy/docker-compose.yml restart mail-indexer
```

Nestor applies database migrations and syncs the allowlist each time it starts. Neither
`skill-runner` nor `pdf-extractor` is started by Compose directly: [`sandboxd`](../cmd/sandboxd/main.go),
the only service given the Docker socket, starts one throwaway container per run with no network
(used by `nestor` for skill scripts and on-demand `mail_read_attachment` PDF fallback, and by
`mail-indexer` for isolated `pdftotext` PDF extraction).

## Using Nestor

Send it a text message on Telegram ([`internal/channel/telegram`](../internal/channel/telegram/telegram.go)),
email your configured `nestor@` assistant address, or open the first-party Web UI (`web/`) and
click **New conversation** to start an interactive `app` conversation to chat, manage tasks, set
reminders, configure or trigger proactive briefings (`briefing_list`, `briefing_configure`,
`briefing_run`, plus scheduled Morning Plan and Afternoon Email Digest runs), search the web, save
people notes, read/draft/search email (including paginated `mail_read_attachment` reads and
cross-account attachment forwarding via `mail_create_draft`/`mail_send` with `bound_json`
verification and classified failure notices), inspect Google Workspace/Maps, or run skills such as
`weekly-review`. Telegram and email threads appear read-only in the Web UI, and any conversation on
`app`, `telegram`, or `email` can be manually renamed inline.
Critical actions (`task_delete`, `reminder_cancel`, `person_delete`, `mail_send`, Workspace write
tools `create_event`, `update_event`, `delete_event`, `respond_to_event`, `update_doc`,
`create_file`, `copy_file`, `propose_trusted_meeting`, and `notify_self` when
`ENABLE_DEMO_TOOLS=true`) always post an inline Telegram approval card
([`internal/approval`](../internal/approval/approval.go)) with **Approve** and **Reject** buttons
(queued and retried until the user messages the Telegram bot if their DM chat is not linked yet);
replying in chat to adjust the request supersedes the earlier proposal with a fresh card. `/new`
starts a fresh Telegram conversation without clearing `app` or email threads. Other Telegram message
types get a short notice, and messages from anyone not on the allowlist are ignored and logged.

## Querying the call and audit tables

Core state and audit tables (defined in [`internal/store/postgres/migrations/`](../internal/store/postgres/migrations/))
cover identity and chat (`users`, `user_identities`, `conversations`, `messages`), audit/approval
trails (`model_calls`—one row per model request, two on retry—`tool_calls`, and `pending_actions`),
and user state/integrations (`tasks`, `reminders`, `people`, `person_tags`, `person_notes`,
`mail_accounts`, `mail_send_log`, `email_sync_state`, `email_messages`, `email_attachments`,
`email_inbox_events`, `trusted_email_contacts`, `trusted_contact_send_log`, `briefing_schedules`,
`briefing_runs`, `briefing_mail_cursors`, `user_credentials`, `web_credentials`, `http_sessions`, and
`mcp_tool_pins`).

Open a database shell with:

```sh
docker compose -f deploy/docker-compose.yml exec postgres psql -U nestor nestor
```

The latest calls:

```sql
SELECT started_at, user_id, model, purpose, status, latency_ms, prompt_tokens, completion_tokens, cost_usd, error
FROM model_calls ORDER BY started_at DESC LIMIT 20;
```

Call and cost breakdown by purpose (`chat`, `web_search`, `briefing`, `title`):

```sql
SELECT purpose, status, count(*) AS calls, sum(cost_usd) AS cost_usd
FROM model_calls
GROUP BY purpose, status
ORDER BY purpose, status;
```

Recent interactive Web UI (`app`) conversations and any out-of-band turn errors:

```sql
SELECT id, user_id, title_source, length(title) AS title_len, message_count, activity_at, last_turn_error
FROM conversations
WHERE channel = 'app'
ORDER BY activity_at DESC LIMIT 20;
```

What each user has spent (`cost_usd` is null when the proxy reports no cost, so this total can be
an underestimate; the last column shows how many calls it leaves out):

```sql
SELECT u.display_name, count(*) AS calls, sum(c.cost_usd) AS cost_usd, count(*) - count(c.cost_usd) AS uncosted
FROM model_calls c JOIN users u ON u.id = c.user_id
GROUP BY u.display_name ORDER BY cost_usd DESC NULLS LAST;
```

Why a call failed:

```sql
SELECT started_at, error, response_json FROM model_calls
WHERE status = 'error' ORDER BY started_at DESC LIMIT 5;
```

Recent proactive briefing runs and failures:

```sql
SELECT id, user_id, kind, trigger, scheduled_local_date, status, attempts,
       items_scanned, items_included, truncated, failure_stage, error_code,
       delivered_at, failure_notice_sent_at
FROM briefing_runs ORDER BY id DESC LIMIT 20;
```

Web credentials and active HTTP sessions (`web_credentials` and `http_sessions` store only Argon2id
PHC hashes and SHA-256 token digests; `mail_indexer_role` has zero access):

```sql
SELECT u.id AS user_id, u.display_name, u.disabled_at AS user_disabled_at,
       wc.login_name, wc.disabled_at AS web_disabled_at,
       count(s.token_hash) FILTER (WHERE s.expires_at > now()) AS active_sessions
FROM users u
LEFT JOIN web_credentials wc ON wc.user_id = u.id
LEFT JOIN http_sessions s ON s.user_id = u.id
GROUP BY u.id, u.display_name, u.disabled_at, wc.login_name, wc.disabled_at
ORDER BY u.id;
```

Inspect active vs. expired session age without exposing tokens:

```sql
SELECT user_id, created_at, expires_at, last_seen_at
FROM http_sessions ORDER BY last_seen_at DESC LIMIT 20;
```

To lock a user's web access or revoke sessions immediately:

```sh
docker compose -f deploy/docker-compose.yml exec nestor /nestor auth revoke-sessions 1
docker compose -f deploy/docker-compose.yml exec nestor /nestor auth disable 1
```

## Reading the logs

Logs are JSON lines. All lines for one message or HTTP request share a `request_id` and `user_id`
(once authenticated), and they never contain message text, conversation titles or previews,
`last_turn_error` text, `thread_key` values, passwords, cookies, or session tokens. HTTP access
logs record `method`, static `route` pattern, `status`, and `latency_ms`; background `'app'`
workers emit `origin_request_id`, `turn_id`, `conversation_id`, and `purpose` (`chat` or `title`);
auth events record `event` (`login_ok`, `login_failed`,
`login_rate_limited`, `login_shed`, `logout`, `session_rejected`) and bounded `reason` codes;
`sandboxd` `/extract-pdf` logs record content-free `request_id`, `caller`, `queue_wait_ms`, and
`oom_killed` status (`exit_code == 137`) without attachment bytes or text. To
follow one message or HTTP request:

```sh
docker compose -f deploy/docker-compose.yml logs nestor | grep '"request_id":"THE_ID"'
```

## Manual smoke test

1. `docker compose -f deploy/docker-compose.yml ps` shows `postgres` and `litellm` as healthy,
   and `nestor`, `mail-indexer`, `mcp-timezone`, `mcp-google-contacts`, and `sandboxd` as running
   (assuming `CREDENTIALS_KEY` is set and `nestor db provision-mail-indexer` has been run).
2. `docker compose -f deploy/docker-compose.yml logs nestor` shows `nestor started`, with no
   secret in the output and no `telegram poll failed` lines.
3. From an allowlisted account, send the bot "hello" and get a reply. The logs show
   `message received`, `model call finished` and `reply sent` with the same `request_id`.
4. The first query above shows one new row with status `ok`, non-zero latency and token counts.
   `cost_usd` should be filled in; if it is null, the proxy reported no cost for that model.
5. Send "my code word is falcon", then "what is my code word?". The reply knows it.
6. Restart with `docker compose -f deploy/docker-compose.yml restart nestor` and ask again. It
   still knows.
7. Send `/new`, then ask again. It no longer knows.
8. Send a voice message. You get the text-only notice and no new `model_calls` row.
9. From an account not on the allowlist, message the bot. Nothing comes back, and the logs show
   `ignored message from unknown sender`.
10. The logs show `mcp tool waiting for approval` for `get_time` and `convert_time`, and with
    `ADMIN_USER_ID` set you get one batched Telegram summary listing both names. Ask "what time
    is it in Tokyo?".
    The reply may well be right: every request carries the clock and your time zone, and the
    demo `current_time` tool answers too when enabled. Judge by the tool calls, not the reply:
    `SELECT started_at, tool_name, status FROM tool_calls ORDER BY started_at DESC LIMIT 5;`
    (in the [database shell](#querying-the-call-and-audit-tables)) shows no `timezone__` row.
11. Review and approve both tools interactively (see [MCP servers](configuration.md#mcp-servers)).
    Within a minute the logs show `mcp tools enabled` with both names. Ask again. The same
    query now shows a `timezone__get_time` (or `timezone__convert_time`) row with status
    `executed`.
12. `docker compose -f deploy/docker-compose.yml stop mcp-timezone`, then ask "what time is it?".
    Nestor still answers (from the clock in its prompt), and the logs show
    `mcp server stopped answering` ([`internal/mcp/health.go`](../internal/mcp/health.go)). Start it
    again and the tools come back without a restart.

## MCP server isolation check

Offline MCP server containers (`mcp-timezone`) sit on the internal `mcp` network (`internal: true`,
no route out, and joined by neither Postgres nor LiteLLM), while egress-capable MCP proxies
(`mcp-google-contacts`) sit on the dedicated non-internal `mcp-egress` network shared exclusively
with `nestor` (outbound HTTPS to upstream APIs, read-only rootfs, user `65532:65532`,
`cap_drop: [ALL]`, zero secret env vars; see [`deploy/docker-compose.yml`](../deploy/docker-compose.yml)).
`go test ./deploy/` ([`deploy/compose_test.go`](../deploy/compose_test.go)) verifies `mcp`, `mcp-egress`,
`tailscale` / `caddy` / `web` internal network isolation (`TestMCPServersIsolated`,
`TestMCPEgressServersIsolated`, `TestTailscaleSidecarAndCaddyIsolated`,
`TestNestorHTTPConfigScopedAndZeroPublishedPorts`, `TestTitleModelScopedToNestor`,
`TestComposeConfigValid`, `TestComposeConfigValidAndMemoryLimits`, and
`TestSystemPromptWithin4096Bytes`), as well as `sandboxd`,
`mail-indexer`, secret scoping, LiteLLM `web-search`, system prompt, and briefings isolation. If the
Web UI is unreachable over Tailscale or TLS handshakes fail, inspect
`docker compose -f deploy/docker-compose.yml logs tailscale` and
`docker compose -f deploy/docker-compose.yml logs caddy` to verify node enrollment (`TS_AUTHKEY` or
the interactive login URL in `tailscale` logs), host `/dev/net/tun` availability, and that MagicDNS
and HTTPS Certificates are enabled in Tailscale DNS (and that the exit-node route is approved in the
Tailscale admin console if using exit-node routing). To check the offline `mcp` network on a running stack, start a throwaway
container on that network (the server images have no shell):

```sh
docker run --rm --network nestor_mcp busybox:1.36 sh -c '
for target in "mcp-timezone 8080" "postgres 5432" "1.1.1.1 443"; do
  set -- $target
  if nc -z -w 3 "$1" "$2" 2>/dev/null; then echo "REACHABLE   $1:$2"; else echo "unreachable $1:$2"; fi
done'
```

Expected: `mcp-timezone:8080` reachable, `postgres:5432` and `1.1.1.1:443` unreachable. Then
`docker inspect nestor-mcp-timezone-1 --format '{{.Config.User}} {{.HostConfig.ReadonlyRootfs}}'`
(and the same check for `nestor-mcp-google-contacts-1`) prints `65532:65532 true`.
