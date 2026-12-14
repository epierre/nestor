# Architecture

Nestor is structured around a channel-agnostic core, strict user scoping, code-enforced approval
gating, and isolated sidecars for untrusted execution and mail indexing.

## System overview

```mermaid
flowchart LR
    browser["Browser (Tailnet HTTPS)"] -->|TLS 1.3 Serve| tailscale["tailscale (sidecar, kernel TUN + exit node)"]
    tailscale -->|HTTP 127.0.0.1:8080| caddy["caddy (shared netns)"]
    caddy -->|HTTP :8080| httpapi["httpapi + httpauth"]
    httpapi -->|embed.FS| web["web/ (vanilla TS SPA)"]
    httpapi -->|conversations & transcripts| store
    httpapi -->|detached 'app' turns| appconv["appconv runner"]
    appconv -->|HandleAppTurn| agent

    telegram["Telegram"] -->|long poll| channel["channel (Telegram)"]
    channel --> agent["agent"]
    agent -->|reply| channel

    imap["IMAP mailboxes"] -->|sync & IDLE| mail_indexer["mail-indexer"]
    mail_indexer -->|index & NOTIFY| store[("store (PostgreSQL + unaccent/pg_trgm)")]
    mail_indexer -->|PDF extract| sandboxd["sandboxd"]

    store -.->|LISTEN email_inbox_events| mailintake["mailintake"]
    mailintake -->|owner thread| agent
    mailintake -->|trusted contact| maildelegation["maildelegation (Tier 2)"]
    mailintake -->|SMTP reply| smtp["SMTP"]
    maildelegation -->|SMTP reply| smtp

    sched["schedulers (reminders, briefings, approval sweeps)"] --> store
    sched -->|notifications & cards| channel
    sched --> model_client["model client"]

    agent --> model_client --> litellm["LiteLLM"] --> providers["providers"]
    maildelegation --> model_client
    agent --> tools["tool registry"] --> approval["approval gate"]
    maildelegation --> approval
    agent --> mcp["MCP servers (timezone, Google Contacts, Maps & Workspace)"]

    agent --> store
    agent --> sandboxd --> runners["skill-runner / pdf-extractor"]
```

## Components

- **Binaries (`cmd/`):** Static Go binaries built in Compose:
  - [`cmd/nestor`](../cmd/nestor/main.go): assistant daemon, optional HTTP API/UI server, and
    admin CLI (`auth`, `credentials`, `db`, `mcp`, `skills`).
  - [`cmd/mail-indexer`](../cmd/mail-indexer/main.go): least-privilege IMAP sync/IDLE worker and
    attachment text extractor.
  - [`cmd/mcp-timezone`](../cmd/mcp-timezone/main.go): reference read-only MCP server for time
    zone lookups.
  - [`cmd/mcp-google-contacts`](../cmd/mcp-google-contacts/main.go): stateless read-only MCP
    proxy wrapping the Google People REST API v1.
  - [`cmd/sandboxd`](../cmd/sandboxd/main.go): sidecar that executes bundled skill scripts and
    streaming `pdftotext` PDF extraction (`POST /extract-pdf`, single-slot gated before streaming
    up to `25 MiB` into container stdin, with content-free `request_id`/`caller`/`queue_wait_ms`/
    `oom_killed` logs) in throwaway networkless containers for `mail-indexer` and `nestor`.
  - Shared packages live under `internal/`.
- **Models:** Cloud LLM providers only, reached through an OpenAI-compatible LiteLLM proxy
  ([`deploy/litellm.yaml`](../deploy/litellm.yaml)). Application code uses logical aliases
  (`cheap`, `strong`, `web-search`—all swappable in LiteLLM config) and never references provider
  model IDs directly.
- **Storage:** PostgreSQL (with `pgvector` available for memory work, `unaccent` and `pg_trgm`
  for multilingual local mail/attachment search, and a least-privilege `mail_indexer` role
  restricted via security-barrier views).
- **Tools and approval gate:** A Go tool registry ([`internal/tools/registry.go`](../internal/tools/registry.go))
  where every tool declares a fixed risk level (`read`, `reversible`, or `critical`). Critical tools
  never execute directly from the agent loop; they create a pending action in PostgreSQL (optionally
  freezing an immutable `ProposalBinder` snapshot in `bound_json` for fail-closed `BoundExecutor`
  re-verification) and run solely from [`internal/approval`](../internal/approval/approval.go) after
  explicit approval by the owning user (executing asynchronously from Telegram inline callbacks with
  graceful shutdown drain).
  - **Built-in owner tools:** tasks ([`internal/tasks`](../internal/tasks/tasks.go): `task_add`,
    `task_list`, `task_complete`, `task_delete`), reminders
    ([`internal/reminders`](../internal/reminders/reminders.go): `reminder_add`, `reminder_list`,
    `reminder_cancel`), grounded search ([`internal/websearch`](../internal/websearch/websearch.go):
    `web_search`), people notes ([`internal/people`](../internal/people/people.go): `people_search`,
    `person_get`, `people_list_tags`, `person_save`, `person_add_note`, `person_delete_note`,
    `person_tag`, `person_delete`), user-scoped email tools
    ([`internal/mail`](../internal/mail/tools.go), [`search_tool.go`](../internal/mail/search_tool.go),
    [`read_attachment_tool.go`](../internal/mail/read_attachment_tool.go):
    `mail_list_accounts`, `mail_list`, `mail_read`, `mail_read_attachment`, `mail_search`,
    `mail_update_labels`, `mail_create_draft`, `mail_send`, with cross-account same-user
    `multipart/mixed` attachment copying up to 10 attachments / `25 MiB` decoded), proactive-briefing tools
    ([`internal/briefings`](../internal/briefings/tools.go): `briefing_list`,
    `briefing_configure`, `briefing_run`), and skill tools
    ([`internal/skills`](../internal/skills/tools.go), [`script.go`](../internal/skills/script.go):
    `load_skill`, `read_skill_file`, `run_skill_script`).
  - **Isolated Tier 2 receptionist registry:** [`internal/maildelegation`](../internal/maildelegation/handler.go)
    runs a separate receptionist `agent.Agent` with its own restricted registry
    ([`internal/maildelegation/tools.go`](../internal/maildelegation/tools.go): `calendar_free_busy`,
    `propose_trusted_meeting`, `intake_add_request`, `nestor_reply_thread`) for allowlisted
    external contacts. `propose_trusted_meeting` is also registered on the primary owner registry in
    [`cmd/nestor/main.go`](../cmd/nestor/main.go) (hidden from normal owner turns by `EnabledFor`)
    so `internal/approval` can execute approved proposals through the shared registry.
  - **Demo tools:** [`internal/tools/demo.go`](../internal/tools/demo.go) (`current_time` and
    `notify_self`, gated behind `ENABLE_DEMO_TOOLS`).
  - **MCP tools:** Reviewed servers in [`config/mcp.yaml`](../config/mcp.yaml) (`timezone`,
    `google-maps`, `google-contacts`, `google-calendar`, `google-docs`, `google-drive`,
    `google-workspace-search`) register namespaced `<server>__<tool>` tools once pinned.
- **Background workers and schedulers:** Started alongside the bot loop in
  [`cmd/nestor/main.go`](../cmd/nestor/main.go):
  - [`reminders.Run`](../internal/reminders/scheduler.go): 30s due-reminder delivery loop.
  - [`briefings.Scheduler`](../internal/briefings/scheduler.go) and
    [`briefings.Runner`](../internal/briefings/runner.go): Morning Plan and Afternoon Email Digest
    synthesis invoking the model client and read tools directly using
    [`config/briefings/`](../config/briefings/).
  - [`approval.RunSweeps`](../internal/approval/approval.go) and
    [`approval.RunCardRetries`](../internal/approval/approval.go): startup and periodic
    stale-approval recovery (`SweepStale`) plus deferred Telegram DM approval-card retry
    sweeps running independently of `CREDENTIALS_KEY`.
  - [`appconv.Runner`](../internal/appconv/runner.go): bounded worker pool (`4` global / `2`
    per-user) running detached `'app'` agent turns (`3m` timeout) and asynchronous zero-tool
    `TITLE_MODEL` refinement (`10s` timeout), drained gracefully before MCP supervisors or
    PostgreSQL shut down.
  - [`mailintake.RunListenerAndSweeper`](../internal/mailintake/listen.go): `LISTEN email_inbox_events`
    for real-time `nestor@` intake wakeups, periodic fallback sweeps, and `approval.RetryUnsentCards`.
- **Interfaces and channels:** [`internal/channel`](../internal/channel/channel.go) is currently
  implemented only by the Telegram bot ([`internal/channel/telegram`](../internal/channel/telegram/telegram.go),
  long polling, no inbound ports), which resolves external identities once at the boundary into
  internal user IDs. Assistant `nestor@` email uses an asynchronous PostgreSQL pipeline instead of
  `internal/channel`: [`cmd/mail-indexer`](../cmd/mail-indexer/main.go) syncs/IDLEs mailboxes and
  emits `NOTIFY email_inbox_events`, [`internal/mailintake`](../internal/mailintake/worker.go) verifies
  DKIM and routes owner threads directly to [`agent.HandleEmailThread`](../internal/agent/agent.go)
  (replying over SMTP via [`internal/mail.Provider`](../internal/mail/provider.go)), and allowlisted
  external contacts are dispatched to the isolated Tier 2 receptionist handler
  ([`internal/maildelegation`](../internal/maildelegation/handler.go)); approvals and reminders
  route to Telegram. A first-party Web UI ([`web/`](../web/embed.go)) backed by
  [`internal/httpapi`](../internal/httpapi/server.go),
  [`internal/httpauth`](../internal/httpauth/auth.go), and
  [`internal/appconv`](../internal/appconv/runner.go) runs alongside Telegram and email,
  resolving `__Host-nestor_session` cookies once at the HTTP middleware boundary into
  `identity.UserID`. It serves interactive first-party `'app'` conversations (lazy creation,
  concurrent-turn `409` gating, incremental `after_id` polling, and async `TITLE_MODEL`
  auto-titling), cross-channel manual renaming, and read-only viewing of `telegram` and `email`
  transcripts (excluding `trusted_email`). Critical action approvals remain routed exclusively
  to Telegram DM; inline Web UI approvals remain planned in [`docs/vision.md`](vision.md).
- **Hosting and isolation:** Runs on Linux via Docker Compose (~4 GB RAM baseline for the core
  stack; [`deploy/docker-compose.yml`](../deploy/docker-compose.yml)) with zero published host ports
  across every service, isolated internal networks (`database`, `mcp`, `sandbox`, and `web` shared
  solely between `nestor` and `tailscale`), a dedicated `mcp-egress` network for outbound-capable
  MCP proxies (`mcp-google-contacts`), an isolated `tailscale` sidecar on `tailscale-egress` +
  `web` (`TS_USERSPACE=false`, `--advertise-exit-node`, `/dev/net/tun`, `AllowFunnel: false` in
  [`deploy/tailscale/serve.json`](../deploy/tailscale/serve.json), zero Nestor secrets), `caddy`
  running inside `network_mode: service:tailscale` (`127.0.0.1:8080` forwarding to `nestor:8080`
  with zero env vars, ports, or host socket mounts), and the outbound-capable `default` network
  shared by `nestor`, `mail-indexer`, and `litellm`. `nestor` runs with `mem_limit: 1g`
  (`GOMEMLIMIT=800MiB`) and `sandboxd` runs with `mem_limit: 128m` (`GOMEMLIMIT=96MiB`); the five
  first-party Go services (`nestor`, `mail-indexer`, `mcp-timezone`, `mcp-google-contacts`,
  `sandboxd`) run with `read_only: true`, `cap_drop: [ALL]`, and `no-new-privileges:true`;
  `tailscale` runs with `cap_drop: [ALL]`, `cap_add: [NET_ADMIN, NET_RAW]`, `/dev/net/tun`, IP
  forwarding sysctls, and `no-new-privileges:true`, while `caddy` runs with
  `cap_drop: [ALL]`, `cap_add: [NET_BIND_SERVICE]` (matching `/usr/bin/caddy`'s upstream file
  capability), and `no-new-privileges:true`; `sandboxd` runs
  as `0:0` with `/var/run/docker.sock` mounted, while third-party `postgres` and `litellm` images do
  not set `read_only` or `cap_drop`. See [`docs/operations.md`](operations.md#mcp-server-isolation-check)
  for isolation checks.

## Configuration tiers

Nestor separates configuration into three tiers (detailed in [`docs/configuration.md`](configuration.md)):

1. **Host / Bootstrap:** Environment variables and host secrets (`DATABASE_URL`,
   `CREDENTIALS_KEY`, bind/base URL and auth settings, provider keys, bootstrap channel tokens).
2. **Instance / Admin:** Deployment-wide policy and shared config (reviewed config files and/or
   audited admin UI/API, decided per capability; tool risk levels, MCP pin approvals, and skill
   trust remain strictly admin-controlled).
3. **User runtime:** Per-user preferences and connected integrations persisted in PostgreSQL.

## Repository layout

```text
cmd/nestor/             Assistant daemon, HTTP server, and admin CLI (auth, credentials, db, mcp, skills)
cmd/mail-indexer/       Least-privilege IMAP IDLE/sync worker and text attachment indexer
cmd/mcp-timezone/       Reference MCP server: read-only time zone tools
cmd/mcp-google-contacts/ First-party read-only Google Contacts MCP proxy
cmd/sandboxd/           Sidecar that runs skill scripts and pdftotext in networkless containers
web/                    Vanilla TypeScript SPA sources, Vitest suite, and embed.FS static shell
config/system_prompt.md Reviewed base persona and purpose system prompt (UTF-8, <= 4096 bytes)
config/briefings/       Reviewed proactive briefing prompt templates (morning.md, afternoon.md)
config/mcp.yaml         MCP servers Nestor may use, with the risk of each allowlisted tool
config/skills.yaml      Reviewed skills, their pinned hashes, and the users who get them
skills/                 Skill folders (SKILL.md, reference files, and optional scripts/), one per skill
internal/               Application packages
evals/                  On-demand real-model evaluation suites (-tags eval)
deploy/                 Docker Compose stack, Dockerfiles, .env.example, compose_test.go, and LiteLLM config
docs/                   Product vision, architecture, configuration, operations, and setup guides
openspec/config.yaml    Constitution, baseline stack, code conventions, and spec rules
openspec/specs/         Living specifications of implemented capabilities
openspec/changes/       Archived (and any active) OpenSpec changes; tasks tracked in Beads (bd)
```
