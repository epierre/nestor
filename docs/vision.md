# Nestor: product vision

Nestor is a self-hosted personal assistant product, named after the wise counsellor of Greek myth.

This document is the single source of truth for product intent, tenancy, configuration boundaries,
and roadmap. Detailed architecture, operational guides, and engineering rules live in
[`docs/architecture.md`](architecture.md), [`docs/configuration.md`](configuration.md), and
[`openspec/config.yaml`](../openspec/config.yaml).

## Purpose

A self-hosted personal assistant built for daily reliability, clean user experience, and
transparent configurability. Users interact with Nestor in plain language—through a first-party
interactive interface as well as messaging channels such as Telegram and email—to manage tasks,
appointments, reminders, people notes, and email. It adapts as it is used, and never takes a
consequential action on a user's behalf without their explicit, code-enforced approval.

## Users and tenancy

Nestor is designed for self-hosted deployments serving an individual owner, a household, or a small
trusted team sharing one host.

- Accounts are invite-only or admin-provisioned.
- Every user's conversations, approvals, tasks, reminders, people notes, memory, mail/OAuth
  credentials, settings, and model costs are strictly isolated by internal user ID.
- A public multi-tenant SaaS for untrusted strangers is a different product and is currently a
  non-goal.

## Core product capabilities

These user stories describe Nestor's target product capabilities; see [Roadmap](#roadmap) for what is
shipped today versus planned in upcoming milestones.

**Primary interface and channels**
- As a user, I can review past `telegram` and `email` conversations in the first-party read-only
  Web UI (Slice 1 shipped; interactive chat with rich formatting, dedicated views for pending
  approvals, tasks, reminders, briefings, people notes, and activity inspection are planned) as well
  as messaging channels.
- As a user, I can chat via Telegram and email (`nestor@` owner intake with threaded replies)
  using the same user-scoped context and safety boundaries. Telegram remains a supported and
  currently required interface until a dedicated OpenSpec change makes it optional.

**Configuration and administration**
- As a user, I can manage my own runtime settings—timezone, persona/tone preferences, connected
  email and OAuth accounts, proactive briefing schedules and calendar filters, trusted contacts,
  and notification preferences—without SSH access, editing YAML files, or restarting containers
  via self-service UI/API controls (planned).
- As an administrator, I can provision and manage users, roles, enabled channels, model routing
  and budgets, integrations, and security policies through audited admin controls (planned).

**Tasks and reminders**
- As a user, I can add, list, complete, and delete tasks in plain language or directly in the UI
  (planned).
- As a user, I can schedule reminders and receive them reliably on my active interactive channels,
  with explicit approval before deleting tasks or cancelling reminders.

**Calendar, Workspace, and lookup**
- As a user, I can inspect calendars, contacts, docs, drive files, and Workspace search results,
  and look up places, weather, routes, or live web facts with source citations.
- As a user, I must explicitly approve every calendar, Docs, or Drive write before it executes.

**Email and receptionist delegation**
- As a user, I can summarize new or important email, organize messages with labels, search locally
  across multilingual emails and extracted attachments, read extracted or unindexed email
  attachments on demand (`mail_read_attachment`), draft replies (optionally re-attaching existing
  email attachments across my accounts) without approval, and send personal email strictly after
  explicit approval.
- As a user, I can allowlist external contacts to email `nestor@` in a strictly isolated Tier 2
  receptionist mode to check stripped free/busy windows, propose meetings (subject to my
  approval), or capture out-of-scope requests as tasks.

**People notes and owner memory**
- As a user, I can store, tag, and add timestamped notes about people (linked to contacts when
  available), and review, correct, or delete what is saved.
- As a user, Nestor will learn durable preferences and episodic facts across conversations with
  explicit review, correction, and deletion controls.

**Proactive briefings and skills**
- As a user, I can receive scheduled briefings (Morning Plan and Afternoon Email Digest) and
  trigger manual runs on demand, using configurable schedules, pauses, and calendar filters.
- As a user, I can run reviewed, hash-pinned workflows/skills (such as weekly reviews) with
  optional networkless sandboxed helper scripts.

**Control, observability, and trust**
- As a user, I approve, request conversational edits for, or reject every critical action before it
  runs.
- As a user or administrator, I can inspect model calls, tool dispatches, approval audit trails,
  errors, and spend directly in the product without running raw database queries (planned).
- As an administrator, I can switch AI models and adjust routing/fallbacks through configuration
  without code changes.

## Configuration model

Nestor separates configuration into three clear tiers so runtime settings can evolve cleanly
without weakening security boundaries:

Today Tier 1 and Tier 2 use `deploy/.env` and git-reviewed files (`deploy/litellm.yaml`, `config/`),
while Tier 3 persists mail accounts, OAuth tokens, trusted contacts, and briefing schedules/filters
in PostgreSQL via CLI and chat tools (`TIMEZONE` remains host-wide and `briefing_schedules.timezone`
is not yet exposed via `briefing_configure`), until Milestone 2 introduces self-service UI/API
configuration and audited admin controls.

1. **Host / Bootstrap (environment variables and host secrets):**
   Infrastructure values required to start and secure the host: database connection strings,
   `CREDENTIALS_KEY` encryption key, HTTP bind/base URL and authentication settings, upstream
   provider API keys, and bootstrap channel tokens.
2. **Instance / Admin (reviewed config files and/or audited admin UI/API, decided per capability):**
   Deployment-wide and policy configuration: user provisioning and roles, enabled channels, model
   aliases/routing and global/per-user budgets, MCP server definitions, tool risk classifications
   and pin approvals, and skill allowlists/hashes. Tool risk levels, MCP pin approvals, and skill
   trust remain strictly admin-controlled and audited—never modifiable by the LLM, untrusted
   inputs, or non-admin users.
3. **User runtime (self-service UI/API persisted in PostgreSQL):**
   Per-user preferences and integrations: timezone, persona/tone preferences, connected mail and
   OAuth accounts, proactive briefing schedules and calendar filters, trusted external contacts,
   and notification/channel preferences.

## Quality goals

- **Hard safety guarantees:** Zero critical actions executed without a recorded approval from the
  owning user, verified by unit, integration, and adversarial prompt-injection eval suites.
- **Responsive product UX:** Fast interactive replies (target median under 10 seconds) and clean,
  low-friction UI flows for approvals, tasks, briefings, and configuration.
- **Self-service operability:** Routine user and admin workflows (account onboarding, integrations,
  model selection, audit inspection) require no SSH, manual YAML edits, or `psql` queries.
- **Cost transparency:** Model usage and spend are tracked per call and per user, surfaced clearly,
  and bounded by configurable budgets.
- **Safe evolution:** Backwards-compatible database migrations, documented upgrade paths, and
  consistent spec-driven engineering as capabilities grow.

## Scope boundaries

**Current non-goals** *(could be revisited in the future, but out of scope for now)*
- Public multi-tenant SaaS, open self-signup for strangers, or serving untrusted tenants.
- Payments, purchases, or anything touching money directly.
- Cross-user data sharing (shared calendars, shared mailboxes, or delegated approvals across users).

**Not currently prioritized**
- Configurable standing-approval rules or opt-in autonomy policies for high-impact actions (any such
  future mechanism would still be explicitly user/admin-configured and enforced in code; `critical`
  tools never bypass code-enforced approval or accept approval from prompts, message text, or
  untrusted data).
- Voice interface (speech-to-text / text-to-speech).
- Running chat models locally on the host.
- Arbitrary interactive browser automation on external websites (beyond grounded web search and
  explicit integrations).

## Roadmap

### Shipped foundation

The core assistant backend and safety architecture are implemented and running today across
archived OpenSpec changes in [`openspec/changes/archive/`](../openspec/changes/archive/):

- **Core loop and chat:** Telegram channel, persistent conversations, call/tool audit logging
  ([`add-chat-foundation`](../openspec/changes/archive/2026-11-14-add-chat-foundation/)).
- **Approval gate:** Tool registry (`read`, `reversible`, `critical`), inline approval cards,
  conversational edits, cross-turn proposal retention, user-scoped background sweeps, linked audit
  records, hardened UTF-16 previews, living-spec reconciliation, and stale-approval recovery
  ([`add-tool-approval-gate`](../openspec/changes/archive/2026-11-14-add-tool-approval-gate/),
  [`harden-approval-previews`](../openspec/changes/archive/2026-11-23-harden-approval-previews/),
  [`add-stale-approval-notices`](../openspec/changes/archive/2026-11-15-add-stale-approval-notices/),
  [`refine-context-and-approvals`](../openspec/changes/archive/2026-11-15-refine-context-and-approvals/),
  [`scope-background-sweeps`](../openspec/changes/archive/2026-11-15-scope-background-sweeps/),
  [`tighten-audit-and-notices`](../openspec/changes/archive/2026-11-16-tighten-audit-and-notices/),
  [`reconcile-living-specs`](../openspec/changes/archive/2026-11-15-reconcile-living-specs/)).
- **Tasks, reminders, and briefings:** Task/reminder tools and 30s delivery scheduler
  ([`add-tasks-and-reminders`](../openspec/changes/archive/2026-11-15-add-tasks-and-reminders/)),
  plus scheduled Morning Plan and Afternoon Email Digest briefings
  ([`add-proactive-briefings`](../openspec/changes/archive/2026-12-05-add-proactive-briefings/))
  and per-user morning `calendar_ids` filtering implemented under
  [`add-briefing-calendar-filter`](../openspec/changes/add-briefing-calendar-filter/) (pending
  archive).
- **Email and delegation:** 4-slice email capability covering IMAP/SMTP tools, multilingual local
  search and sandboxed attachment extraction, `nestor@` owner intake, and isolated Tier 2
  trusted-contact receptionist delegation
  ([`add-email-core`](../openspec/changes/archive/2026-11-30-add-email-core/),
  [`add-email-index`](../openspec/changes/archive/2026-11-30-add-email-index/),
  [`add-email-owner-intake`](../openspec/changes/archive/2026-11-30-add-email-owner-intake/),
  [`add-email-trusted-delegation`](../openspec/changes/archive/2026-11-30-add-email-trusted-delegation/)),
  plus on-demand paginated attachment reading and approval-bound cross-account attachment
  forwarding implemented under
  [`add-email-attachments`](../openspec/changes/add-email-attachments/) (pending archive).
- **Workspace, MCP, skills, search, and people notes:** Reviewed MCP integration with pinned tool
  descriptions and scoped form elicitation, Google Maps, Google Workspace (Calendar, Docs, Drive,
  Search), first-party Google Contacts proxy, hash-pinned skills with `sandboxd`, grounded
  `web_search`, user-scoped people notes, and base persona prompt
  ([`add-mcp-servers`](../openspec/changes/archive/2026-11-23-add-mcp-servers/),
  [`add-google-maps-mcp`](../openspec/changes/archive/2026-11-24-add-google-maps-mcp/),
  [`add-google-workspace-mcp`](../openspec/changes/archive/2026-11-24-add-google-workspace-mcp/),
  [`replace-google-contacts-mcp`](../openspec/changes/archive/2026-11-30-replace-google-contacts-mcp/),
  [`add-mcp-form-elicitation`](../openspec/changes/archive/2026-12-01-add-mcp-form-elicitation/),
  [`refine-mcp-tool-pins`](../openspec/changes/archive/2026-12-03-refine-mcp-tool-pins/),
  [`add-skills`](../openspec/changes/archive/2026-11-23-add-skills/),
  [`add-web-search`](../openspec/changes/archive/2026-11-26-add-web-search/),
  [`add-people-notes`](../openspec/changes/archive/2026-11-30-add-people-notes/),
  [`add-persona-prompt`](../openspec/changes/archive/2026-11-28-add-persona-prompt/)).

- **First-party HTTP API and read-only Web UI (Slice 1):** PostgreSQL-backed Argon2id password
  credentials and SHA-256 session cookies (`internal/httpauth`, `nestor auth` CLI), user-scoped
  read-only JSON REST endpoints (`internal/httpapi`) for `telegram` and `email` conversations and
  transcripts, embedded zero-dependency vanilla TypeScript SPA (`web/`), and isolated `caddy` +
  Tailscale `*.ts.net` TLS reverse proxy in Compose
  ([`add-http-conversation-ui`](../openspec/changes/archive/2026-12-09-add-http-conversation-ui/)).
- **Interactive first-party `app` conversations in Web UI (Slice 2):** Lazy `"New conversation"`
  creation (`POST /api/conversations` with idempotent `client_message_id`), follow-up `'app'`
  messaging (`POST /api/conversations/{id}/messages` with `409 turn_in_progress` busy gating),
  cross-channel manual renaming (`PATCH /api/conversations/{id}`), bounded background turn execution
  ([`internal/appconv`](../internal/appconv/runner.go)), asynchronous zero-tool `TITLE_MODEL`
  auto-titling, `model_calls.purpose` attribution (`chat`, `web_search`, `briefing`, `title`),
  and incremental `after_id` DOM-preserving polling implemented under
  [`add-app-conversations`](../openspec/changes/add-app-conversations/) (pending archive); critical
  action approvals remain routed exclusively to Telegram DM.

### Next milestones

Each milestone is delivered through one or more OpenSpec changes:

1. **First-party Web UI (Slices 3+):** Extend the Web UI from `'app'` conversations and
   cross-channel viewing to inline pending approvals, messaging-channel decoupling (making
   Telegram optional), and dedicated task/reminder/briefing/people/audit views. Telegram remains
   supported and mandatory for critical action approvals until a dedicated spec makes it optional.
2. **Runtime configurability and admin controls:** Implement the 3-tier configuration model,
   moving routine user settings (persona/tone preferences separate from core safety prompt rules,
   briefings, mail/OAuth connections, trusted contacts) and audited admin management out of static
   files and CLI-only flows.
3. **Model routing and budgets (`add-model-routing`):** Automatic tier selection, fallbacks,
   spend tracking, and monthly per-user budget alerts.
4. **General owner memory (`add-owner-memory`):** Long-term preference learning and episodic recall
   with user review, correction, and forget commands.
5. **Household and small-team onboarding (`add-household-users`):** Admin/invite user
   provisioning, role boundaries, per-user budgets, and self-service onboarding flows.

## Architectural decisions

- **Approval enforcement:** Critical actions are gated exclusively in code
  ([`internal/approval`](../internal/approval/approval.go)) against database-persisted state and
  authenticated user actions, never in prompts.
- **Models:** Cloud LLM access goes through an OpenAI-compatible proxy
  ([`deploy/litellm.yaml`](../deploy/litellm.yaml)), which defines logical aliases (`cheap`,
  `strong`, `web-search`). Go code references aliases rather than provider model IDs (defaulting to
  `cheap` and `web-search` in [`internal/config/config.go`](../internal/config/config.go), with
  `strong` selectable via `LLM_MODEL`/`BRIEFING_MODEL`/`TITLE_MODEL` and exercised in `evals/`).
- **Mail:** Standard TLS-verified IMAP/SMTP behind one pluggable
  [`mail.Provider`](../internal/mail/provider.go) interface with per-user split encrypted
  credentials and a least-privilege indexer.
- **Calendar & Workspace:** Google Workspace MCP servers and a first-party Google Contacts proxy
  using per-user encrypted OAuth 2.0 refresh tokens.
- **Storage:** PostgreSQL uses the `pgvector/pgvector` image in
  [`deploy/docker-compose.yml`](../deploy/docker-compose.yml) (ready for future memory embeddings;
  the `vector` extension is not yet created in migrations), with `unaccent` and `pg_trgm` enabled
  today ([`0013_email_index.up.sql`](../internal/store/postgres/migrations/0013_email_index.up.sql)).

## Open questions

- Whether future UI slices continue with vanilla TypeScript embedded in `cmd/nestor` or split
  into a separate frontend container / framework behind Caddy, and whether OIDC joins local
  PostgreSQL Argon2id credentials.
- Per-capability boundary between git-reviewed YAML policy files and admin-UI-managed policy for
  MCP server allowlists, tool risk overrides, and skill approvals.
- Monthly model budget defaults and enforcement behavior (soft alert vs. hard cap).
- Whether Gmail over IMAP/SMTP XOAUTH2 is sufficient for household/team users or requires a
  dedicated Gmail API `mail.Provider` adapter.
