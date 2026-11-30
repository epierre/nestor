# Replace Google Contacts MCP with first-party People REST proxy

## Why

Google's official managed remote People MCP preview endpoint (`https://people.googleapis.com/mcp/v1`) exposes only minimal read-only `search_contacts` and `get_user_profile` lookups (essentially name and email), omitting phone numbers, physical addresses, organizations, birthdays, Google Contacts labels (`contactGroups`), existing Google notes (`biographies`), and custom fields (`userDefined`). That is insufficient for everyday assistant workflows such as finding someone's phone number, checking an address, or inspecting contact groups.

The underlying Google People REST API v1 (`https://people.googleapis.com/v1`) already provides all of these fields under Nestor's existing `https://www.googleapis.com/auth/contacts.readonly` OAuth scope. Replacing the preview endpoint with a small, stateless, first-party Go MCP server (`cmd/mcp-google-contacts`) wrapping the Google People REST API unlocks full read-only contact details immediately without changing Nestor's per-user OAuth 2.0 refresh pipeline or requiring users to re-authorize.

## What changes

- **First-party read-only MCP server (`cmd/mcp-google-contacts`):**
  - Add a stateless Go MCP HTTP server using the existing `github.com/modelcontextprotocol/go-sdk/mcp` package and the Go standard library (`net/http`, zero new external dependencies), modeled after `cmd/mcp-timezone`.
  - Expose five read-only tools: `search_contacts`, `get_contact`, `list_contact_groups`, `list_contacts_by_group`, and `get_user_profile`.
  - Read the requesting user's short-lived `Authorization: Bearer <access_token>` from `req.Extra.Header` on every `tools/call` (rejecting missing or malformed Authorization headers without calling Google).
  - Strictly validate resource-name path parameters (`^people/[A-Za-z0-9._-]+$` and `^contactGroups/[A-Za-z0-9._-]+$`, rejecting `.` and `..` segments), enforce a 12-second HTTP client timeout and 2 MiB upstream response limit, and sanitize Google API errors without leaking tokens or raw response bodies.
- **Container & Compose isolation (`deploy/mcp-google-contacts.Dockerfile`, `deploy/docker-compose.yml`, `deploy/compose_test.go`):**
  - Package `cmd/mcp-google-contacts` into a minimal `FROM scratch` image with CA certificates copied from the Alpine build stage, running as `USER 65532:65532`.
  - Run `mcp-google-contacts` in `deploy/docker-compose.yml` with `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, `mem_limit: 64m`, zero published ports, and zero secret environment variables.
  - Add a dedicated non-internal Docker Compose network `mcp-egress` attached **only** to `nestor` and `mcp-google-contacts`, allowing the proxy to reach `people.googleapis.com` while keeping the `mcp` network strictly `internal: true` for offline servers (`mcp-timezone`) and isolating `mcp-google-contacts` from `postgres`, `litellm`, `sandboxd`, and `mcp-timezone`.
  - Update `deploy/compose_test.go` with `TestMCPEgressServersIsolated` alongside `TestMCPServersIsolated` and `TestGoogleOAuthEnvScopedToNestor`.
- **Reviewed MCP config, startup tests & docs (`config/mcp.yaml`, `cmd/nestor/mcpstart_test.go`, `docs/google_mcps.md`, `docs/vision.md`):**
  - Update the `google-contacts` entry in `config/mcp.yaml` to point to `http://mcp-google-contacts:8080/mcp` (`image: nestor-mcp-google-contacts`, `remote: false`, `credentials: per_user`, `credential_key: google_oauth`, `credential_delivery: oauth2`, `oauth_token_url: https://oauth2.googleapis.com/token`, `oauth_client_id_env: GOOGLE_OAUTH_CLIENT_ID`, `oauth_client_secret_env: GOOGLE_OAUTH_CLIENT_SECRET`, `health_interval: 5m`, `timeout: 15s`, `max_result_bytes: 65536`) with all five allowlisted tools classified as `risk: read`.
  - Update `TestShippedMCPConfigIsValid` and `TestShippedMCPConfigStartsWithoutOptionalExternalKeys` in `cmd/nestor/mcpstart_test.go`, `docs/google_mcps.md`, and `docs/vision.md`.

## Capabilities

- `mcp-integration` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** All five `google-contacts` tools are declared `risk: read` in `config/mcp.yaml`; server annotations continue to be ignored by `internal/mcp`.
- **2. Untrusted content:** Contact names, phone numbers, addresses, Google notes (`biographies`), labels, and custom fields enter Nestor only as size-capped `[data]`-marked tool-role messages; tool descriptions and schemas require explicit operator pinning via `nestor mcp approve`.
- **4. Personal data stays on the host:** `mcp-google-contacts` holds no persistent storage, keeps no cross-request cache, and calls only Google's People API (`people.googleapis.com`) using the requesting user's own OAuth access token (preserving the existing Google Workspace trust boundary).
- **5. Everything is observable:** Every `google-contacts__*` tool call continues to be logged in `tool_calls` with user ID, conversation ID, arguments, risk, status/truncation, and latency.
- **6. User-scoped by design:** `nestor`'s `UserConnector` continues to isolate OAuth refresh tokens and sessions per `user_id`; `mcp-google-contacts` is strictly stateless per request and authenticates each upstream call solely with the `Authorization: Bearer` header sent on that MCP request, with zero access to `postgres` or other users' tokens.
- **7. Secrets never live in the repo:** `mcp-google-contacts` receives no `CREDENTIALS_KEY`, no `GOOGLE_OAUTH_CLIENT_ID`, no `GOOGLE_OAUTH_CLIENT_SECRET`, and no refresh tokens; it never logs or echoes Bearer tokens or raw upstream error bodies.
- **8. Small, reversible steps:** Thin vertical slice reusing existing `credential_delivery: oauth2` support in `internal/mcp` and `cmd/nestor` with zero Go changes to `internal/mcp`, zero OAuth re-onboarding, zero database migrations, and zero new external dependencies.

## Non-goals

- Creating, updating, or deleting contacts in Google Contacts (stays read-only on `contacts.readonly`; no OAuth scope widening or re-auth required).
- Storing Nestor's own persistent tags or notes about people in PostgreSQL (covered separately in `add-people-notes`).
- Replacing the remote MCP servers for `google-calendar`, `google-docs`, `google-drive`, or `google-workspace-search`.
- Organization directory search (`searchDirectoryPeople` / `directory.readonly` scope) or binary contact photo downloads.
- Database schema migrations, in-memory contact caching inside `mcp-google-contacts`, or changes to `internal/mcp`.

## Impact

- Packages/files to add or modify: `cmd/mcp-google-contacts` (new), `deploy/mcp-google-contacts.Dockerfile` (new), `deploy/docker-compose.yml`, `deploy/compose_test.go`, `config/mcp.yaml`, `cmd/nestor/mcpstart_test.go`, `docs/google_mcps.md`, `docs/vision.md`.
- Zero new external Go dependencies, zero database migrations, zero new environment variables.
