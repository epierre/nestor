# Design: First-party HTTP API and read-only conversation UI (`add-http-conversation-ui`)

## Context and architecture overview

Slice 1 introduces Nestor's first-party HTTP surface as a thin, read-only vertical slice focused on authentication, session isolation, conversation inspection, and end-to-end deployment behind a dedicated Tailscale sidecar and Caddy reverse proxy:

```text
Browser on tailnet (https://<hostname>.<tailnet>.ts.net)
  │  TLS 1.3 (Tailscale Serve via TS_SERVE_CONFIG, AllowFunnel: false, TS_USERSPACE=true)
  ▼
tailscale sidecar container (networks: tailscale-egress, web [internal: true]; zero host ports, zero Nestor secrets)
  │  plain HTTP proxy http://127.0.0.1:8080 (shared network namespace)
  ▼
caddy container (network_mode: service:tailscale; bind 127.0.0.1:8080; zero env vars, ports, or host socket mounts)
  │  plain HTTP reverse_proxy http://nestor:8080 (over web [internal: true]; header_up X-Forwarded-For {client_ip})
  ▼
nestor container (mem_limit: 512m, read_only: true, cap_drop: [ALL], zero published ports)
  ├── Static UI handler (fs.FS / web.DistFS(): index.html, app.js, app.css + strict CSP)
  └── JSON REST API (/api/...)
        ├── Request-ID + security headers + CrossOriginProtection + JSON Content-Type guard
        ├── /api/auth/{login,logout,me}  ──► internal/httpauth (narrow httpauth.Store)
        │     └── Argon2id 2-slot semaphore + rate limiter + SHA-256 session cookie
        └── Auth middleware (resolves cookie -> identity.WithUser(ctx, userID))
              └── /api/conversations[/{id}[/messages]] ──► store.Store (store.RequireUser)
```

Key structural invariants:
1. **`internal/channel` remains Telegram-only:** `internal/channel` models stateful push/poll messaging transports (`Run` + `Send` with Telegram `chatID`s). Synchronous JSON REST handlers live in `internal/httpapi` and never import `internal/channel` or `internal/agent` in Slice 1.
2. **Strict UI-to-API decoupling:** `web/` is a static client-side TypeScript bundle injected into `internal/httpapi` solely as an `fs.FS`. It fetches data exclusively via `/api/...` JSON endpoints so the static bundle can later move to a standalone container behind Caddy's same-origin path router (`/api/*` -> `nestor`, `/*` -> `ui`) without changing API contracts, cookies, or CORS rules.
3. **Single-boundary identity resolution:** External `login_name` values and raw session cookie tokens never cross `internal/httpauth`. Downstream handlers and `store.Store` methods receive only `identity.UserID` in `context.Context`.

## Database schema (`0018_http_auth_and_conversations`)

### `internal/store/postgres/migrations/0018_http_auth_and_conversations.up.sql`

```sql
CREATE TABLE web_credentials (
    user_id       bigint PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    login_name    text NOT NULL
                  CHECK (login_name ~ '^[a-z0-9._-]{3,64}$'),
    password_hash text NOT NULL
                  CHECK (char_length(password_hash) BETWEEN 32 AND 512),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    disabled_at   timestamptz,
    UNIQUE (login_name)
);

CREATE TABLE http_sessions (
    token_hash   bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    user_id      bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL DEFAULT now()
);

-- Foreign-key and expiry indexes for CASCADE/revocation and background sweeps.
CREATE INDEX http_sessions_user_id_idx ON http_sessions (user_id);
CREATE INDEX http_sessions_expires_at_idx ON http_sessions (expires_at);

-- Partial index covering owner conversation listing across open and closed Telegram + email rows.
CREATE INDEX conversations_owner_user_id_idx
    ON conversations (user_id, id DESC)
    WHERE channel IN ('telegram', 'email');

-- Partial indexes supporting read-time email thread subject lookup by thread_key.
CREATE INDEX email_messages_user_msg_id_idx
    ON email_messages (user_id, message_id)
    WHERE message_id <> '';

CREATE INDEX email_messages_user_in_reply_to_idx
    ON email_messages (user_id, in_reply_to)
    WHERE in_reply_to <> '';

REVOKE ALL ON TABLE web_credentials, http_sessions FROM PUBLIC;
```

### `internal/store/postgres/migrations/0018_http_auth_and_conversations.down.sql`

```sql
DROP INDEX IF EXISTS email_messages_user_in_reply_to_idx;
DROP INDEX IF EXISTS email_messages_user_msg_id_idx;
DROP INDEX IF EXISTS conversations_owner_user_id_idx;
DROP TABLE IF EXISTS http_sessions;
DROP TABLE IF EXISTS web_credentials;
```

### Startup `SyncAllowlist` user disablement & session revocation

Today `SyncAllowlist` in `internal/store/postgres/store.go` disables removed `ALLOWED_TELEGRAM_USERS` entries on `user_identities` without touching `users.disabled_at`. Within the same transaction in `SyncAllowlist`:
1. When enabling/upserting an allowlisted identity, set `users.disabled_at = NULL` alongside updating `display_name`.
2. After marking unlisted `user_identities` rows `disabled_at = now()`, mark any user who no longer has any active `user_identities` row disabled (`UPDATE users u SET disabled_at = now() WHERE u.disabled_at IS NULL AND NOT EXISTS (SELECT 1 FROM user_identities i WHERE i.user_id = u.id AND i.disabled_at IS NULL)`) and delete their sessions (`DELETE FROM http_sessions WHERE user_id IN (SELECT id FROM users WHERE disabled_at IS NOT NULL)`).

Both login verification and per-request session lookup additionally enforce:
`u.disabled_at IS NULL AND wc.disabled_at IS NULL AND EXISTS (SELECT 1 FROM user_identities i WHERE i.user_id = u.id AND i.disabled_at IS NULL)`
so removing a user from `ALLOWED_TELEGRAM_USERS` or disabling their web login via `nestor auth disable` revokes access immediately.

## Authentication, password KDF, sessions, and CSRF/cookie model (`internal/httpauth`)

### Narrow pre-auth store interface

To preserve `store.Store`'s `store.RequireUser` contract (enforced via reflection in `TestUnscopedCallReturnsError`), pre-auth and admin CLI operations live on `httpauth.Store` (implemented by `*postgres.Store` and an in-memory test fake), never on `store.Store`:
- `GetWebCredentialByLogin(ctx, loginName string) (WebCredentialRecord, error)` (returns `UserID`, `DisplayName`, `LoginName`, `PasswordHash`, `Active bool`)
- `CreateHTTPSession(ctx, tokenHash []byte, userID identity.UserID, createdAt, expiresAt time.Time) error`
- `ResolveHTTPSession(ctx, tokenHash []byte, now time.Time) (SessionUser, error)` (verifies `s.expires_at > now`, active user/credential predicate, and throttles `last_seen_at` updates to once per `5m` to avoid write amplification on read-only `GET`s)
- `DeleteHTTPSession(ctx, tokenHash []byte) error`
- `DeleteUserHTTPSessions(ctx, userID identity.UserID) (int64, error)`
- `DeleteExpiredHTTPSessions(ctx, now time.Time) (int64, error)`
- Admin CLI methods: `ListAuthUsers`, `UpsertWebCredential` (atomically rotates `login_name`/`password_hash`, clears `disabled_at`, and deletes existing `http_sessions` for that `user_id`), `DisableWebCredential` (sets `web_credentials.disabled_at = now()` and deletes `http_sessions` for that `user_id`).

### Argon2id sizing, concurrency semaphore, and anti-enumeration

- **Format & parameters:** Argon2id (`golang.org/x/crypto/argon2.IDKey`) encoded in standard PHC format `$argon2id$v=19$m=32768,t=2,p=1$<base64-raw-salt>$<base64-raw-key>` (`16`-byte CSPRNG salt, `32`-byte key, `32 MiB` memory, `2` passes, `1` lane), compared with `crypto/subtle.ConstantTimeCompare`.
- **Memory ceiling:** Process-wide 2-slot buffered channel semaphore (`maxConcurrentHashes = 2`, peak KDF RAM `<= 64 MiB` inside the `512m` container). Waiting longer than `250ms` for a slot aborts before allocation with HTTP `429 Too Many Requests`.
- **Constant-work dummy hash:** At startup, `httpauth.Authenticator` generates a random dummy Argon2id hash. Unknown `login_name`, disabled `web_credentials`, or disabled `users` execute `VerifyPassword` against the dummy hash *inside the same 2-slot semaphore* and return an identical `401` JSON error (`invalid_credentials`).
- **Rate limiting:** Bounded in-memory `golang.org/x/time/rate` limiters keyed by client IP (`RemoteAddr`, or `X-Forwarded-For` *only* when `HTTP_TRUST_PROXY_HEADERS=true` on the isolated internal `web` network) and normalized `login_name` (e.g., burst `5`, refill `1` every `12s`, max `4096` tracked keys with oldest-entry eviction) reject brute-force bursts with `429` before touching Postgres or the Argon2id semaphore.
- **Password validation:** `12..128` UTF-8 bytes after stripping trailing `\r\n`; rejects NUL bytes and ASCII control characters (`< 0x20` or `0x7f`). `login_name` is trimmed, lowercased, and validated against `^[a-z0-9._-]{3,64}$`.

### Session cookies and same-tailnet CSRF defense

- **Token generation:** `32` bytes from `crypto/rand` encoded with `base64.RawURLEncoding` (43 chars) in the cookie; only `sha256.Sum256(rawTokenBytes)` (`32` bytes) is persisted in `http_sessions.token_hash`.
- **TTL & sweeps:** Configurable `HTTP_SESSION_TTL` (default `168h` / 7 days, fixed expiry). A background goroutine in `cmd/nestor` sweeps `DeleteExpiredHTTPSessions` hourly when HTTP is enabled.
- **Cookie attributes:**
  - Default (HTTPS behind Caddy): `__Host-nestor_session=<token>; Path=/; Max-Age=<ttl>; HttpOnly; Secure; SameSite=Lax` (no `Domain` attribute).
  - Local loopback dev opt-in (`HTTP_INSECURE_COOKIE=true`, permitted at `config.Load` **only** when `HTTP_LISTEN_ADDR` host is `127.0.0.1`, `::1`, or `localhost`): `nestor_session=<token>; Path=/; Max-Age=<ttl>; HttpOnly; SameSite=Lax`. Setting `HTTP_INSECURE_COOKIE=true` with a non-loopback `HTTP_LISTEN_ADDR` (such as `:8080` in Docker Compose) is a fatal startup config error.
- **CSRF protection across sibling `*.<tailnet>.ts.net` nodes:** Because `ts.net` is on the Public Suffix List, all machines in `<tailnet>.ts.net` are *same-site*, so `SameSite=Lax` alone does not isolate sibling tailnet nodes. All non-`GET`/`HEAD` `/api/*` routes enforce:
  1. Go stdlib `http.NewCrossOriginProtection()` (`Sec-Fetch-Site` and `Origin` vs `Host` verification).
  2. Strict `Content-Type` media-type check (`application/json`, forcing CORS preflight across origins—with zero `Access-Control-Allow-Origin` headers emitted—and blocking HTML `<form>` submissions).
  3. `http.MaxBytesReader` (`4096` bytes on auth endpoints).

## Admin CLI (`cmd/nestor/auth.go`)

Follows `cmd/nestor/db.go` (`DATABASE_URL` required; logs sent to `os.Stderr`; opens store and runs migrations; exempt from `SYSTEM_PROMPT_FILE`, `BRIEFINGS_DIR`, `CREDENTIALS_KEY`, `TELEGRAM_BOT_TOKEN`, and `LLM_*`):

```text
nestor auth list
nestor auth set-password <user-id> <login-name>   # reads single-line password from stdin
nestor auth disable <user-id>
nestor auth revoke-sessions <user-id>
```

- `nestor auth list` prints a tab-aligned table (`USER_ID`, `DISPLAY_NAME`, `USER_STATUS`, `LOGIN_NAME`, `WEB_STATUS`, `ACTIVE_SESSIONS`) with user-controlled strings sanitized via `escapeTerminal`.
- `nestor auth set-password` verifies `<user-id>` exists in `users` (returning an actionable error if missing), hashes the `stdin` password with Argon2id, upserts `web_credentials` (`disabled_at = NULL`), revokes existing `http_sessions` for that user, and emits a content-free structured audit log (`event = "web_credential_updated"`, `user_id`, `login_name`).
- `nestor auth disable` sets `web_credentials.disabled_at = now()` and deletes all `http_sessions` for `<user-id>`; `nestor auth revoke-sessions` deletes all `http_sessions` for `<user-id>` without disabling future logins.

## Read-only conversation & transcript REST API (`internal/httpapi`)

### Endpoints and error envelope

All `/api/*` responses set `Content-Type: application/json; charset=utf-8` and `Cache-Control: no-store`. Errors use a uniform envelope:

```json
{"error": {"code": "unauthorized", "message": "authentication required"}}
```

Status codes: `400` (`bad_request`), `401` (`unauthorized` / `invalid_credentials`), `403` (`csrf_rejected`), `404` (`not_found`), `405` (`method_not_allowed`), `413` (`request_too_large`), `415` (`unsupported_media_type`), `429` (`rate_limited`), `500` (`internal_error`). Unknown `/api/*` routes always return JSON `404` (never SPA HTML).

1. **`POST /api/auth/login`** — Body `{"login_name": "...", "password": "..."}`. On success, sets session cookie and returns `200 {"user": {"id": 1, "display_name": "Étienne", "login_name": "etienne"}}`. On invalid login/password or disabled user/login, returns `401 {"error": {"code": "invalid_credentials", "message": "invalid login name or password"}}`.
2. **`POST /api/auth/logout`** — Requires CSRF/JSON check (`{}` body accepted). Deletes the caller's session row (if cookie present), clears the session cookie (`Max-Age=-1`), and returns `200 {"ok": true}`.
3. **`GET /api/auth/me`** — Requires valid session (`401` otherwise). Returns `200 {"user": {"id": 1, "display_name": "Étienne", "login_name": "etienne"}}`.
4. **`GET /api/conversations?limit=30&cursor=<opaque>`** — Requires valid session; calls `store.ListConversations(ctx, user, filter)`:
   - Filters `WHERE c.user_id = $1 AND c.channel IN ('telegram', 'email')` (hard-excluding `'trusted_email'`).
   - Uses `LATERAL` subqueries against `messages_recent` (`(user_id, conversation_id, id DESC)`) and `email_messages` (`WHERE em.user_id = c.user_id AND (em.message_id = c.thread_key OR em.in_reply_to = c.thread_key)` `ORDER BY em.sent_at ASC, em.id ASC LIMIT 1`) to compute:
     - `message_count`: total stored rows in `messages` for that `(user_id, conversation_id)` across `role IN ('user', 'assistant', 'system', 'tool')` (matching the transcript endpoint 1:1).
     - `last_message_at`: `created_at` of newest message row, or `null` when `message_count == 0`.
     - `activity_at`: `COALESCE(last_message_at, started_at)` used for deterministic sorting `(activity_at DESC, id DESC)` and base64url keyset cursor `(activity_at_unix_nano, id)`.
     - `title`: for `channel == "email"`, sanitized `email_messages.subject` when available (empty string otherwise); for `channel == "telegram"`, `""` (UI renders `"Telegram conversation"`). Raw `thread_key` is **not** exposed as the title and is omitted from logs.
     - `preview`: newest `role IN ('user', 'assistant')` message content (falling back to `[data]\n`-stripped `role = 'tool'` or `role = 'system'` only if no `user`/`assistant` row exists), whitespace-collapsed and rune-truncated to `160` runes (`LEFT(..., 640)` in SQL + UTF-8 rune trim in Go).
     - `started_at`, `ended_at` (nullable RFC 3339; UI renders `"Active"` badge only when `channel == "telegram" && ended_at == nil`).
   - `limit` defaults to `30` and is capped at `100`. Response: `{"conversations": [...], "next_cursor": "..."}`.
5. **`GET /api/conversations/{id}`** — Requires valid session; calls `store.GetConversationSummary(ctx, user, id)`. Returns `200 {"conversation": {...}}` or `404` when `id` is invalid, does not exist, belongs to another user, or has `channel = 'trusted_email'`.
6. **`GET /api/conversations/{id}/messages?limit=50&before_id=<msg_id>`** — Requires valid session; calls `store.ListConversationMessages(ctx, user, id, beforeID, limit)`:
   - First verifies conversation ownership and `channel IN ('telegram', 'email')`, returning `store.ErrConversationNotFound` (`404`) otherwise.
   - Queries `messages` using `messages_recent` (`WHERE user_id = $1 AND conversation_id = $2 AND ($3 = 0 OR id < $3) ORDER BY id DESC LIMIT $4 + 1`), reverses the slice in Go so messages return in chronological (`id ASC`) order, and reports `has_more` + `next_before_id` (oldest returned `id` when `has_more` is true). `limit` defaults to `50` and is capped at `200`.
   - Maps each message to a structured DTO without raw `[data]\n` internal prefixes:
     - `role = "user"` -> `{"id": 10, "role": "user", "kind": "message" | "synthetic_trigger", "content": "...", "created_at": "..."}` (`kind = "synthetic_trigger"` when content matches bracketed system-generated markers `"[Scheduled ... briefing]"`, `"[Manual ... briefing]"`, `"[Catch-up ... briefing]"`, or `"[Owner forwarded an email without additional commentary. Inspect the untrusted email data below.]"`).
     - `role = "assistant"` -> `{"id": 11, "role": "assistant", "kind": "message", "content": "...", "created_at": "..."}`.
     - `role = "tool"` -> `strings.TrimPrefix(content, "[data]\n")` -> `{"id": 12, "role": "tool", "kind": "email_data", "content": "...", "created_at": "..."}`.
     - `role = "system"` -> `{"id": 13, "role": "system", "kind": "approval_status", "content": "...", "created_at": "..."}`.

## Frontend architecture, build, lint, test, and serving model (`web/`)

- **Stack & layout:** Zero-runtime-dependency vanilla TypeScript (`ES2022` + DOM types) under `web/`:
  - `web/src/api.ts`: typed `fetch` client (`credentials: "same-origin"`, `Content-Type: application/json` on `POST`s, automatic `401` interception that clears in-memory state and switches to the login view).
  - `web/src/app.ts` & `web/src/render.ts`: hash/state router (`login` vs `conversations` split-pane/mobile-list view), conversation list with `"Load older conversations"` pagination, transcript pane with `"Load earlier messages"` pagination, distinct visual styling for `user` bubbles, `synthetic_trigger` pills, `assistant` bubbles (`white-space: pre-wrap`), collapsible/boxed plain-text `email_data` quoted/attachment blocks, compact `approval_status` system lines, and an explicit footer banner (*"Read-only view — send messages and approve actions in Telegram or email"*).
  - **Hard XSS invariant:** All dynamic strings (`display_name`, `title`, `preview`, `content`, error messages) are bound exclusively via `element.textContent` / `document.createTextNode`. `innerHTML`, `outerHTML`, and `insertAdjacentHTML` are banned and checked by unit tests.
  - `web/src/index.html` & `web/src/styles.css`: static shell and responsive CSS copied into `web/dist/` during build.
- **Clean-checkout `go test ./...` seam:** `web/embed.go` embeds `dist/*` (`//go:embed dist`) and exposes `func DistFS() fs.FS`. A minimal placeholder `web/dist/index.html` is tracked in git while generated `web/dist/app.js` and `web/dist/styles.css` are gitignored. Go unit tests (`go test ./...`) inject `fstest.MapFS` into `httpapi.NewServer` and compile immediately in any fresh git worktree without Node installed.
- **Build, lint/typecheck, and test commands (enforced in `.github/workflows/ci.yml` and documented in `AGENTS.md` / `openspec/config.yaml`):**
  - `npm --prefix web ci`
  - `npm --prefix web run check` (`tsc --noEmit` with `strict: true`, `noUncheckedIndexedAccess: true` + forbidden-`innerHTML` source check)
  - `npm --prefix web test` (`vitest run` with `jsdom` testing login, logout, `401` state wipe, conversation list pagination, transcript rendering of all four roles/kinds, and HTML/script payload escaping)
  - `npm --prefix web run build` (`esbuild` bundling `web/src/app.ts` -> `web/dist/app.js` + copying `index.html` and `styles.css`)
- **Multi-stage Docker packaging (`deploy/Dockerfile`):**
  1. `FROM node:22.15.0-alpine3.21@sha256:... AS web-build`: copies `web/package*.json` and `web/`, runs `npm ci && npm run check && npm run build`.
  2. `FROM golang:1.27.3-alpine@... AS build`: copies `go.*`, `cmd`, `internal`, `web/embed.go`, and `COPY --from=web-build /web/dist ./web/dist`, then builds static `/nestor`.
  3. `FROM scratch`: unchanged (`ca-certificates.crt` + `/nestor`, `USER 65534:65534`) — zero Node binary or `node_modules` in the runtime image.

## Deployment, Tailscale sidecar + Caddy proxy, and observability (`deploy/`, `cmd/nestor`)

### Configuration (`internal/config/config.go`, `deploy/.env.example`)

Tier 1 Host / Bootstrap optional environment variables on `nestor`:
- `HTTP_LISTEN_ADDR`: TCP listen address (default `""` = HTTP server disabled; set to `:8080` in `deploy/docker-compose.yml` when fronted by `caddy`, or `127.0.0.1:8080` for local dev).
- `HTTP_SESSION_TTL`: positive duration for session lifetime (default `168h`).
- `HTTP_INSECURE_COOKIE`: boolean (default `false`); valid **only** when `HTTP_LISTEN_ADDR` host is loopback (`127.0.0.1`, `::1`, `localhost`).
- `HTTP_TRUST_PROXY_HEADERS`: boolean (default `false`; set to `true` in `deploy/docker-compose.yml` where `nestor` is reachable only from `caddy` on the `internal: true` `web` network so per-IP rate limiting uses the right client IP).

Tier 1 Host variables for the Tailscale sidecar in `deploy/.env.example`:
- `TAILSCALE_HOSTNAME`: Tailnet MagicDNS node name (`hostname` on the `tailscale` Compose service; defaults to `nestor`, producing `https://<hostname>.<tailnet>.ts.net`).
- `TS_AUTHKEY`: Optional Tailscale pre-auth key or OAuth client secret for headless enrollment (`tskey-auth-...`); when empty, `containerboot` prints an interactive login URL in `docker compose logs tailscale`.
- `TS_EXTRA_ARGS`: Optional extra flags appended to `tailscale up` (for example `--advertise-tags=tag:nestor` when authenticating with an OAuth client secret).

### Docker Compose isolation (`deploy/docker-compose.yml`, `deploy/tailscale/serve.json`, `deploy/Caddyfile`, `deploy/compose_test.go`)

- **`nestor` service:**
  - `mem_limit: 512m` (doubled from `256m`).
  - `ports`: none (`len(Ports) == 0`).
  - Joins new `web` (`internal: true`) network alongside its existing networks; sets `HTTP_LISTEN_ADDR: ${HTTP_LISTEN_ADDR:-:8080}` and `HTTP_TRUST_PROXY_HEADERS: "true"`.
- **`tailscale` service (dedicated sidecar):**
  - Digest-pinned `tailscale/tailscale:v1.104.7@sha256:72c1e19e0aedca96b8533bbb0b4368564410ff20b17e53b804eb6c1f04a31be4`, `hostname: ${TAILSCALE_HOSTNAME:-nestor}`, `mem_limit: 128m`, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`, zero published host ports.
  - Networks: **only** `tailscale-egress` (outbound WireGuard/DERP/control-plane and Let's Encrypt connectivity) and `web` (`internal: true`, shared solely with `nestor`). Zero connectivity to `database`, `default` (LiteLLM), `mcp`, `mcp-egress`, or `sandbox`.
  - Environment: **only** `TS_USERSPACE: "true"` (avoids `/dev/net/tun` and `NET_ADMIN`/`NET_RAW`), `TS_STATE_DIR: /var/lib/tailscale`, `TS_SERVE_CONFIG: /config/serve.json`, `TS_AUTHKEY: ${TS_AUTHKEY:-}`, and `TS_EXTRA_ARGS: ${TS_EXTRA_ARGS:-}` (zero Nestor, DB, LLM, Telegram, or encryption secrets).
  - Volumes: `./tailscale:/config:ro` (directory mount per Tailscale containerboot guidance so Serve config updates cleanly) and persistent `tailscale-state:/var/lib/tailscale`.
  - `deploy/tailscale/serve.json`:
    ```json
    {
      "TCP": {
        "443": {
          "HTTPS": true
        }
      },
      "Web": {
        "${TS_CERT_DOMAIN}:443": {
          "Handlers": {
            "/": {
              "Proxy": "http://127.0.0.1:8080"
            }
          }
        }
      },
      "AllowFunnel": {
        "${TS_CERT_DOMAIN}:443": false
      }
    }
    ```
- **`caddy` service (isolated reverse proxy in `tailscale` netns):**
  - Pinned `caddy:2.10.2-alpine@sha256:...` image, `mem_limit: 128m`, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`.
  - `depends_on: { tailscale: { condition: service_started } }` and `network_mode: "service:tailscale"` (zero `networks`, zero `ports`, zero host `tailscaled.sock` mounts, and **zero environment variables**, enforced in `deploy/compose_test.go`). Sharing the `tailscale` container's network namespace lets Tailscale Serve proxy to `127.0.0.1:8080` while Caddy reaches `nestor:8080` over the `web` (`internal: true`) network, keeping `nestor` off the `tailscale` namespace and keeping Caddy positioned for future `/api/*` vs `/*` routing.
  - Volumes: `./Caddyfile:/etc/caddy/Caddyfile:ro`, `caddy-data:/data`, `caddy-config:/config`.
  - `deploy/Caddyfile`:
    ```caddyfile
    {
        admin off
        auto_https off
        servers {
            trusted_proxies static 127.0.0.1/32 ::1/128
            trusted_proxies_strict
        }
    }

    :8080 {
        bind 127.0.0.1
        encode zstd gzip
        reverse_proxy nestor:8080 {
            header_up X-Forwarded-For {client_ip}
        }
    }
    ```
    Why this Caddyfile configuration matters:
    - `:8080` with `bind 127.0.0.1` accepts plain HTTP strictly on loopback inside the sidecar network namespace while preserving the incoming `Host: <hostname>.<tailnet>.ts.net` header needed by Go's `http.NewCrossOriginProtection()`.
    - `trusted_proxies static 127.0.0.1/32 ::1/128` + `trusted_proxies_strict` resolves the rightmost untrusted IP from Tailscale Serve's `X-Forwarded-For`, and `header_up X-Forwarded-For {client_ip}` overwrites the upstream header instead of letting Caddy append `127.0.0.1` (which would otherwise cause `httpauth.ClientIP`'s rightmost-IP parser to collapse all tailnet clients into a single `127.0.0.1` rate-limit key).

### Daemon lifecycle and observability (`cmd/nestor/main.go`, `internal/httpapi`)

- When `cfg.HTTPListenAddr != ""`, `cmd/nestor` configures `http.Server` with `ReadHeaderTimeout: 5s`, `ReadTimeout: 15s`, `WriteTimeout: 30s`, `IdleTimeout: 60s`, `MaxHeaderBytes: 64 << 10`, and a content-safe `slog`-backed `ErrorLog`.
- `bot.Run` and `httpServer.ListenAndServe` are supervised jointly: if either returns a non-shutdown error, the root context is cancelled, `httpServer.Shutdown` runs with a `10s` drain timeout, and `nestor` exits non-zero.
- HTTP middleware attaches `obs.WithRequestID(ctx, obs.NewRequestID())` (also setting `X-Request-Id` on the response) and, after session authentication, `identity.WithUser(ctx, userID)`. Access and auth audit logs record only `method`, matched route pattern (e.g. `"GET /api/conversations/{id}/messages"`), `status`, `latency_ms`, and bounded auth `reason` codes—never `Cookie`, `Set-Cookie`, `Authorization`, request/response bodies, passwords, session tokens, `thread_key`, or message text.

## External dependencies

| Dependency | Scope | Justification |
|---|---|---|
| `golang.org/x/crypto` (`v0.59.0`, promoted from indirect in `go.mod`) | Go backend (`internal/httpauth`) | Provides `argon2.IDKey` memory-hard password KDF (Go stdlib has no Argon2 or bcrypt package; zero new transitive modules). |
| `golang.org/x/time` (`v0.15.0`, promoted from indirect in `go.mod`) | Go backend (`internal/httpauth`) | Provides `rate.Limiter` token-bucket throttling on `/api/auth/login` to prevent brute-force floods (zero new transitive modules). |
| `typescript` | `web/` npm `devDependencies` (build/CI only) | Static type-checking (`tsc --noEmit`) for the vanilla TypeScript browser client. |
| `esbuild` | `web/` npm `devDependencies` (build/CI only) | Bundles `web/src/app.ts` into static `web/dist/app.js` for `embed.FS` with zero runtime JS dependencies. |
| `vitest` + `jsdom` | `web/` npm `devDependencies` (test/CI only) | Runs headless DOM unit tests for API auth state, pagination, plain-text rendering, and XSS/no-`innerHTML` checks in CI. |
| `node:22-alpine` (digest-pinned) | `deploy/Dockerfile` build stage only | Compiles `web/` TypeScript assets during `docker compose build nestor`; omitted from the `FROM scratch` runtime image. |
| `tailscale/tailscale:v1.104.7` (digest-pinned) | `deploy/docker-compose.yml` `tailscale` service | Dedicated userspace Tailscale sidecar (`TS_USERSPACE=true`, `AllowFunnel: false`) terminating `*.ts.net` TLS via Tailscale Serve with zero host ports or host socket mounts. |
| `caddy:2.10-alpine` (digest-pinned) | `deploy/docker-compose.yml` `caddy` service | Loopback reverse proxy in `network_mode: service:tailscale` (`bind 127.0.0.1:8080`) compressing responses and forwarding client IPs to `nestor:8080` over the `internal: true` `web` network. |

## Failure modes

- **Model provider / LiteLLM down:** Zero impact on the HTTP UI or REST API. Slice 1 makes no model calls; users can still sign in, list conversations, and read historical transcripts while LiteLLM is unreachable.
- **PostgreSQL down:**
  - `POST /api/auth/login`, `GET /api/auth/me`, and `/api/conversations*` fail closed with HTTP `500 {"error": {"code": "internal_error", "message": "internal server error"}}` and log a correlated `slog.ErrorContext` entry (`request_id`, route, error) without leaking SQL credentials or issuing partial sessions.
  - Static shell assets (`/`, `/app.js`, `/styles.css`) continue serving from in-memory `embed.FS` so the browser renders an actionable error banner rather than a blank white page.
  - `nestor auth` CLI commands exit non-zero with a connection error before mutating state.
- **Telegram API unreachable:** `httpServer` continues serving authenticated conversation reads while `bot.Run` retries long-polling independently; only a fatal unrecoverable channel exit cancels the daemon.
- **Tailscale sidecar unauthenticated, invalid `TS_AUTHKEY`, or HTTPS certificates disabled on tailnet:** `tailscale` fails node enrollment or Serve TLS setup loudly in `docker compose logs tailscale` while `nestor`, Telegram polling, reminders, briefings, and `mail-indexer` continue operating normally (since `nestor` has no startup `depends_on: tailscale` or `caddy`).
- **Concurrent login brute-force flood:** Per-IP and per-login `rate.Limiter` plus the 2-slot Argon2id semaphore (`250ms` timeout) cap authentication RAM at `<= 64 MiB` inside the `512m` container and shed excess login traffic with HTTP `429`, keeping Telegram turns, briefings, and mail intake responsive.
