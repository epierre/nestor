# Design: First-party Google Contacts MCP server

## Architecture and request flow

`internal/mcp/config` (`validateOAuth2`) and `cmd/nestor/mcpstart.go` already support `credential_delivery: oauth2` with `remote: false` over internal HTTP. No changes to `internal/mcp` or `cmd/nestor/google_auth.go` are required:

1. At startup, `nestor` registers the `google-contacts` supervisor against `http://mcp-google-contacts:8080/mcp` using `credential_key: google_oauth` and `credential_delivery: oauth2`.
2. On `initialize` / `tools/list`, `cmd/mcp-google-contacts` serves static tool declarations from `github.com/modelcontextprotocol/go-sdk/mcp` (`sdk.NewStreamableHTTPHandler`) without making any Google API request (though `nestor`'s `listAsFirstUser` still requires at least one enabled user with a `google_oauth` credential before dialing).
3. On every `tools/call`, `nestor`'s `UserConnector` decrypts that user's refresh token, obtains/reuses a short-lived access token via `oauth2.ReuseTokenSource`, and sends `Authorization: Bearer <access_token>` to `http://mcp-google-contacts:8080/mcp`.
4. `cmd/mcp-google-contacts` extracts the `Authorization` header from `req.Extra.Header`, validates that it is a non-empty `Bearer <token>` header, and forwards only that access token in a fresh outbound HTTPS request to `https://people.googleapis.com/v1` (configurable via `-people-base-url` flag for `httptest` unit tests).

## Google People API v1 mapping (`cmd/mcp-google-contacts`)

Default `personFields` / `readMask` requested on contact lookups:

```text
names,nicknames,phoneNumbers,emailAddresses,addresses,organizations,birthdays,biographies,memberships,userDefined
```

### Tools (`risk: read` in `config/mcp.yaml`)

1. **`search_contacts`**
   - Arguments: `query` (required non-blank string, max 200 chars), `max_results` (optional integer, 1..30, default 10).
   - Upstream calls:
     - `GET /people:searchContacts?query=<escaped>&pageSize=<max_results>&readMask=<fields>`
     - Best-effort `GET /contactGroups?pageSize=200` (if this fails, return raw group resource names rather than failing the search).
   - Output: compact JSON array of normalized contacts, each containing:
     - `resource_name` (`people/c...`)
     - `names` (`string[]`)
     - `nicknames` (`string[]`)
     - `phones` (`[{value, canonical, type}]`)
     - `emails` (`[{value, type}]`)
     - `addresses` (`string[]`, formatted addresses)
     - `organizations` (`[{name, title}]`)
     - `birthdays` (`string[]`, `YYYY-MM-DD` or `--MM-DD` / text)
     - `notes` (`string[]`, from `biographies[].value`)
     - `labels` (`string[]`, resolved from `memberships[].contactGroupMembership.contactGroupResourceName`)
     - `custom_fields` (`[{key, value}]`, from `userDefined`)
     (Empty/nil optional slices omitted with `omitempty` to keep tool outputs concise.)

2. **`get_contact`**
   - Arguments: `resource_name` (required string matching `^people/[A-Za-z0-9._-]+$`, rejecting `.`, `..`, `/`, `?`, `#`, `%` after `people/`).
   - Upstream calls: `GET /{resource_name}?personFields=<fields>` + best-effort `GET /contactGroups?pageSize=200`.
   - Output: one normalized contact JSON object (same shape as `search_contacts` items).

3. **`list_contact_groups`**
   - Arguments: `{}` (`additionalProperties: false`).
   - Upstream calls: `GET /contactGroups?pageSize=200&groupFields=name,groupType,memberCount` (following `nextPageToken` up to 5 pages / 1000 groups max).
   - Output: JSON `{groups: [{resource_name, name, group_type, member_count}]}`.

4. **`list_contacts_by_group`**
   - Arguments: `group` (required non-blank string, max 200 chars — either a resource name matching `^contactGroups/[A-Za-z0-9._-]+$` or a case-insensitive group display name), `max_results` (optional integer, 1..100, default 50).
   - Upstream calls:
     - If `group` begins with `contactGroups/`, validate against `^contactGroups/[A-Za-z0-9._-]+$` (rejecting `.` and `..`); otherwise list contact groups and resolve exact case-insensitive display name (returning an error if not found or ambiguous).
     - `GET /{group_resource_name}?maxMembers={max_results}&groupFields=name,memberCount`.
     - If `memberResourceNames` is non-empty, fetch full contact records via `GET /people:batchGet?resourceNames=...&personFields=<fields>` in chunks of at most 50 `resourceNames` per request (Google People API limit), plus label resolution from the group map.
   - Output: JSON `{group: {resource_name, name, member_count}, contacts: [...]}`.

5. **`get_user_profile`**
   - Arguments: `{}` (`additionalProperties: false`).
   - Upstream call: `GET /people/me?personFields=names,emailAddresses,phoneNumbers,organizations,birthdays`.
   - Output: normalized profile JSON object (`resource_name`, `names`, `emails`, `phones`, `organizations`, `birthdays`).

## Security and hygiene

- **Per-request Bearer validation:** Reject missing, non-`Bearer`, or empty authorization tokens before opening any upstream HTTP request to Google.
- **Path-parameter validation:** Validate `people/{id}` and `contactGroups/{id}` with compiled regexes (`^people/[A-Za-z0-9._-]+$` and `^contactGroups/[A-Za-z0-9._-]+$`) and explicitly reject `.` and `..` path segments so model-supplied arguments can never traverse paths or target unintended People API routes.
- **Bounded I/O:** Use an `http.Client{Timeout: 12 * time.Second}` and wrap response bodies with `io.LimitReader(resp.Body, 2<<20)` (2 MiB).
- **Sanitized errors:** On non-2xx responses from Google, decode at most the top-level `error.status` (such as `NOT_FOUND`, `PERMISSION_DENIED`, `UNAUTHENTICATED`, `INVALID_ARGUMENT`) when present and return `"google people api error (status %d)"` / `"google people api error (status %d, %s)"`. Never include request headers, Bearer tokens, URL query credentials, or raw upstream response bodies in error messages or logs.
- **Stateless execution:** Maintain zero in-memory contact or group caches across requests so user A's contacts or labels can never bleed into user B's responses.

## Container and Compose isolation

- **`deploy/mcp-google-contacts.Dockerfile`:** Multi-stage build matching `deploy/Dockerfile`:
  - Build stage (`golang:1.27.3-alpine`) installs `ca-certificates` and builds static `CGO_ENABLED=0` `/mcp-google-contacts` from `./cmd/mcp-google-contacts`.
  - Runtime stage (`FROM scratch`) copies `/etc/ssl/certs/ca-certificates.crt`, `/mcp-google-contacts`, sets `USER 65532:65532`, `ENTRYPOINT ["/mcp-google-contacts"]`.
- **`deploy/docker-compose.yml`:**
  - Add a dedicated non-internal network `mcp-egress: {}`.
  - Attach `nestor` to `mcp-egress` in addition to `default`, `database`, `mcp`, and `sandbox`.
  - Add service `mcp-google-contacts` attached **only** to `mcp-egress` (not `mcp`, `database`, `sandbox`, or `default`), with `user: "65532:65532"`, `read_only: true`, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`, `mem_limit: 64m`, zero published ports, and zero secret environment variables.
  - Keep `mcp` strictly `internal: true` so offline MCP servers such as `mcp-timezone` retain zero outbound internet connectivity.
- **`deploy/compose_test.go`:** Add `TestMCPEgressServersIsolated` verifying that every non-`nestor` service on `mcp-egress` is attached only to `mcp-egress`, sets `read_only: true`, non-root `user`, `cap_drop: [ALL]`, `no-new-privileges:true`, publishes zero ports, and defines zero secret environment variables, while `postgres`, `litellm`, `sandboxd`, and `mcp-timezone` are not on `mcp-egress`.

## Configuration and startup behavior

In `config/mcp.yaml`, update `google-contacts`:

```yaml
  - name: google-contacts
    transport: http
    url: http://mcp-google-contacts:8080/mcp
    image: nestor-mcp-google-contacts   # built from deploy/mcp-google-contacts.Dockerfile
    remote: false
    credentials: per_user
    credential_key: google_oauth
    credential_delivery: oauth2
    oauth_token_url: https://oauth2.googleapis.com/token
    oauth_client_id_env: GOOGLE_OAUTH_CLIENT_ID
    oauth_client_secret_env: GOOGLE_OAUTH_CLIENT_SECRET
    users: ["*"]
    timeout: 15s
    health_interval: 5m
    max_result_bytes: 65536
    tools:
      search_contacts:        { risk: read }
      get_contact:            { risk: read }
      list_contact_groups:    { risk: read }
      list_contacts_by_group: { risk: read }
      get_user_profile:       { risk: read }
```

`validateOAuth2` in `internal/mcp/config/config.go` enforces `https://` on `url` and `oauth_token_url` only when `remote: true`, so `url: http://mcp-google-contacts:8080/mcp` with `remote: false` and `oauth_token_url: https://oauth2.googleapis.com/token` validates with no config schema change.

After merging and building the container, an operator runs `nestor mcp approve google-contacts <tool>` once for each of the five tools; existing `google_oauth` user credentials continue working without re-running `nestor credentials google-auth`.

## Dependencies

- None (zero new external Go dependencies; uses Go standard library `net/http` and existing `github.com/modelcontextprotocol/go-sdk/mcp`).

## Failure modes

| Failure mode | Behaviour |
|---|---|
| Google People API unreachable, 5xx, or times out (>12s) | `mcp-google-contacts` returns a sanitized error tool result (`IsError: true`) without leaking tokens or upstream bodies; `tool_calls` logs `status = error`; other MCP servers and built-ins remain unaffected. |
| Google returns 401/403 (revoked/expired refresh token or `people.googleapis.com` API disabled) | `nestor` token refresh or `mcp-google-contacts` returns a sanitized status/code error without exposing tokens or secrets; operator can re-run `nestor credentials google-auth <user-id>` to rotate the credential without restarting Nestor. |
| `mcp-google-contacts` container down or unreachable | `google-contacts` supervisor removes only `google-contacts__*` tools and retries with exponential backoff (`1s`..`5m`); `google-calendar`, `google-docs`, `google-drive`, `mcp-timezone`, and built-in tools stay available. |
| `GOOGLE_OAUTH_CLIENT_ID` or `GOOGLE_OAUTH_CLIENT_SECRET` unset | `google-contacts` and the remaining OAuth servers are disabled cleanly at startup with a warning naming server and env var(s); `CREDENTIALS_KEY` is not required for skipped servers. |
| Oversized contact or group result (>64 KiB) | Nestor's MCP adapter truncates at a UTF-8 boundary with truncation marker and records `tool_calls.status = truncated`. |
| Postgres down | Credential lookup and pin verification fail safely; `google-contacts` tools are withheld and supervisors retry with backoff. |
| Telegram down | Admin pin-approval alert failure is logged; unapproved tools stay disabled safely. |
| Model provider (LiteLLM) down | Agent returns standard model-failure notice; `mcp-google-contacts` remains idle and unaffected. |

## Testing approach

- **Unit tests (`cmd/mcp-google-contacts/people_test.go`, `cmd/mcp-google-contacts/main_test.go`):** Fake Google People API via `httptest.NewServer` covering full field mapping (`phoneNumbers`, `biographies`, `contactGroups` label resolution, `userDefined`, `addresses`, `organizations`, `birthdays`), `list_contact_groups` pagination, `list_contacts_by_group` name resolution and >50-contact chunked `batchGet`, `get_user_profile`, per-request two-user `Authorization: Bearer` isolation, rejection of missing Bearer headers and invalid/path-traversal resource names without hitting Google, and sanitized upstream errors containing no Bearer tokens or raw error payloads.
- **Compose isolation tests (`deploy/compose_test.go`):** `TestMCPEgressServersIsolated` alongside `TestMCPServersIsolated` and `TestGoogleOAuthEnvScopedToNestor`.
- **Startup & config tests (`cmd/nestor/mcpstart_test.go`):** Update `TestShippedMCPConfigIsValid` and `TestShippedMCPConfigStartsWithoutOptionalExternalKeys` for the new local `google-contacts` URL, `remote: false`, and five `risk: read` tools.
