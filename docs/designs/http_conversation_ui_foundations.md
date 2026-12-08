# First-Party HTTP REST API and Embedded Conversation Reader UI (Slice 1)

* **Author:** Étienne Pierre
* **Date:** 2026-12-08

## Overview

Nestor currently serves users only through Telegram long-polling and `nestor@` email threads, with no browser interface to browse past conversations or inspect assistant history. Users and operators must scroll through Telegram or run raw SQL queries against PostgreSQL to review conversation history across channels.

Slice 1 establishes the HTTP and reverse-proxy foundation:

1. **`cmd/nestor` HTTP Server & Embedded UI:** `cmd/nestor` ([`cmd/nestor/main.go`](../../cmd/nestor/main.go)) exposes an optional plain-HTTP server (`HTTP_LISTEN_ADDR`, disabled when unset) serving a JSON REST API (`/api/...`) alongside a compiled vanilla TypeScript static browser UI embedded in the binary (`embed.FS` behind an `fs.FS` interface). The browser UI communicates strictly through `/api/...` JSON endpoints so it can later move to its own container or coexist with other clients without backend changes.
2. **Caddy + Tailscale TLS Termination in Compose:** [`deploy/docker-compose.yml`](../../deploy/docker-compose.yml) adds a `caddy` reverse-proxy container configured for the host's Tailscale MagicDNS domain (`<node>.<tailnet>.ts.net`), obtaining and renewing Let's Encrypt certificates via Tailscale's local Unix socket (`get_certificate tailscale` over `/var/run/tailscale/tailscaled.sock`) and forwarding traffic over an isolated Docker network to `nestor` (which publishes zero host ports and increases `mem_limit` from `256m` to `512m`).
3. **PostgreSQL Password & Session Authentication:** Users sign in with a login name and salted Argon2id password hash stored in PostgreSQL—provisioned and linked to an existing internal `users.id` via a `cmd/nestor` CLI subcommand—issuing an `HttpOnly` server-side session cookie whose SHA-256 token hash is resolved once at the HTTP middleware boundary into `identity.UserID`.
4. **Read-Only Conversation List & Transcript View:** Signed-in users can list their own `telegram` and `email` conversations (`trusted_email` receptionist threads excluded) and select a conversation to read its transcript—including `user` and `assistant` messages, `system` approval status lines, and sanitized plain-text `[data]` quoted/attachment blocks on owner `email` threads.

## Analysis

### Goldfish Reviewer Status

| Reviewer Lens | Status |
| :--- | :--- |
| `egm-design` (Hostile Design Critic) | completed |
| `egm-codebase-details` (Codebase Auditor) | completed |
| `egm-zoom-out` (Skeptical Architect / YAGNI) | completed |
| `egm-comprehension` (UX & Operator Ergonomics) | completed |
| `egm-implementation-readiness` (Pragmatic Tech Lead) | completed |
| `egm-structural` (Boundary & Spec Architect) | completed |
| `egm-inventive-catalyst` (TRIZ Contradiction Elimination) | completed |

### 1. User Disablement Sync on Startup and `store.Store` Boundary Isolation

* **Risk and Codebase Mismatch:** Removing an entry from `ALLOWED_TELEGRAM_USERS` calls `SyncAllowlist` in [`internal/store/postgres/store.go`](../../internal/store/postgres/store.go), which currently sets `user_identities.disabled_at = now()` on `platform = 'telegram'` while leaving `users.disabled_at` as `NULL`. Meanwhile, `TestUnscopedCallReturnsError` in [`internal/store/postgres/scoping_test.go`](../../internal/store/postgres/scoping_test.go) uses reflection to fail CI if any method added to `store.Store` does not reject contexts missing a `UserID`.
* **Resolution Pattern:**
  * **Startup `SyncAllowlist` Parity:** Extend `SyncAllowlist` on `cmd/nestor` startup so re-allowlisted users have `users.disabled_at = NULL`, while users with no remaining enabled `user_identities` row atomically get `users.disabled_at = now()` and have any active `http_sessions` rows deleted. Both HTTP login verification and per-request session lookup enforce `users.disabled_at IS NULL` and active web-credential status, cutting off web access as soon as a user is disabled via `ALLOWED_TELEGRAM_USERS` or CLI.
  * **Auth Boundary & Least-Privilege Grants:** Store web password hashes and SHA-256-hashed session tokens (`sha256(raw_cookie_token)`, never raw bearer tokens) in dedicated PostgreSQL tables (`web_credentials`, `http_sessions`) with `REVOKE ALL ON TABLE ... FROM PUBLIC` so `mail_indexer_role` has zero read access. Keep pre-auth login and session lookup on a narrow HTTP auth-store interface (matching `telegram.Identities` -> `ResolveIdentity` in [`internal/channel/telegram/telegram.go`](../../internal/channel/telegram/telegram.go)), leaving `store.Store` strictly user-scoped.

### 2. Caddy + Tailscale Certificate Termination and Container Isolation

* **Contradiction Eliminated:** Moving TLS termination from `cmd/nestor` to a dedicated `caddy` container in [`deploy/docker-compose.yml`](../../deploy/docker-compose.yml) eliminates UID `65534` private-key permission failures, unprivileged `:443` port-binding limits, and custom certificate file-reloader code inside `cmd/nestor`, while keeping `nestor` `FROM scratch`, `read_only: true`, `cap_drop: [ALL]`, and free of published host ports.
* **Tailscale `*.ts.net` Constraint & Isolation Rules:**
  * Tailscale's local certificate API (`get_certificate tailscale` via `/var/run/tailscale/tailscaled.sock`) issues Let's Encrypt certificates exclusively for `<node>.<tailnet>.ts.net` MagicDNS hostnames (requiring HTTPS Certificates enabled in Tailscale DNS settings and `TS_PERMIT_CERT_UID` or matching permissions on `tailscaled.sock`).
  * **Network Segmentation:** In `deploy/docker-compose.yml` (verified in [`deploy/compose_test.go`](../../deploy/compose_test.go)), `caddy` receives zero database, LLM, Telegram, or encryption secrets, and connects only to (a) a dedicated `web` (`internal: true`) network shared exclusively with `nestor` and (b) its own ingress network publishing `${CADDY_BIND_IP:-127.0.0.1}:443:443` (bound to the host's Tailscale IP in production, never `0.0.0.0` by default). `caddy` never joins `default`, `database`, `mcp`, `mcp-egress`, or `sandbox`.
  * **Local Dev & CI Ergonomics:** Because CI runners and non-Tailscale dev laptops lack `/var/run/tailscale/tailscaled.sock`, `cmd/nestor` supports direct loopback HTTP development (`HTTP_LISTEN_ADDR=127.0.0.1:8080` with an explicit insecure-cookie dev toggle for `http://127.0.0.1`), and Compose config/isolation tests stay runnable without a live `tailscaled` daemon.
* **Same-Tailnet Subdomain Cookie & CSRF Defense:** Because `ts.net` is on the Public Suffix List, browsers treat `<tailnet>.ts.net` as the registrable site—meaning other machines on the same tailnet (`other-node.<tailnet>.ts.net`) are **same-site** with `<nestor-node>.<tailnet>.ts.net` under `SameSite=Lax` and `SameSite=Strict`. In HTTPS production, `cmd/nestor` issues `__Host-nestor_session` (`Secure; HttpOnly; Path=/; SameSite=Lax`, no `Domain`), emits zero CORS headers, and enforces Go 1.25+ stdlib `http.CrossOriginProtection` plus `Content-Type: application/json` on `POST /api/auth/login` and `POST /api/auth/logout` so Slice 2 interactive chat and approval endpoints inherit cross-node CSRF protection from day one.

### 3. Memory Budget (`512m`) and Bounded Password Hashing

* **Resolution Pattern:** Raising `nestor` `mem_limit` in [`deploy/docker-compose.yml`](../../deploy/docker-compose.yml) from `256m` to `512m` gives comfortable headroom alongside `litellm` (2 GB) and `postgres` (1 GB) within the ~4 GB host baseline. To prevent unauthenticated login floods from consuming that 512 MiB or starving Telegram and background schedulers, Argon2id password verification (and constant-work dummy hash checks for unknown/disabled usernames) still runs behind a bounded concurrency semaphore (e.g., 2–4 concurrent verifications at `19–32 MiB`, `p=1`, fast-failing excess waiters with HTTP `429`) plus `golang.org/x/time/rate` throttling.

### 4. Conversation List & Transcript Data Shapes (`[data]` Blocks and `system` Approval Lines)

* **Transcript Visibility Rules:**
  * In `messages`, normal tool dispatches live only in `tool_calls` ([`internal/agent/agent.go`](../../internal/agent/agent.go)); `role = 'tool'` rows exist solely for quoted/forwarded email content and extracted attachment text on `email` threads ([`internal/mailintake/parse.go`](../../internal/mailintake/parse.go)), while `role = 'system'` rows record critical-action approval outcomes ([`internal/approval/approval.go`](../../internal/approval/approval.go)).
  * For owner `telegram` and `email` conversations (`trusted_email` excluded at the SQL `WHERE` clause, returning `404` / `store.ErrConversationNotFound` identically for missing, other-user, or `trusted_email` IDs), the transcript API returns all four stored roles (`user`, `assistant`, `system`, `tool`) with `[data]` wrapper delimiters stripped cleanly into structured role/kind metadata:
    * `user` and `assistant` turns render as plain-text message bubbles (with bracketed synthetic `user` triggers such as `"[Scheduled morning briefing]"` or `"[Owner forwarded an email...]"` clearly styled).
    * `tool` `[data]` payloads on `email` threads render in a visually distinct plain-text quoted/attachment block (`textContent` only).
    * `system` approval notes render as compact inline status lines so users see whether proposed actions ran, expired, or were rejected.
* **Zero-Column Derived List Metadata & Pagination:**
  * Add no speculative columns to `conversations`. Add a partial B-tree index on `conversations (user_id, id DESC) WHERE channel IN ('telegram', 'email')`, compute `last_message_at`, consistent `message_count`, and SQL-truncated `LEFT(..., 200)` plain-text preview via `LATERAL` lookups (plus optional `LATERAL` email subject lookup on `email_messages` where indexed), return raw nullable `ended_at` + `channel` (so only open Telegram chats show an `"Active"` badge rather than marking every email thread `"Open"`), and cursor-paginate both conversation lists and message transcripts.

### 5. Build Pipeline (`go test ./...` Ergonomics), CLI User Discovery, and XSS/Observability Hygiene

* **Build Seam:** Keep TypeScript sources under top-level `web/`, inject static assets into `internal/httpapi` as an `fs.FS` (unit-tested in Go via `fstest.MapFS`), keep a minimal committed stub `web/dist/index.html` so `go vet ./...` and `go test ./...` succeed in fresh worktrees without Node, and compile TypeScript (`tsc` + `esbuild` + frontend unit tests) in a pinned build stage in [`deploy/Dockerfile`](../../deploy/Dockerfile) and [`.github/workflows/ci.yml`](../../.github/workflows/ci.yml).
* **Admin CLI Discovery & Provisioning:** Add a `DATABASE_URL`-only `nestor auth` subcommand (`list`, `set-password`, `disable` / `revoke-sessions`) following [`cmd/nestor/db.go`](../../cmd/nestor/db.go) so operators can list `user_id`s and bind/rotate passwords via `stdin` without raw `psql` or full daemon env vars.
* **XSS & Log Privacy:** Render all transcript and preview text strictly via DOM text nodes (`textContent`, zero `innerHTML`) under a strict `Content-Security-Policy` (`default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; frame-ancestors 'none'`) and `Cache-Control: no-store` on `/api/*`. Attach `obs.WithRequestID` and post-auth `identity.WithUser` in HTTP middleware while never logging `Cookie`, `Set-Cookie`, passwords, session tokens, `thread_key`, or message text.

## Goals vs. Non-Goals

* **In-Scope Goals:**
  * Optional plain-HTTP server in `cmd/nestor` (`internal/httpapi`, `internal/httpauth`) disabled when `HTTP_LISTEN_ADDR` is unset, fronted in [`deploy/docker-compose.yml`](../../deploy/docker-compose.yml) by an isolated `caddy` service terminating HTTPS for `<node>.<tailnet>.ts.net` via Tailscale's local certificate socket (`tailscaled.sock`), with `nestor` `mem_limit` raised to `512m`.
  * Startup `SyncAllowlist` synchronization of `users.disabled_at` (and active HTTP session revocation) when users are removed from `ALLOWED_TELEGRAM_USERS`.
  * PostgreSQL-backed login names, Argon2id salted password hashes, and SHA-256-hashed server-side sessions bound to existing `users.id` rows, resolved once at the HTTP middleware boundary into `identity.UserID`, plus a `DATABASE_URL`-only `nestor auth` CLI subcommand (`list`, `set-password`, `disable`, `revoke-sessions`).
  * JSON REST endpoints (`POST /api/auth/login`, `POST /api/auth/logout`, `GET /api/auth/me`, paginated `GET /api/conversations`, and paginated `GET /api/conversations/{id}` / `messages`) scoped strictly to the authenticated user's `telegram` and `email` conversations, including sanitized plain-text `[data]` email blocks and `system` approval status lines.
  * Embedded vanilla TypeScript static browser UI (`embed.FS` / `fs.FS`) talking strictly to `/api/...`, enforcing `textContent`-only rendering, CSP, `http.CrossOriginProtection`, and `Cache-Control: no-store`.
* **Out-of-Scope Non-Goals:**
  * Sending chat messages, creating, renaming, closing, or deleting conversations over HTTP.
  * Approving or rejecting `critical` pending actions over HTTP (approvals stay on Telegram in Slice 1).
  * Exposing `trusted_email` Tier 2 receptionist conversations in the HTTP API or Web UI.
  * Custom-domain ACME DNS-01 plugins in Caddy, external OIDC, or reverse-proxy identity-header auth.
  * Adding denormalized columns (`title`, `last_message_at`) or a `'web'` channel enum to `conversations` in Slice 1.
  * Splitting the static UI into a separate container in Slice 1 (deferred while preserving the strict `/api/...` boundary).

## Alternatives Weighed

* **Direct TLS certificate termination inside `cmd/nestor` on custom domain `nestor.pi-r.org`** — Rejected by author after Goldfish review: runs into UID `65534` / `cap_drop: [ALL]` private-key permission and `:443` binding constraints plus 90-day certificate reload complexity; replaced by an isolated `caddy` container in `deploy/docker-compose.yml` using Tailscale's native `*.ts.net` certificate integration (`tailscaled.sock`).
* **Custom domain `nestor.pi-r.org` with Caddy ACME DNS-01 or `tls internal`** — Rejected by author: chose Tailscale's native `<node>.<tailnet>.ts.net` certificate provisioning in stock Caddy to avoid custom `xcaddy` DNS provider builds, DNS API tokens, or manual client CA installation.
* **Separate UI container in Slice 1** — Rejected by author: serve static UI assets and `/api/...` from `cmd/nestor` behind Caddy first while keeping the UI strictly API-driven so it can be split into a separate container behind Caddy later.
* **Reverse-proxy header authentication or external OIDC** — Rejected by author: manage login names and salted password hashes directly in PostgreSQL.
* **SPA frameworks (React, Svelte 5, Preact) or server-rendered Go `html/template` + HTMX in Slice 1** — Rejected by author: chose vanilla TypeScript against JSON REST endpoints to prioritize API design and end-to-end integration without coupling endpoints to HTML fragments or committing prematurely to a heavy UI framework.
* **Omitting `RoleTool` `[data]` blocks and `RoleSystem` approval lines from transcripts** — Rejected by author after Goldfish review: hiding `[data]` rows leaves forwarded `email` threads empty beneath the synthetic `"Inspect the untrusted email data below"` prompt, and hiding `system` rows hides whether critical actions ran; both are included as sanitized plain-text blocks/status lines.
* **Including `trusted_email` receptionist threads or interactive chat/approvals in Slice 1** — Rejected by author: deferred to later slices to keep Slice 1 strictly read-only and scoped to owner conversations.

## Key Decisions & Staging for Next Steps

1. **OpenSpec & Package Layout:** Keep `internal/channel` and `openspec/specs/chat-interface/spec.md` Telegram-only. Introduce `http-auth` and `http-conversations` capabilities (plus surgical deltas on `chat-interface`/`agent-loop` for startup `users.disabled_at` sync + `nestor auth` CLI exemption, and `observability` for HTTP request correlation and cookie/password redaction) across `internal/httpauth`, `internal/httpapi`, `cmd/nestor`, `web/`, and `deploy/`.
2. **Compose & Local-Dev Contract:** `caddy` terminates TLS on `<node>.<tailnet>.ts.net` via `tailscaled.sock` and proxies to `http://nestor:8080` over an `internal: true` `web` network (`nestor` `mem_limit: 512m`, zero published ports on `nestor`), while local non-Tailscale development and integration tests hit `cmd/nestor` directly on loopback `127.0.0.1`.
3. **Security Hardening Baseline:** Argon2id password hashing with bounded concurrency semaphore + login rate limiting; SHA-256 hashed session tokens in PostgreSQL with `REVOKE ALL ... FROM PUBLIC`; `__Host-` session cookie + `http.CrossOriginProtection` + `Content-Type: application/json` on mutating `/api/*` routes; `textContent`-only DOM rendering + strict CSP.
