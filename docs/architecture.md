# Architecture

Nestor is structured around a channel-agnostic core, strict user scoping, code-enforced approval
gating, and isolated sidecars for untrusted execution and mail indexing.

## System overview

```mermaid
flowchart LR
    telegram["Telegram"] -->|long poll| channel["channel"]
    email["nestor@ Email"] -->|IMAP / SMTP| channel
    ui["First-party UI (planned)"] -.->|HTTPS API| channel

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

## Components

- **Binaries (`cmd/`):** Static Go binaries built in Compose:
  - [`cmd/nestor`](../cmd/nestor/main.go): assistant daemon and admin CLI (`credentials`, `db`,
    `mcp`, `skills`).
  - [`cmd/mail-indexer`](../cmd/mail-indexer/main.go): least-privilege IMAP sync/IDLE worker and
    attachment text extractor.
  - [`cmd/mcp-timezone`](../cmd/mcp-timezone/main.go): reference read-only MCP server for time
    zone lookups.
  - [`cmd/mcp-google-contacts`](../cmd/mcp-google-contacts/main.go): stateless read-only MCP
    proxy wrapping the Google People REST API v1.
  - [`cmd/sandboxd`](../cmd/sandboxd/main.go): sidecar that executes bundled skill scripts and
    `pdftotext` PDF extraction in throwaway networkless containers.
  - Shared packages live under `internal/`.
- **Models:** Cloud LLM providers only, reached through an OpenAI-compatible LiteLLM proxy
  ([`deploy/litellm.yaml`](../deploy/litellm.yaml)). Application code uses logical aliases
  (`cheap`, `strong`, `web-search`—all swappable in LiteLLM config) and never references provider
  model IDs directly.
- **Storage:** PostgreSQL (with `pgvector` available for memory work, `unaccent` and `pg_trgm`
  for multilingual local mail/attachment search, and a least-privilege `mail_indexer` role
  restricted via security-barrier views).
- **Tools and approval gate:** A Go tool registry where every tool declares a fixed risk level
  (`read`, `reversible`, or `critical`). Critical tools never execute directly from the agent loop;
  they create a pending action in PostgreSQL and run solely from `internal/approval` after
  explicit approval by the owning user.
  - **Built-in owner tools:** tasks (`task_add`, `task_list`, `task_complete`, `task_delete`),
    reminders (`reminder_add`, `reminder_list`, `reminder_cancel`), grounded search
    (`web_search`), people notes (`people_search`, `person_get`, `people_list_tags`,
    `person_save`, `person_add_note`, `person_delete_note`, `person_tag`, `person_delete`),
    user-scoped email tools (`mail_list_accounts`, `mail_list`, `mail_read`, `mail_search`,
    `mail_update_labels`, `mail_create_draft`, `mail_send`), proactive-briefing tools
    (`briefing_list`, `briefing_configure`, `briefing_run`), and skill tools (`load_skill`,
    `read_skill_file`, `run_skill_script`).
  - **Isolated Tier 2 receptionist registry:** dedicated tool set for allowlisted external
    contacts (`calendar_free_busy`, `propose_trusted_meeting`, `intake_add_request`,
    `nestor_reply_thread`).
  - **Demo tools:** `current_time` and `notify_self` (gated behind `ENABLE_DEMO_TOOLS`).
  - **MCP tools:** Reviewed servers in [`config/mcp.yaml`](../config/mcp.yaml) (`timezone`,
    `google-maps`, `google-contacts`, `google-calendar`, `google-docs`, `google-drive`,
    `google-workspace-search`) register namespaced `<server>__<tool>` tools once pinned.
- **Interfaces and channels:** Core logic interacts through [`internal/channel`](../internal/channel/channel.go)
  and resolves external identities once at the boundary into internal user IDs. Today Nestor
  ships a Telegram bot (long polling, no inbound ports) and the `nestor@` assistant email channel
  (DKIM-verified owner intake and allowlisted trusted-contact threads; email replies go in-thread
  while approvals and reminders route to Telegram). A first-party interactive Web/app UI is
  planned alongside Telegram and email (see [`docs/vision.md`](vision.md)).
- **Hosting and isolation:** Runs on Linux via Docker Compose (~4 GB RAM baseline for the core
  stack) with isolated internal networks (`database`, `mcp`, `sandbox`), a dedicated `mcp-egress`
  network for outbound-capable MCP proxies, read-only root filesystems, and dropped capabilities.
  See [`docs/operations.md`](operations.md#mcp-server-isolation-check) for isolation checks.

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
cmd/nestor/             Assistant daemon and admin CLI (credentials, db, mcp, skills)
cmd/mail-indexer/       Least-privilege IMAP IDLE/sync worker and text attachment indexer
cmd/mcp-timezone/       Reference MCP server: read-only time zone tools
cmd/mcp-google-contacts/ First-party read-only Google Contacts MCP proxy
cmd/sandboxd/           Sidecar that runs skill scripts and pdftotext in networkless containers
config/system_prompt.md Reviewed base persona and purpose system prompt (UTF-8, <= 4096 bytes)
config/briefings/       Reviewed proactive briefing prompt templates (morning.md, afternoon.md)
config/mcp.yaml         MCP servers Nestor may use, with the risk of each allowlisted tool
config/skills.yaml      Reviewed skills, their pinned hashes, and the users who get them
skills/                 Skill folders (SKILL.md plus reference files), one per skill
internal/               Application packages
evals/                  On-demand real-model evaluation suites (-tags eval)
deploy/                 Docker Compose stack and LiteLLM configuration
docs/                   Product vision, architecture, configuration, operations, and setup guides
openspec/config.yaml    Constitution, baseline stack, code conventions, and spec rules
openspec/specs/         Living specifications of implemented capabilities
openspec/changes/       Archived (and any active) OpenSpec changes; tasks tracked in Beads (bd)
```
