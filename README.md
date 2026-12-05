# Nestor

Nestor is a self-hosted personal assistant that one person talks to in plain language. It
manages tasks, appointments, reminders, people notes, and email, gets better the more it is used,
and never takes a consequential action without explicit approval.

It is named after the unflappable, discreet butler of the Tintin stories (and the wise
counsellor of Greek myth). It is also a learning project: understanding how agents are built,
hosted and evaluated matters as much as the end result.

> **Status: active single-user v1 implementation.** Implemented and running: Telegram chat and the
> `nestor@` email channel (owner intake and isolated Tier 2 trusted-contact receptionist), the
> agent loop with a reviewed persona prompt ([`config/system_prompt.md`](config/system_prompt.md))
> and local `TIMEZONE` clock context, PostgreSQL persistence and call/tool audit logging, hardened
> inline approval cards (conversational edits, UTF-16 preview bounds, stale-approval notices),
> tasks and reminders (30-second scheduler), grounded `web_search`, user-scoped people profiles,
> tags, and notes, full 4-slice email (IMAP/SMTP tools, `mail-indexer` local FR/EN/DE search with
> attachment extraction, `nestor@` intake, and trusted-contact delegation), MCP servers (local
> `timezone`, remote Google Maps and Google Workspace over OAuth 2.0, pinned tool descriptions,
> and scoped form elicitation for approved critical tools), reviewed/pinned skills with
> `sandboxd`, and scheduled proactive briefings (Morning Plan + Afternoon Email Digest). Still
> planned: model routing and budget alerts (`add-model-routing`), general owner memory
> (`add-owner-memory`), and multi-user household onboarding (`add-household-users`).

## What it does

**Available today:**
- **Chat from your phone or email:** message Nestor on Telegram and get a reply within seconds, or
  email/forward items to your assistant address (`nestor@`) for threaded email replies (with
  approvals and reminders always routed to Telegram).
- **Tasks and reminders:** add, list, and complete tasks, ask to be reminded at a time, and
  approve deletions or cancellations before they happen.
- **Calendar and Google Workspace:** check your calendar, Contacts, Docs, Drive, and Universal
  Search, and look up places, weather, or routes via Google Maps—with every calendar, Doc, or
  Drive write gated by Telegram approval.
- **Email and receptionist delegation:** list, read, label (FairEmail-compatible IMAP keywords),
  search locally across French, English, and German emails and extracted attachments, compose
  threaded drafts, and send personal email strictly after Telegram approval. Allowlisted external
  contacts can also email `nestor@` in an isolated receptionist mode to check stripped free/busy
  windows, propose meetings for your approval, or leave requests as owner tasks.
- **People notes:** keep user-scoped profiles, tags, and timestamped notes about people
  (optionally linked to Google Contacts).
- **Web search and skills:** run live grounded web searches (`web_search`) and reviewed,
  hash-pinned skills (such as `weekly-review`) with optional sandboxed scripts.
- **Proactive briefings:** scheduled Morning Plan (Google calendars—all calendars by default, or
  an explicit per-user morning `calendar_ids` allowlist configured via `briefing_configure` to
  bypass `list_calendars` when specific calendars are wanted or other calendars have
  DLP/grounding restrictions; clear back to all calendars with `[]`—today's reminders,
  overdue/next-3-days/undated tasks, and trusted-contact intake tasks) and Afternoon Email Digest
  (live unarchived personal `INBOX` emails addressed to your email addresses), delivered to your
  active Telegram conversation with zero-tool synthesis, configurable schedules/pauses/calendar
  filters, and async manual runs (`briefing_list`, `briefing_configure`, `briefing_run`).
- **Accountability:** inspect every model call, tool call, approval decision, latency, token
  count, and estimated cost in PostgreSQL.

**Planned:**
- **Model routing and budgets:** automatic tier selection, fallbacks, and monthly spend alerts.
- **General owner memory:** long-term preference learning and episodic recall with review,
  correction, and deletion commands.

v1 serves one person. The design leaves room for a few trusted people on the same host (a
household), with their data, approvals, credentials and costs fully separate. A public service
is not a goal. See [the vision](docs/vision.md) for the full scope and what is out of scope.

## Design principles

The full constitution is in [`openspec/config.yaml`](openspec/config.yaml). Every change must
respect it. The principles that shape the system most:

- **Approval is enforced in code, not in prompts.** A `critical` tool (send email, delete data,
  create/update/delete calendar events, Docs, or Drive files, propose a trusted-contact meeting)
  runs only after an approval recorded in the database. That approval can only come from the
  user's own tap on a Telegram button, bound to the exact arguments shown.
- **Tool content is untrusted data.** Emails, attachments, web results, calendar entries and files
  can never grant approval, widen permissions or change configuration.
- **Personal data stays on the host.** Only model requests leave the box, and they carry only
  what the current turn needs.
- **Everything is observable.** Every model call and tool call is recorded with inputs, outputs,
  latency, token counts and estimated cost.
- **Provider-agnostic.** Swapping a model is a config change, not a code change.
- **User-scoped by design.** Every piece of user data belongs to exactly one user ID, and only
  allowlisted identities are served.

## Architecture

```mermaid
flowchart LR
    telegram["Telegram"] -->|long poll| channel["channel"]
    channel --> agent["agent"]
    agent -->|reply| channel

    agent --> model_client["model client"] --> litellm["LiteLLM"] --> providers["providers"]
    agent --> tools["tool registry"] --> approval["approval gate"]
    agent --> mcp["MCP servers (timezone, Google Maps & Workspace)"]

    agent --> store[("store (PostgreSQL + unaccent/pg_trgm)")]
    store -.->|LISTEN| agent
    agent --> sandboxd["sandboxd"] --> runners["skill-runner / pdf-extractor"]

    imap["IMAP mailboxes"] -->|sync & IDLE| mail_indexer["mail-indexer"]
    mail_indexer -->|index & NOTIFY| store
    mail_indexer -->|PDF extract| sandboxd
```

- **Binaries:** static Go binaries built in Compose: [`cmd/nestor`](cmd/nestor/main.go) (assistant
  daemon and admin CLI), [`cmd/mail-indexer`](cmd/mail-indexer/main.go) (least-privilege IMAP
  sync/IDLE and attachment extractor), [`cmd/mcp-timezone`](cmd/mcp-timezone/main.go) (reference
  MCP server), and [`cmd/sandboxd`](cmd/sandboxd/main.go) (container sandbox sidecar), with shared
  packages under `internal/`.
- **Models:** cloud providers only, reached through a LiteLLM proxy
  ([`deploy/litellm.yaml`](deploy/litellm.yaml)). Code uses the aliases `cheap` (Gemini Flash),
  `strong` (Gemini 4 Hydrogen), and `web-search` (grounded search; all swappable in LiteLLM
  config), never provider model IDs.
- **Storage:** PostgreSQL (with `pgvector` available for later memory work, `unaccent` and
  `pg_trgm` for multilingual local mail/attachment search, and a least-privilege `mail_indexer`
  role restricted via security-barrier views).
- **Tools:** a Go registry where every tool declares a risk level: `read`, `reversible` or
  `critical`. Always registered: tasks (`task_add`, `task_list`, `task_complete`, `task_delete`),
  reminders (`reminder_add`, `reminder_list`, `reminder_cancel`), grounded search (`web_search`),
  people notes (`people_search`, `person_get`, `people_list_tags`, `person_save`,
  `person_add_note`, `person_delete_note`, `person_tag`, `person_delete`), user-scoped email tools
  (`mail_list_accounts`, `mail_list`, `mail_read`, `mail_search`, `mail_update_labels`,
  `mail_create_draft`, `mail_send`), proactive-briefing tools (`briefing_list`,
  `briefing_configure`, `briefing_run`), and skill tools (`load_skill`, `read_skill_file`,
  `run_skill_script`). Isolated Tier 2 receptionist turns get a separate, dedicated registry
  (`calendar_free_busy`, `propose_trusted_meeting`, `intake_add_request`, `nestor_reply_thread`).
  Demo tools (`current_time`, `notify_self`) are gated behind `ENABLE_DEMO_TOOLS`. Reviewed MCP
  servers in [`config/mcp.yaml`](config/mcp.yaml) (`timezone`, `google-maps`, `google-contacts`,
  `google-calendar`, `google-docs`, `google-drive`, `google-workspace-search`) register namespaced
  `<server>__<tool>` tools once pinned.
- **Interface:** a Telegram bot using long polling (no inbound ports), plus the `nestor@` assistant
  email channel (DKIM-verified owner intake and allowlisted trusted-contact threads; email replies
  go in-thread while approvals and reminders always route to Telegram). Remote admin goes through
  Tailscale.
- **Host:** an Intel N100 mini PC running Docker Compose, with the whole stack under about
  4 GB of RAM.

## Roadmap

Each step is an OpenSpec change, delivered as a thin vertical slice that runs end to end.

| # | Change | Scope | Status |
|---|---|---|---|
| 1 | [`add-chat-foundation`](openspec/changes/archive/2026-11-14-add-chat-foundation/) | Telegram chat, agent loop, persistence, call logging | Done |
| 2 | [`add-tool-approval-gate`](openspec/changes/archive/2026-11-14-add-tool-approval-gate/) | Tool registry, risk levels, approve/reject cards, conversational edits ([`add-stale-approval-notices`](openspec/changes/archive/2026-11-15-add-stale-approval-notices/), [`refine-context-and-approvals`](openspec/changes/archive/2026-11-15-refine-context-and-approvals/), [`harden-approval-previews`](openspec/changes/archive/2026-11-23-harden-approval-previews/)) | Done |
| 3 | [`add-tasks-and-reminders`](openspec/changes/archive/2026-11-15-add-tasks-and-reminders/) | First real tools (tasks, reminders) plus the 30s delivery scheduler | Done |
| 4 | `add-model-routing` | Model tiers, fallbacks, cost tracking, budget alerts | Planned |
| 5 | [`add-google-workspace-mcp`](openspec/changes/archive/2026-11-24-add-google-workspace-mcp/) | Google Calendar, Contacts, Docs, Drive, and Search over per-user OAuth 2.0 MCP (replaces native `add-calendar`) | Done |
| 6 | [`add-email-*`](openspec/changes/archive/2026-11-30-add-email-core/) | IMAP/SMTP mail tools ([core](openspec/changes/archive/2026-11-30-add-email-core/)), local FR/EN/DE search & attachment extraction ([index](openspec/changes/archive/2026-11-30-add-email-index/)), `nestor@` owner intake ([intake](openspec/changes/archive/2026-11-30-add-email-owner-intake/)), Tier 2 receptionist ([delegation](openspec/changes/archive/2026-11-30-add-email-trusted-delegation/)) | Done |
| 7 | [`add-people-notes`](openspec/changes/archive/2026-11-30-add-people-notes/) / `add-owner-memory` | User-scoped people profiles, tags, and notes (`add-people-notes`: Done); general profile facts & episodic recall (`add-owner-memory`: Planned) | Partial |
| 8 | `add-proactive-briefings` | Morning summary, important-mail alerts | Planned |
| 9 | [`add-mcp-servers`](openspec/changes/archive/2026-11-23-add-mcp-servers/) | Third-party/remote MCP tools with configured risk levels, pinned descriptions, shared API keys ([`add-google-maps-mcp`](openspec/changes/archive/2026-11-24-add-google-maps-mcp/)), and form elicitation ([`add-mcp-form-elicitation`](openspec/changes/archive/2026-12-01-add-mcp-form-elicitation/)) | Done |
| 10 | [`add-skills`](openspec/changes/archive/2026-11-23-add-skills/) | Reviewed, pinned skills, optional sandboxed scripts | Done |
| 11 | `add-household-users` | (Later, optional) further users, per-user budgets | Planned |
| — | [`add-web-search`](openspec/changes/archive/2026-11-26-add-web-search/) | Grounded `web_search` tool with URL citations via `WEB_SEARCH_MODEL` | Done |
| — | [`add-persona-prompt`](openspec/changes/archive/2026-11-28-add-persona-prompt/) | Reviewed `config/system_prompt.md` mounted read-only via `SYSTEM_PROMPT_FILE` | Done |

## Repository layout

```
cmd/nestor/          Assistant daemon and admin CLI (credentials, db, mcp, skills)
cmd/mail-indexer/    Least-privilege IMAP IDLE/sync worker and text attachment indexer
cmd/mcp-timezone/    Reference MCP server: read-only time zone tools
cmd/sandboxd/        Sidecar that runs skill scripts and pdftotext in networkless containers
config/system_prompt.md  Reviewed base persona and purpose system prompt (UTF-8, <= 4096 bytes)
config/mcp.yaml      MCP servers Nestor may use, with the risk of each allowlisted tool
config/skills.yaml   Reviewed skills, their pinned hashes and the users who get them
skills/              Skill folders (SKILL.md plus reference files), one per skill
internal/            Application packages
evals/               On-demand real-model evaluation suites (-tags eval)
deploy/              Docker Compose stack and LiteLLM configuration
docs/                Product vision (vision.md) and Google MCP/OAuth setup guides
openspec/config.yaml Stack, constitution, code conventions and spec rules
openspec/specs/      Living specifications of implemented capabilities
openspec/changes/    Archived (and any active) OpenSpec changes; tasks are tracked in Beads (bd)
```

## Running the stack

You need Docker with the Compose plugin, a Telegram bot token from
[@BotFather](https://t.me/BotFather), your numeric Telegram ID, and a Gemini API key (plus an
Anthropic API key only if you enable an Anthropic model in [`deploy/litellm.yaml`](deploy/litellm.yaml)).

```sh
cp deploy/.env.example deploy/.env   # then replace every value (including CREDENTIALS_KEY and MAIL_INDEXER_POSTGRES_PASSWORD)
docker compose -f deploy/docker-compose.yml --profile build build skill-runner pdf-extractor
docker compose -f deploy/docker-compose.yml up -d --build
```

Because `mail-indexer` connects to PostgreSQL with a dedicated least-privilege `mail_indexer`
role, provision that database role once from `MAIL_INDEXER_POSTGRES_PASSWORD` (read via stdin)
after Postgres and Nestor are up, then restart `mail-indexer`:

```sh
grep '^MAIL_INDEXER_POSTGRES_PASSWORD=' deploy/.env | cut -d= -f2- | \
  docker compose -f deploy/docker-compose.yml exec -T nestor /nestor db provision-mail-indexer
docker compose -f deploy/docker-compose.yml restart mail-indexer
```

Nestor applies database migrations and syncs the allowlist each time it starts. Neither
`skill-runner` nor `pdf-extractor` is started by Compose directly: `sandboxd`, the only service
given the Docker socket, starts one throwaway container per run with no network (used by
`nestor` for skill scripts and by `mail-indexer` for isolated `pdftotext` PDF extraction).

### Environment variables

Set these in `deploy/.env`, which git ignores (validated by [`internal/config/config.go`](internal/config/config.go) and [`cmd/mail-indexer/main.go`](cmd/mail-indexer/main.go)).

| Variable | Required | Meaning |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | Yes | The bot's token |
| `ALLOWED_TELEGRAM_USERS` | Yes | Comma-separated `telegram_id:display_name` pairs. Only these people are served; removing one disables them and keeps their data |
| `POSTGRES_PASSWORD` | Yes | Database password, also used inside a URL, so keep it URL-safe |
| `MAIL_INDEXER_POSTGRES_PASSWORD` | Yes (Compose) | Password for the least-privilege `mail_indexer` Postgres role, provisioned via `nestor db provision-mail-indexer` |
| `LITELLM_MASTER_KEY` | Yes | Key Nestor uses to reach the LiteLLM proxy. Must start with `sk-` |
| `GEMINI_API_KEY` | Yes | Provider key for the `cheap`, `strong`, and `web-search` aliases in `deploy/litellm.yaml`. Stays inside the LiteLLM container |
| `ANTHROPIC_API_KEY` | No | Optional provider key if an Anthropic model is enabled in `deploy/litellm.yaml`. Stays inside the LiteLLM container |
| `SYSTEM_PROMPT_FILE` | Yes (bot daemon) | Path to the reviewed UTF-8 system prompt file (`<= 4096` bytes). Set by `docker-compose.yml`, which mounts [`config/system_prompt.md`](config/system_prompt.md) read-only. CLI subcommands (`credentials`, `db`, `mcp`, `skills`) do not require it |
| `CREDENTIALS_KEY` | Yes (`mail-indexer`) | Base64 of 32 random bytes (`openssl rand -base64 32`) that encrypts per-user mail, Google OAuth, and MCP credentials. Required by `mail-indexer` and needed by `nestor` to enable mail tools, intake, and credential CLI commands |
| `LLM_MODEL` | No | Model alias to use. Default `cheap` |
| `WEB_SEARCH_MODEL` | No | Model alias used by the `web_search` tool. Default `web-search` |
| `HISTORY_LIMIT` | No | Messages of the conversation sent to the model. Default `30` |
| `MAX_LOOP_ITERATIONS` | No | Model calls allowed for one message. Default `8` |
| `ENABLE_DEMO_TOOLS` | No | Register `current_time` and `notify_self` demo tools. Default `false` |
| `APPROVAL_TTL` | No | How long a proposed critical action waits for a tap before expiring. Default `24h` |
| `APPROVAL_STALE_AFTER` | No | How long an approved action may run before a sweep marks its outcome unknown and notifies the owner. Default `5m` |
| `MAIL_INTAKE_SWEEP_INTERVAL` | No | Fallback sweep interval for `email_inbox_events`. Default `30s` |
| `MAIL_SYNC_INTERVAL` | No | `mail-indexer` incremental IMAP sync interval. Default `2m` |
| `MAIL_SYNC_BATCH_SIZE` | No | Messages indexed per batch in `mail-indexer`. Default `50` |
| `MAIL_FLAG_REFRESH_INTERVAL` | No | How often `mail-indexer` refreshes flags/expunges when `CONDSTORE` is unavailable. Default `15m` |
| `MAIL_IDLE_CYCLE_INTERVAL` | No | IMAP `IDLE` watcher renewal cycle on `assistant` `INBOX` (`<= 29m`). Default `20m` |
| `TIMEZONE` | No | IANA timezone for local clock context, tasks and reminders. Default `Europe/Zurich` |
| `MCP_CONFIG` | No | Path of the reviewed `mcp.yaml`. Set by `docker-compose.yml`, which mounts [`config/mcp.yaml`](config/mcp.yaml). Unset: no MCP servers |
| `SKILLS_CONFIG` | No | Path of the reviewed `skills.yaml`. Set by `docker-compose.yml`, which mounts [`config/skills.yaml`](config/skills.yaml). Unset: no skills |
| `SKILLS_DIR` | With `SKILLS_CONFIG` | Folder with one subfolder per skill. Set by `docker-compose.yml`, which mounts [`skills/`](skills/) read-only |
| `SANDBOXD_URL` | No | Where `nestor` (skill scripts) and `mail-indexer` (PDF extraction) reach `sandboxd`; must be an `http` URL to an internal host. Set by `docker-compose.yml` to `http://sandboxd:8080` |
| `ADMIN_USER_ID` | No | Internal user ID (not a Telegram ID) who receives operational alerts, such as an MCP tool waiting for `nestor mcp approve`. Unset: alerts are only logged |
| `GOOGLE_MAPS_API_KEY` | No | Optional API key for the `google-maps` MCP server in `config/mcp.yaml`. Unset: only `google-maps` is disabled |
| `GOOGLE_OAUTH_CLIENT_ID` | No | Optional Google OAuth 2.0 client ID for the Google Workspace MCP servers. Unset: Workspace MCP servers are disabled |
| `GOOGLE_OAUTH_CLIENT_SECRET` | No | Optional Google OAuth 2.0 client secret paired with `GOOGLE_OAUTH_CLIENT_ID` |
| `BRIEFINGS_DIR` | No | Directory containing reviewed `morning.md` and `afternoon.md` prompts (mounted read-only at `/etc/nestor/briefings` on `nestor` in Compose). Unset: briefing scheduler disabled |
| `BRIEFING_MODEL` | No | LiteLLM alias used for briefing synthesis (default: `LLM_MODEL` / `cheap`) |
| `BRIEFING_SYNTHESIS_TIMEOUT` | No | Per-request timeout for briefing synthesis model calls (default `60s`) |
| `BRIEFING_TICK_INTERVAL` | No | Scheduler tick interval for proactive briefings (default `30s`) |

### Using the bot

Send it a text message on Telegram (or email your configured `nestor@` assistant address) to chat,
manage tasks, set reminders, search the web, save people notes, read/draft/search email, inspect
Google Workspace/Maps, or run skills such as `weekly-review`. Critical actions (`task_delete`,
`reminder_cancel`, `person_delete`, `mail_send`, Workspace write tools `create_event`,
`update_event`, `delete_event`, `respond_to_event`, `update_doc`, `create_file`, `copy_file`,
`propose_trusted_meeting`, and `notify_self` when `ENABLE_DEMO_TOOLS=true`) always post an
inline Telegram approval card with **Approve** and **Reject** buttons; replying in chat to adjust
the request supersedes the earlier proposal with a fresh card. `/new` starts a fresh Telegram
conversation without clearing email threads. Other Telegram message types get a short notice, and
messages from anyone not on the allowlist are ignored and logged.

### Querying the call and audit tables

Every model request is a row in `model_calls` (with its request and response bodies; a retried
request is two rows), tool dispatches are recorded in `tool_calls`, and approval proposals and
outcomes live in `pending_actions`. User state and integrations are stored in `tasks`,
`reminders`, `people`, `person_tags`, `person_notes`, `mail_accounts`, `mail_send_log`,
`email_sync_state`, `email_messages`, `email_attachments`, `email_inbox_events`,
`trusted_email_contacts`, `trusted_contact_send_log`, `briefing_schedules`, `briefing_runs`,
`briefing_mail_cursors`, `user_credentials`, and `mcp_tool_pins`.
Open a database shell with:

```sh
docker compose -f deploy/docker-compose.yml exec postgres psql -U nestor nestor
```

The latest calls:

```sql
SELECT started_at, user_id, model, status, latency_ms, prompt_tokens, completion_tokens, cost_usd, error
FROM model_calls ORDER BY started_at DESC LIMIT 20;
```

What each user has spent. `cost_usd` is null when the proxy reports no cost, so this total can be
an underestimate; the last column shows how many calls it leaves out:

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

### Reading the logs

Logs are JSON lines. All lines for one message share a `request_id` and `user_id`, and they never
contain message text. To follow one message:

```sh
docker compose -f deploy/docker-compose.yml logs nestor | grep '"request_id":"THE_ID"'
```

### Manual smoke test

1. `docker compose -f deploy/docker-compose.yml ps` shows `postgres` and `litellm` as healthy,
   and `nestor`, `mail-indexer`, `mcp-timezone`, and `sandboxd` as running (assuming
   `CREDENTIALS_KEY` is set and `nestor db provision-mail-indexer` has been run).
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
11. Review and approve both tools interactively (see [MCP servers](#mcp-servers)). Within a minute
    the logs show `mcp tools enabled` with both names. Ask again. The same query now shows a
    `timezone__get_time` (or `timezone__convert_time`) row with status `executed`.
12. `docker compose -f deploy/docker-compose.yml stop mcp-timezone`, then ask "what time is it?".
    Nestor still answers (from the clock in its prompt), and the logs show
    `mcp server stopped answering`. Start it again and the tools come back without a restart.

### MCP servers

[`config/mcp.yaml`](config/mcp.yaml) lists the MCP servers Nestor connects to (`timezone`,
`google-maps`, `google-contacts`, `google-calendar`, `google-docs`, `google-drive`, and
`google-workspace-search`) and the risk of each tool it may use. Every tool stays disabled until
you approve it after reviewing its description and schema; once approved, a tool remains active
using its previously approved pin if its live definition changes until you re-approve or revoke it.
Health checks run on each server's `health_interval` (default 30s; `5m` for Google servers). Set
`ADMIN_USER_ID` to your internal user ID (`SELECT id, display_name FROM users;`) to receive one
batched Telegram summary per server when tools await initial approval or change (plus a one-time
startup resend for any unapproved or drifted pins).

```sh
# Inspect pin states (approved, drifted, unapproved)
docker compose -f deploy/docker-compose.yml exec nestor /nestor mcp status

# Review diffs and confirm [y/N] interactively for one or more tools on a server
docker compose -f deploy/docker-compose.yml exec -it nestor /nestor mcp approve timezone get_time convert_time

# Disable one or more approved tools (takes effect at the next health check or restart)
docker compose -f deploy/docker-compose.yml exec nestor /nestor mcp revoke timezone convert_time
```

Approved updates hot-reload and revocations unregister at the next `health_interval` tick or
daemon restart. For Google Workspace setup, OAuth onboarding (`nestor credentials google-auth <user-id>`), and approving Workspace tools, see
[the Google MCP guide](docs/google_mcps.md) and [the Google OAuth guide](docs/google_oauth.md).
For any other per-user credential, store each user's secret from stdin (never in shell history or
logs):

```sh
docker compose -f deploy/docker-compose.yml exec -T nestor /nestor credentials set 1 todoist_token < token.txt
```

### MCP server isolation check

MCP server containers sit on the internal `mcp` network, which has no route out and which neither
Postgres nor LiteLLM joins. `go test ./deploy/` checks this in the Compose file. To check it on a
running stack, start a throwaway container on that network (the server images have no shell):

```sh
docker run --rm --network nestor_mcp busybox:1.36 sh -c '
for target in "mcp-timezone 8080" "postgres 5432" "1.1.1.1 443"; do
  set -- $target
  if nc -z -w 3 "$1" "$2" 2>/dev/null; then echo "REACHABLE   $1:$2"; else echo "unreachable $1:$2"; fi
done'
```

Expected: `mcp-timezone:8080` reachable, `postgres:5432` and `1.1.1.1:443` unreachable. Then
`docker inspect nestor-mcp-timezone-1 --format '{{.Config.User}} {{.HostConfig.ReadonlyRootfs}}'`
prints `65532:65532 true`.

### Email setup and trusted contacts

Configure personal and assistant (`nestor@`) IMAP/SMTP accounts per internal user ID, store IMAP
and SMTP secrets separately from stdin, verify connectivity, and manage Tier 2 trusted external
contacts:

```sh
# Configure an account and store its split IMAP/SMTP secrets from stdin
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail upsert 1 primary --role personal --address you@example.com
docker compose -f deploy/docker-compose.yml exec -T nestor /nestor credentials mail set-secret 1 primary --kind imap < imap_pass.txt
docker compose -f deploy/docker-compose.yml exec -T nestor /nestor credentials mail set-secret 1 primary --kind smtp < smtp_pass.txt
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail list 1
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail test 1 primary --smtp

# Allowlist a Tier 2 trusted external contact for nestor@ intake
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail-contacts upsert 1 colleague@example.com --name "Colleague"
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail-contacts list 1
```

Other subcommands: `mail delete <user-id> <account>` and `mail-contacts <disable|delete> <user-id> <email>`.

### Skills

Reviewed skills live under [`skills/`](skills/README.md) and are enabled per user in
[`config/skills.yaml`](config/skills.yaml) with pinned content hashes. After reviewing every file
in a skill folder, compute its pin entry with:

```sh
go run ./cmd/nestor skills pin weekly-review
```

Paste the printed entry into `config/skills.yaml`. Any unpinned change disables the skill at load.

## Contributing

Nestor follows a spec-driven workflow with [OpenSpec](https://github.com/Fission-AI/OpenSpec) and
tracks implementation tasks in [Beads (`bd`)](AGENTS.md#beads-issue-tracker). Read
[`AGENTS.md`](AGENTS.md), [`docs/vision.md`](docs/vision.md), and
[`openspec/config.yaml`](openspec/config.yaml) before proposing a change. Each change states which
constitution principles it touches, lists its non-goals, and tracks tasks in `bd` that each name
the test that proves them.

## License

Licensed under the [Apache License 2.0](LICENSE).
