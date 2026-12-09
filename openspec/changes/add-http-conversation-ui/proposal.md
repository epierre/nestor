# Add first-party HTTP API and read-only conversation UI

## Why

Nestor currently serves users solely through Telegram long-polling and `nestor@` email threads. Reviewing earlier conversations across Telegram and email requires scrolling through a chat app or running raw SQL queries against PostgreSQL, and there is no HTTP authentication, session boundary, or frontend build/packaging foundation for upcoming first-party interactive web workflows.

Introducing the smallest vertical HTTP foundation—PostgreSQL-backed password and session authentication provisioned via CLI, read-only JSON REST endpoints for listing and reading `telegram` and `email` conversations, a compiled vanilla TypeScript browser UI embedded into `cmd/nestor` (`embed.FS`) that communicates strictly over `/api/...`, and an isolated `tailscale` sidecar + `caddy` reverse proxy in `deploy/docker-compose.yml` terminating `*.ts.net` TLS via Tailscale Serve with zero host ports or host socket mounts—establishes the end-to-end HTTP security boundary while keeping the UI cleanly decoupled for a future separate container or alternative API clients.

## What changes

- **PostgreSQL schema, startup user-disablement sync & store (`internal/store/postgres/migrations/0018_http_auth_and_conversations.{up,down}.sql`, `internal/store/store.go`, `internal/store/postgres/store.go`, `internal/store/postgres/http_auth.go`, `internal/store/postgres/conversations_read.go`, `internal/testutil/fakes.go`):**
  - Add `web_credentials` (`user_id` PK referencing `users(id) ON DELETE CASCADE`, unique normalized `login_name`, PHC `password_hash`, `disabled_at`, timestamps) and `http_sessions` (`token_hash` SHA-256 PK, indexed `user_id` FK, `created_at`, `expires_at`, `last_seen_at`), with `REVOKE ALL ON TABLE web_credentials, http_sessions FROM PUBLIC` so `mail_indexer_role` receives zero access.
  - Add partial indexes `conversations_owner_user_id ON conversations (user_id, id DESC) WHERE channel IN ('telegram', 'email')`, `email_messages_user_msg_id`, and `email_messages_user_in_reply_to` to support bounded keyset pagination and read-time email subject lookup without adding denormalized columns to `conversations`.
  - Update `SyncAllowlist` on `cmd/nestor` startup so users active on the configured allowlist have `users.disabled_at = NULL`, while users with no remaining active `user_identities` row atomically get `users.disabled_at = now()` and have all `http_sessions` rows deleted.
  - Keep pre-auth login/session/CLI methods on a narrow `httpauth.Store` boundary interface implemented by `*postgres.Store` (and a test fake), preserving `store.RequireUser` on every `store.Store` method (`ListConversations`, `GetConversation`, `ListConversationMessages`).
- **HTTP authentication, rate limiting & admin CLI (`internal/httpauth`, `cmd/nestor/auth.go`, `cmd/nestor/main.go`):**
  - Implement Argon2id password hashing (`m=32768, t=2, p=1`) behind a bounded 2-slot process semaphore (`250ms` timeout -> `429`), constant-work dummy verification for unknown/disabled accounts, and bounded per-IP / per-username `golang.org/x/time/rate` throttling.
  - Issue 32-byte `crypto/rand` session tokens stored only as SHA-256 digests in PostgreSQL, delivered via `__Host-nestor_session` (`HttpOnly; Secure; SameSite=Lax; Path=/`, with `nestor_session` non-`Secure` allowed strictly when `HTTP_INSECURE_COOKIE=true` on loopback listen addresses for local development and tests), and resolved once at the HTTP middleware boundary into `identity.UserID` in `context.Context`.
  - Add `DATABASE_URL`-only administrative CLI subcommand `nestor auth` (`list`, `set-password <user-id> <login-name>`, `disable <user-id>`, `revoke-sessions <user-id>`) reading passwords from `stdin` without requiring `SYSTEM_PROMPT_FILE`, `BRIEFINGS_DIR`, `CREDENTIALS_KEY`, Telegram, or LLM environment variables.
- **JSON REST API & HTTP server (`internal/httpapi`, `internal/config/config.go`, `cmd/nestor/main.go`):**
  - Expose optional plain-HTTP listener when `HTTP_LISTEN_ADDR` is set (disabled by default when unset), supervised jointly with `bot.Run` and drained gracefully on `SIGTERM` with bounded timeouts and periodic expired-session sweeps.
  - Implement `POST /api/auth/login`, `POST /api/auth/logout`, `GET /api/auth/me`, cursor-paginated `GET /api/conversations`, `GET /api/conversations/{id}`, and cursor-paginated `GET /api/conversations/{id}/messages`.
  - Filter strictly to the authenticated user's `'telegram'` and `'email'` conversations (hard-excluding `'trusted_email'` and returning `404` indistinguishably for missing, other-user, or `'trusted_email'` IDs); return `user`, `assistant`, `system` (approval status lines), and `tool` (`[data]\n`-stripped plain-text email/attachment payloads) messages in chronological order.
  - Enforce Go stdlib `http.NewCrossOriginProtection()` and `Content-Type: application/json` on mutating `/api/*` endpoints, `Cache-Control: no-store` on `/api/*`, strict CSP (`default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'`), and content-free `slog` request/auth logs carrying `request_id` and post-auth `user_id`.
- **Embedded vanilla TypeScript UI (`web/`, `deploy/Dockerfile`, `.github/workflows/ci.yml`):**
  - Build a zero-runtime-dependency vanilla TypeScript SPA under `web/` calling strictly `/api/...` endpoints: login screen, signed-in header with `display_name` and Sign out, paginated conversation list with channel/active badges and derived previews/subjects, and paginated read-only transcript viewer rendering `user`, `assistant`, `system` approval notes, and `[data]` email/attachment blocks strictly via DOM `textContent` (zero `innerHTML`).
  - Keep a minimal committed `web/dist/index.html` stub behind an injectable `fs.FS` (`web.DistFS()`) so `go vet ./...` and `go test ./...` pass on clean Go checkouts without Node, while `deploy/Dockerfile` and `.github/workflows/ci.yml` run `npm ci`, `tsc --noEmit`, `vitest run`, and `esbuild` before compiling `cmd/nestor`.
- **Tailscale sidecar + Caddy Compose integration & documentation (`deploy/docker-compose.yml`, `deploy/tailscale/serve.json`, `deploy/Caddyfile`, `deploy/.env.example`, `deploy/compose_test.go`, `AGENTS.md`, `README.md`, `docs/`):**
  - Raise `nestor` `mem_limit` from `256m` to `512m` and keep `nestor` publishing zero host ports.
  - Add an isolated `tailscale` sidecar service (digest-pinned, `TS_USERSPACE=true`, `AllowFunnel: false` via `deploy/tailscale/serve.json`, attached only to `tailscale-egress` and an `internal: true` `web` network shared solely with `nestor`, publishing zero host ports and holding zero Nestor secrets) and an isolated `caddy` reverse proxy running in `network_mode: service:tailscale` (`bind 127.0.0.1` on `:8080`, zero env vars, zero host ports, zero host socket mounts) forwarding requests to `http://nestor:8080`.
  - Add isolation tests in `deploy/compose_test.go` and update `README.md`, `AGENTS.md`, `openspec/config.yaml`, `docs/vision.md`, `docs/architecture.md`, `docs/configuration.md`, and `docs/operations.md`.

## Capabilities

- `http-auth` (new)
- `http-conversations` (new)
- `chat-interface` (modified)
- `agent-loop` (modified)
- `proactive-briefings` (modified)
- `observability` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** Slice 1 exposes zero tool-execution or approval endpoints over HTTP; critical actions remain executable solely via `internal/approval` from Telegram inline callbacks, while `RoleSystem` approval outcome records are surfaced read-only in transcripts.
- **2. Content from tools is untrusted data:** Stored `[data]\n` `RoleTool` email/attachment payloads and model-generated `RoleAssistant` summaries are served as JSON data with `Cache-Control: no-store`, rendered in the browser exclusively via DOM text nodes (`textContent`, never `innerHTML`), and locked down with a zero-inline-script `Content-Security-Policy` plus `http.NewCrossOriginProtection()` on mutating `/api/*` routes.
- **3. Provider-agnostic:** Slice 1 makes zero LLM calls and imports zero vendor SDKs.
- **4. Personal data stays on the host:** All authentication credentials, sessions, conversations, and UI assets are served locally from the self-hosted stack over Tailscale TLS with zero third-party CDNs, fonts, or external auth providers.
- **5. Everything is observable:** Every HTTP request carries an `obs` `request_id` (and `user_id` once authenticated) and emits content-free structured JSON logs (`method`, route, `status`, `latency_ms`) plus structured auth audit events (`login_ok`, `login_failed`, `logout`, `session_rejected`, CLI credential changes) without ever logging passwords, cookies, session tokens, `thread_key`, or message text.
- **6. User-scoped by design:** External web login names and session tokens never pass the `internal/httpauth` middleware boundary; `store.ListConversations`, `store.GetConversation`, and `store.ListConversationMessages` enforce `store.RequireUser`, filter by `user_id`, return `store.ErrConversationNotFound` (`404`) indistinguishably for other-user or `'trusted_email'` conversations, `mail_indexer_role` has zero access to auth/session tables, and startup `SyncAllowlist` disables removed users and purges their HTTP sessions.
- **7. Secrets never live in the repo:** Passwords are read exclusively via `stdin` in `nestor auth set-password` and stored as salted Argon2id hashes; raw session tokens exist only in `HttpOnly` cookies while PostgreSQL stores SHA-256 digests; `tailscale` receives only optional `TS_AUTHKEY`/`TS_EXTRA_ARGS` (zero Nestor, DB, LLM, Telegram, or encryption secrets), and `caddy` receives zero secrets or environment variables.
- **8. Small, reversible steps:** Single additive migration (`0018`) with matching `down.sql` rollback, HTTP server disabled by default when `HTTP_LISTEN_ADDR` is empty, zero changes to existing `conversations` columns or Telegram/email runtime flows, and Beads tasks ordered to reach a running authenticated end-to-end slice early.

## Non-goals

- Sending chat messages, starting `/new` conversations, renaming, closing, or deleting conversations from the Web UI or HTTP API.
- Viewing pending action cards or approving/rejecting critical actions over HTTP.
- Exposing `trusted_email` Tier 2 receptionist conversations in the HTTP API or Web UI.
- Self-service user signup, password-reset emails, OIDC, or trusted reverse-proxy identity-header authentication.
- Custom-domain ACME DNS-01 builds (`xcaddy`), Tailscale Funnel public exposure (`AllowFunnel` stays `false`), or manual client root-CA installation (TLS uses Tailscale MagicDNS `*.ts.net` via Tailscale Serve on the dedicated `tailscale` sidecar).
- Splitting the frontend into a separate runtime container in Slice 1 (deferred while enforcing a strict JSON REST `/api/...` boundary).
- Adding denormalized `title` or `last_message_at` columns or a `'web'` channel check value to `conversations` in Slice 1.

## Impact

- Files touched:
  - `internal/store/postgres/migrations/0018_http_auth_and_conversations.up.sql` (new)
  - `internal/store/postgres/migrations/0018_http_auth_and_conversations.down.sql` (new)
  - `internal/store/store.go`
  - `internal/store/postgres/store.go`
  - `internal/store/postgres/store_test.go`
  - `internal/store/postgres/http_auth.go` (new)
  - `internal/store/postgres/http_auth_test.go` (new)
  - `internal/store/postgres/conversations_read.go` (new)
  - `internal/store/postgres/conversations_read_test.go` (new)
  - `internal/store/postgres/scoping_test.go`
  - `internal/store/postgres/mail_index_test.go`
  - `internal/testutil/fakes.go`
  - `internal/config/config.go`
  - `internal/config/config_test.go`
  - `internal/httpauth/` (new package: Argon2id KDF + semaphore, rate limiter, session cookies, middleware, tests)
  - `internal/httpapi/` (new package: REST handlers, CSRF/CSP/logging middleware, SPA `fs.FS` handler, tests)
  - `cmd/nestor/auth.go` (new)
  - `cmd/nestor/auth_test.go` (new)
  - `cmd/nestor/main.go`
  - `cmd/nestor/main_test.go`
  - `web/` (new frontend workspace: `package.json`, `package-lock.json`, `tsconfig.json`, `embed.go`, `src/*.ts`, `src/*.css`, `src/*.test.ts`, `dist/index.html`)
  - `deploy/Dockerfile`
  - `deploy/tailscale/serve.json` (new)
  - `deploy/Caddyfile` (new)
  - `deploy/docker-compose.yml`
  - `deploy/.env.example`
  - `deploy/compose_test.go`
  - `.github/workflows/ci.yml`
  - `openspec/config.yaml`, `AGENTS.md`, `README.md`, `docs/vision.md`, `docs/architecture.md`, `docs/configuration.md`, `docs/operations.md`
- External dependencies:
  - Go (`go.mod`): promote already-present indirect modules `golang.org/x/crypto` (Argon2id password KDF) and `golang.org/x/time` (`rate.Limiter` login throttling) to direct `require` entries (zero new transitive Go modules).
  - Frontend build-only devDependencies (`web/package.json`, zero runtime npm dependencies): `typescript`, `esbuild`, `vitest`, `jsdom`.
  - Docker Compose (`deploy/docker-compose.yml` / `deploy/Dockerfile`): digest-pinned `tailscale/tailscale:v1.104.7` sidecar image, digest-pinned `caddy:2.10-alpine` reverse-proxy image, and build-stage-only `node:22-alpine` image.
- Database migrations: one additive reversible migration (`0018_http_auth_and_conversations`).
