# http-conversations Specification

## Purpose
Exposes an optional HTTP server, read-only user-scoped JSON REST endpoints for listing and reading `telegram` and `email` conversations, an embedded vanilla TypeScript conversation reader UI, and an isolated Tailscale sidecar and Caddy reverse proxy in Docker Compose.

## Requirements

### Requirement: Optional HTTP server lifecycle
When `HTTP_LISTEN_ADDR` is unset or empty, `cmd/nestor` SHALL NOT start an HTTP listener. When `HTTP_LISTEN_ADDR` is set, `cmd/nestor` SHALL run the HTTP server with bounded read/write/idle timeouts, supervise it jointly with the Telegram loop, periodically purge expired `http_sessions` rows, and drain in-flight requests within a bounded timeout on shutdown.

#### Scenario: HTTP server disabled by default when HTTP_LISTEN_ADDR is unset
- **WHEN** `cmd/nestor` starts with `HTTP_LISTEN_ADDR` unset
- **THEN** no TCP HTTP listener is opened and Telegram polling and background schedulers run normally

#### Scenario: HTTP server starts with configured address and drains cleanly on cancellation
- **WHEN** `cmd/nestor` runs with `HTTP_LISTEN_ADDR=127.0.0.1:0` (or an ephemeral loopback port) and receives shutdown cancellation
- **THEN** the HTTP server accepts requests while running and shuts down cleanly within the drain timeout without leaking listeners

### Requirement: User-scoped conversation listing and derived metadata
`GET /api/conversations` SHALL require a valid session, return only the user's `'telegram'` and `'email'` conversations (excluding `'trusted_email'`) ordered by `COALESCE(last_message_at, started_at) DESC, id DESC` with keyset pagination (`limit` default `30`, max `100`) and `Cache-Control: no-store`, and derive `message_count`, `last_message_at`, email subject `title`, and `<=160`-rune plain-text `preview` with zero added `conversations` columns.

#### Scenario: Two-user isolation and trusted_email exclusion on conversation list
- **WHEN** user A owns an open `'telegram'` conversation, a closed `'telegram'` conversation, an `'email'` conversation whose indexed email has subject `"Tax documents"`, and a `'trusted_email'` receptionist conversation, while user B owns a `'telegram'` conversation containing `"User B secret"`, and user A calls `GET /api/conversations`
- **THEN** HTTP `200` returns only user A's two `'telegram'` conversations and one `'email'` conversation (with `title: "Tax documents"`), omits user A's `'trusted_email'` conversation and all of user B's conversations, and includes `Cache-Control: no-store`

#### Scenario: Deterministic activity sorting and keyset pagination
- **WHEN** user A has 3 conversations—an older open `'telegram'` conversation that just received a new message, a closed `'telegram'` conversation with an earlier `last_message_at`, and a 0-message open `'telegram'` conversation—and requests `GET /api/conversations?limit=2` followed by `GET /api/conversations?limit=2&cursor=<next_cursor>`
- **THEN** page 1 returns the two most recently active conversations in descending `COALESCE(last_message_at, started_at)` order with a non-empty `next_cursor`, and page 2 returns the remaining conversation without duplicates or omissions

### Requirement: User-scoped conversation detail and read-only boundary
`GET /api/conversations/{id}` and `GET /api/conversations/{id}/messages` SHALL require an authenticated session, MUST return an identical HTTP `404` JSON error when `{id}` is missing, belongs to another user, or has channel `'trusted_email'`, and SHALL reject mutating methods on conversation routes with HTTP `405` JSON and unknown `/api/*` paths with HTTP `404` JSON.

#### Scenario: Other-user and trusted_email conversation IDs return indistinguishable 404
- **WHEN** authenticated user A requests `GET /api/conversations/{id}` or `GET /api/conversations/{id}/messages` for (a) a nonexistent ID, (b) user B's `'telegram'` conversation ID, and (c) user A's own `'trusted_email'` conversation ID
- **THEN** all three requests return HTTP `404` with the identical `"not_found"` JSON error envelope

#### Scenario: Read-only HTTP boundary rejects conversation mutations and unknown API paths
- **WHEN** an authenticated client sends `POST`, `PUT`, `PATCH`, or `DELETE` to `/api/conversations` or `/api/conversations/{id}`, or `GET /api/unknown`
- **THEN** mutating methods on conversation routes return HTTP `405` JSON and `/api/unknown` returns HTTP `404` JSON rather than HTML

### Requirement: Paginated transcript reading across message roles
`GET /api/conversations/{id}/messages` SHALL paginate chronologically using `before_id` and bounded `limit` (default `50`, max `200`) and return all four stored roles matching `message_count`: `user` (marking bracketed briefing and pure-forward prompts as `kind: "synthetic_trigger"`), `assistant` (`kind: "message"`), `tool` (`kind: "email_data"` with leading `"[data]\n"` stripped), and `system` (`kind: "approval_status"`).

#### Scenario: Email and Telegram transcripts include sanitized [data] blocks, system approval lines, and cursor pagination
- **WHEN** user A's `'email'` conversation contains a pure-forward `RoleUser` placeholder, a `"[data]\nSubject: Invoice\nBody:\nPlease review"` `RoleTool` message, a `RoleAssistant` reply, and a `"Pending action abc was approved and ran."` `RoleSystem` note, and user A paginates `GET /api/conversations/{id}/messages?limit=2` using `next_before_id`
- **THEN** the combined pages return all 4 messages in ascending `id` order matching `message_count == 4`, with `kind: "synthetic_trigger"` on the placeholder, `kind: "email_data"` and `"Subject: Invoice\nBody:\nPlease review"` (without `"[data]\n"`) on the `tool` row, `kind: "message"` on the `assistant` row, and `kind: "approval_status"` on the `system` row

### Requirement: Embedded vanilla TypeScript UI and XSS hardening
`cmd/nestor` SHALL serve the vanilla TypeScript static UI from an `fs.FS` (with a tracked fallback asset so `go test ./...` compiles without Node). The UI SHALL communicate strictly via `/api/...`, clear rendered state to show login on HTTP `401`, render all dynamic text solely via DOM text nodes (never `innerHTML`), and include a `Content-Security-Policy` with `default-src 'none'`, `script-src 'self'`, and `frame-ancestors 'none'`.

#### Scenario: Adversarial HTML and script tags in messages render inertly as plain text
- **WHEN** an assistant reply or `[data]` email block contains `<img src=x onerror=alert(1)><script>fetch('https://evil.example')</script>` and user A opens that conversation in the UI
- **THEN** the UI renders the literal characters as escaped text nodes with zero `<script>` or `<img>` elements inserted into the message container, and the HTTP response carries `Content-Security-Policy` including `default-src 'none'` and `script-src 'self'`

#### Scenario: Expired session clears rendered conversation state on 401
- **WHEN** user A is viewing a conversation transcript in the UI, their session expires or is revoked, and user A selects another conversation
- **THEN** receiving HTTP `401` immediately clears the rendered conversation list and transcript DOM and displays the sign-in screen

### Requirement: Isolated Tailscale sidecar and Caddy reverse proxy in Compose
`deploy/docker-compose.yml` SHALL set `mem_limit: 512m` and zero ports on `nestor`, define a digest-pinned `tailscale` sidecar (`TS_USERSPACE=true`, `cap_drop: [ALL]`, `no-new-privileges:true`, zero host ports or Nestor secrets, `AllowFunnel` false, networks `tailscale-egress` and `internal: true` `web`), and run `caddy` in `network_mode: service:tailscale` on `127.0.0.1:8080` with zero env vars, ports, or host socket mounts.

#### Scenario: Compose topology isolates Tailscale sidecar and Caddy from backend networks and secrets
- **WHEN** `deploy/docker-compose.yml` and `deploy/tailscale/serve.json` are parsed by `deploy/compose_test.go` and validated with `docker compose --env-file deploy/.env.example -f deploy/docker-compose.yml config`
- **THEN** Compose validation succeeds, zero services publish host ports, `nestor` has `mem_limit: 512m`, `web` is `internal: true` and attached only to `nestor` and `tailscale`, `tailscale` runs with `TS_USERSPACE=true`, `cap_drop: [ALL]`, `no-new-privileges:true`, zero Nestor secret env vars, and `deploy/tailscale/serve.json` proxying `${TS_CERT_DOMAIN}:443` to `http://127.0.0.1:8080` with `AllowFunnel` set to `false`, and `caddy` runs with `network_mode: service:tailscale`, `cap_drop: [ALL]`, `no-new-privileges:true`, zero env vars, zero host socket mounts, and `deploy/Caddyfile` forwarding `127.0.0.1:8080` to `nestor:8080` with strict loopback `trusted_proxies`
