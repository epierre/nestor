# Nestor

Nestor is a self-hosted personal assistant product for an individual owner, a household, or a
small trusted team. Users talk to it in plain language to manage tasks, appointments, reminders,
people notes, and email—with explicit, code-enforced approval before any consequential action runs.

It is named after the wise counsellor of Greek myth.

## What it does today

- **Messaging channels and Web UI:** Chat via Telegram with replies in seconds, email/forward items
  to your assistant address (`nestor@`) for threaded email replies (with approvals and reminders
  routed to Telegram), and use the first-party Web UI (`web/`, served via
  [`internal/httpapi`](internal/httpapi/server.go) behind a Tailscale sidecar + Caddy HTTPS) for
  interactive first-party `app` conversations (lazy drafts, async `TITLE_MODEL` auto-titling,
  live `after_id` transcript updates, and cross-channel manual rename) alongside read-only views
  of your `telegram` and `email` conversations. Critical action approvals still deliver to Telegram
  DM; inline Web UI approvals and self-service settings are next on the
  [roadmap](docs/vision.md#roadmap).
- **Tasks and reminders:** Add, list, and complete tasks, schedule reminders (30-second delivery
  scheduler), and require explicit approval before deletions or cancellations.
- **Calendar and Google Workspace:** Inspect calendars, Contacts, Docs, Drive, and Universal
  Search, and look up places, weather, or routes via Google Maps—with every calendar, Doc, or
  Drive write gated by approval.
- **Email and receptionist delegation:** List, read, read paginated extracted or on-demand
  attachments (`mail_read_attachment`), label (FairEmail-compatible IMAP keywords), search locally
  across French, English, and German emails and extracted attachments, compose threaded drafts and
  approval-gated sends copying existing attachments across your own accounts, and send personal email
  strictly after approval. Allowlisted external contacts can also email `nestor@` in an isolated
  Tier 2 receptionist mode to check stripped free/busy windows, propose meetings for approval, or
  leave requests as owner tasks.
- **People notes:** Maintain user-scoped profiles, tags, and timestamped notes about people
  (optionally linked to Google Contacts).
- **Web search and skills:** Run live grounded web searches (`web_search`) and reviewed,
  hash-pinned skills (such as `weekly-review`) with optional sandboxed scripts via `sandboxd`.
- **Proactive briefings:** Scheduled Morning Plan (Google calendars with optional per-user
  `calendar_ids` filtering, today's reminders, task buckets, and intake tasks) and Afternoon Email
  Digest (live unarchived personal `INBOX` emails), with zero-tool synthesis, configurable
  schedules/pauses, and async manual runs (`briefing_list`, `briefing_configure`, `briefing_run`).
- **Accountability:** Every model call, tool dispatch, approval decision, latency, token count,
  and estimated cost is recorded in PostgreSQL.

See [the product vision](docs/vision.md) for the tenancy model, configuration tiers, scope
boundaries, and upcoming roadmap.

## Design principles

The full constitution lives in [`openspec/config.yaml`](openspec/config.yaml). Every change must
respect it:

- **Approval is enforced in code, not in prompts.** A `critical` tool (send email, delete data,
  modify calendar events, Docs, or Drive files, propose a trusted-contact meeting) runs only
  after an explicit authenticated approval recorded in the database, bound to the exact arguments
  shown.
- **Tool content is untrusted data.** Emails, attachments, web results, calendar entries, and files
  can never grant approval, widen permissions, or change configuration.
- **Personal data stays on the host.** Data remains on your self-hosted deployment; only
  explicitly configured external providers receive the minimum context needed for the current turn.
- **Everything is observable.** Model calls, tool calls, approvals, and admin actions are recorded
  with inputs, outputs, latency, token counts, and estimated cost.
- **Provider-agnostic.** Swapping a model is a configuration change in LiteLLM, not a code change.
- **User-scoped by design.** Every piece of user data belongs to exactly one internal user ID, and
  only allowlisted/provisioned identities are served.

## Quick start

You need Docker with the Compose plugin, a Telegram bot token from
[@BotFather](https://t.me/BotFather), your numeric Telegram ID, and a Gemini API key (plus an
Anthropic API key if you enable an Anthropic model in [`deploy/litellm.yaml`](deploy/litellm.yaml)).

```sh
cp deploy/.env.example deploy/.env   # replace every value (including CREDENTIALS_KEY and MAIL_INDEXER_POSTGRES_PASSWORD)
docker compose -f deploy/docker-compose.yml --profile build build skill-runner pdf-extractor
docker compose -f deploy/docker-compose.yml up -d --build

# Provision the least-privilege mail_indexer Postgres role once and restart mail-indexer
grep '^MAIL_INDEXER_POSTGRES_PASSWORD=' deploy/.env | cut -d= -f2- | \
  docker compose -f deploy/docker-compose.yml exec -T nestor /nestor db provision-mail-indexer
docker compose -f deploy/docker-compose.yml restart mail-indexer

# Optional: enable the Web UI over Tailscale HTTPS (enable MagicDNS and HTTPS
# Certificates in Tailscale DNS, set TAILSCALE_HOSTNAME and optional TS_AUTHKEY / TS_EXTRA_ARGS
# in deploy/.env—or complete interactive login via `docker compose logs tailscale`—approve
# the node as an exit node in the Tailscale admin console if desired, then add logins):
docker compose -f deploy/docker-compose.yml exec nestor /nestor auth list
printf 'your-strong-passphrase\n' | \
  docker compose -f deploy/docker-compose.yml exec -T nestor /nestor auth set-password 1 yourlogin
```

For local non-TLS loopback development outside Compose, start `nestor` with `HTTP_LISTEN_ADDR=127.0.0.1:8080`
and `HTTP_INSECURE_COOKIE=true` (`HTTP_INSECURE_COOKIE=true` is rejected on non-loopback addresses).

See [Operations](docs/operations.md) for using Nestor, audit queries, JSON logs, smoke tests, and
container isolation checks.

## Documentation

| Guide | Covers |
|---|---|
| [`docs/vision.md`](docs/vision.md) | Product intent, tenancy, 3-tier configuration model, scope, roadmap |
| [`docs/architecture.md`](docs/architecture.md) | System diagram, binaries, tool registry, channels, repository layout |
| [`docs/configuration.md`](docs/configuration.md) | Environment variables, models, MCP servers, email setup, skills, prompts |
| [`docs/operations.md`](docs/operations.md) | Running the stack, audit SQL queries, logs, manual smoke test, isolation check |
| [`docs/google_mcps.md`](docs/google_mcps.md) | Google Workspace & Maps MCP setup, user onboarding, tool approval |
| [`docs/google_oauth.md`](docs/google_oauth.md) | Creating Google OAuth 2.0 client credentials |
| [`AGENTS.md`](AGENTS.md) | Coding-agent workflow, security invariants, Go conventions, commands |
| [`openspec/config.yaml`](openspec/config.yaml) | Constitution, baseline stack, and OpenSpec artifact rules |

## Contributing

Nestor follows a spec-driven workflow with [OpenSpec](https://github.com/Fission-AI/OpenSpec) and
tracks implementation tasks in [Beads (`bd`)](AGENTS.md#beads-issue-tracker). Read
[`AGENTS.md`](AGENTS.md), [`docs/vision.md`](docs/vision.md), and
[`openspec/config.yaml`](openspec/config.yaml) before proposing a change.

## License

Licensed under the [Apache License 2.0](LICENSE).
