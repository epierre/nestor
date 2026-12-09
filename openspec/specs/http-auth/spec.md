# http-auth Specification

## Purpose
Authenticates human users to Nestor's HTTP surface using PostgreSQL-stored salted password hashes and server-side session cookies provisioned via administrative CLI, resolving external web identities once at the HTTP middleware boundary into internal user IDs.

## Requirements

### Requirement: Salted password credential and hashed session storage
The system SHALL store per-user web login names and salted Argon2id password hashes in `web_credentials` and only SHA-256 digests of random session tokens in `http_sessions`, MUST deny `mail_indexer_role` all access to both tables, and SHALL keep pre-authentication lookups on a narrow boundary interface so `store.Store` enforces `store.RequireUser`.

#### Scenario: Stored credential and session rows contain no plaintext password or raw token
- **WHEN** a password `"correct-horse-battery"` is provisioned for user A under login name `"etienne"` and user A signs in to receive a session cookie token `T`
- **THEN** `web_credentials` stores a `$argon2id$` PHC hash that does not contain `"correct-horse-battery"`, `http_sessions` stores the 32-byte SHA-256 digest of decoded `T` rather than `T`, and `TestUnscopedCallReturnsError` passes across every method on `store.Store`

#### Scenario: Least-privilege mail_indexer role is denied access to web auth tables
- **WHEN** a PostgreSQL connection authenticated as `mail_indexer` queries or mutates `web_credentials` or `http_sessions`
- **THEN** PostgreSQL rejects the statement with permission denied

### Requirement: Administrative CLI account management
The `nestor auth` CLI subcommand SHALL require only `DATABASE_URL`, SHALL read passwords exclusively from `stdin` (`12` to `128` UTF-8 bytes without NUL or control characters, login names matching `^[a-z0-9._-]{3,64}$`), SHALL support `list`, `set-password`, `disable`, and `revoke-sessions`, and MUST delete all active `http_sessions` for a user on password rotation or disable.

#### Scenario: Operator lists users and sets a web password with only DATABASE_URL
- **WHEN** user A exists in `users` from `ALLOWED_TELEGRAM_USERS` and an operator runs `nestor auth list` followed by `nestor auth set-password <user-A-id> Etienne` with `"test-password-1234"` on `stdin` and only `DATABASE_URL` set in the environment
- **THEN** `nestor auth list` prints user A's internal ID and display name with terminal-escaped output, `set-password` stores normalized login name `"etienne"` and an Argon2id password hash without requiring `TELEGRAM_BOT_TOKEN`, `LLM_API_KEY`, `CREDENTIALS_KEY`, `SYSTEM_PROMPT_FILE`, or `BRIEFINGS_DIR`, and no password value is written to stdout, stderr, or logs

#### Scenario: Rotating password or disabling web login revokes active sessions
- **WHEN** user A holds an active HTTP session cookie and an operator runs either `nestor auth set-password <user-A-id> etienne` with a new valid password or `nestor auth disable <user-A-id>`
- **THEN** user A's prior `http_sessions` rows are deleted immediately and the next HTTP request carrying the old cookie receives HTTP `401`

#### Scenario: Invalid user ID, invalid login name, or weak password rejected cleanly
- **WHEN** an operator runs `nestor auth set-password` with a nonexistent `<user-id>`, an uppercase/symbol-invalid login name `"bad login!"`, or a password shorter than 12 bytes
- **THEN** the command exits non-zero with an actionable validation error and writes no row to `web_credentials`

### Requirement: Bounded login verification, anti-enumeration, and rate limiting
`POST /api/auth/login` SHALL verify Argon2id hashes inside a bounded process-wide concurrency semaphore (shedding excess waiters with HTTP `429`), SHALL run constant-work dummy verification inside the same semaphore for unknown or disabled accounts, SHALL return an identical HTTP `401` across invalid logins, and SHALL throttle attempts per IP and login name with HTTP `429`.

#### Scenario: Unknown login name, wrong password, and disabled user return identical 401
- **WHEN** clients submit `POST /api/auth/login` with (a) an unknown `login_name`, (b) a valid `login_name` and wrong `password`, and (c) a valid `login_name` and valid `password` whose user or web credential is disabled
- **THEN** all three requests execute Argon2id verification under the concurrency semaphore, create zero `http_sessions` rows, set no session cookie, and return HTTP `401` with `{"error":{"code":"invalid_credentials","message":"invalid login name or password"}}`

#### Scenario: Login flood is throttled without exhausting container memory
- **WHEN** repeated failed `POST /api/auth/login` requests exceed the configured rate limit or saturate the Argon2id concurrency semaphore
- **THEN** excess requests are rejected with HTTP `429` (`code: "rate_limited"`) before unbounded Argon2id buffers are allocated

### Requirement: Cookie session lifecycle
On valid login, the system SHALL issue a 32-byte random session token in an `HttpOnly`, `SameSite=Lax`, `Path=/` cookie (`__Host-nestor_session` with `Secure` enabled by default; non-`Secure` `nestor_session` allowed ONLY when `HTTP_INSECURE_COOKIE=true` on a loopback `HTTP_LISTEN_ADDR`, failing startup otherwise), and SHALL expose `GET /api/auth/me` and `POST /api/auth/logout`.

#### Scenario: Login, session inspection, and logout lifecycle
- **WHEN** active user A signs in via `POST /api/auth/login`, calls `GET /api/auth/me` with the returned `__Host-nestor_session` cookie, and then calls `POST /api/auth/logout`
- **THEN** `login` sets `__Host-nestor_session` with `HttpOnly`, `Secure`, `SameSite=Lax`, and `Path=/`, `GET /api/auth/me` returns HTTP `200` with user A's `id`, `display_name`, and `login_name`, `POST /api/auth/logout` deletes the session row from `http_sessions` and clears the cookie, and a subsequent `GET /api/auth/me` with the logged-out cookie returns HTTP `401`

#### Scenario: Non-loopback insecure cookie configuration fails fast at startup
- **WHEN** `nestor` starts with `HTTP_LISTEN_ADDR=:8080` and `HTTP_INSECURE_COOKIE=true`
- **THEN** configuration loading fails and the process exits non-zero before binding any listener

### Requirement: Boundary identity resolution and active-user enforcement
HTTP authentication middleware SHALL validate session expiry and active user status on every authenticated request, SHALL reject expired or disabled-user sessions with HTTP `401`, and SHALL resolve the session once at the boundary into `identity.UserID` in `context.Context` without passing login names or tokens downstream.

#### Scenario: Expired session or mid-session user disablement cuts off access on next request
- **WHEN** user A holds a session cookie whose `expires_at` has passed or whose user account is subsequently disabled
- **THEN** the next request to `GET /api/auth/me` or `/api/conversations` returns HTTP `401` and does not invoke downstream handlers with a `UserID`

### Requirement: Cross-origin and same-tailnet CSRF protection
All state-changing `/api/*` endpoints (`POST`, `PUT`, `PATCH`, `DELETE`) MUST enforce cross-origin request protection via `http.CrossOriginProtection`, MUST require `Content-Type: application/json`, MUST cap request body size on authentication routes, and SHALL emit zero `Access-Control-Allow-Origin` headers.

#### Scenario: Cross-origin or sibling-tailnet-node POST is rejected
- **WHEN** a browser on `https://other-node.example-tailnet.ts.net` or `https://evil.example` sends `POST /api/auth/logout` or `POST /api/auth/login` with `Origin: https://other-node.example-tailnet.ts.net` or `Sec-Fetch-Site: cross-site` (or with `Content-Type: application/x-www-form-urlencoded`)
- **THEN** the server rejects the request with HTTP `403` or `415` without mutating session state
