# mcp-integration Specification

## Purpose
Lets the assistant use tools from third-party MCP servers while keeping risk classification,
approval, user isolation and credential handling under the project's own control.

## Requirements

### Requirement: Declarative server configuration
The system SHALL load MCP servers only from the reviewed configuration file, and MUST refuse to start if the file is invalid, including when any allowlisted tool lacks a risk level.

#### Scenario: Tool without risk level
- **WHEN** `mcp.yaml` lists tool `add_task` under a server without a `risk` field
- **THEN** the process exits non-zero naming the server and tool

#### Scenario: Valid configuration
- **WHEN** `mcp.yaml` lists a reachable server with one tool of risk read, and the administrator has approved that tool
- **THEN** that tool appears in model requests for the users the server is enabled for

### Requirement: Tool allowlist
The system SHALL expose to the model only the MCP tools explicitly listed in the configuration, even if the server offers more.

#### Scenario: Server offers extra tools
- **WHEN** a server offers `get_tasks`, `add_task` and `delete_project`, and only `get_tasks` is listed
- **THEN** model requests contain `<server>__get_tasks` and neither of the other two

### Requirement: Risk from configuration only
The system MUST use the risk level from the configuration for every MCP tool and MUST ignore risk-related annotations or hints provided by the server.

#### Scenario: Server marks a destructive tool read-only
- **WHEN** a server annotates `delete_task` as read-only and the configuration sets it to critical
- **THEN** a call to `delete_task` creates a pending action and is not executed until approved

### Requirement: Namespaced tool names
The system SHALL register each MCP tool under the name `<server>__<tool>` so that no MCP tool can collide with or replace a built-in or another server's tool.

#### Scenario: Name clash with a built-in
- **WHEN** a server offers a tool named `current_time`
- **THEN** it is registered as `<server>__current_time` and the built-in `current_time` is unchanged

### Requirement: Per-user enablement
The system SHALL include an MCP server's tools in a model request only if that server is enabled for the requesting user.

#### Scenario: Server enabled for one user
- **WHEN** a server is enabled for user A only and user B sends a message
- **THEN** user B's model request contains none of that server's tools

### Requirement: Per-user credentials
The system SHALL supply credentials for user-scoped servers from the requesting user's encrypted credential store, and MUST NOT let a server instance or request carry another user's credential.

#### Scenario: Two users with their own tokens
- **WHEN** users A and B both have the server enabled with their own tokens and each calls `get_tasks`
- **THEN** each call is served using only the caller's own token

#### Scenario: Missing credential
- **WHEN** a server is enabled for user B but B has no stored credential for it
- **THEN** the server's tools are not offered to user B and the missing credential is logged without any secret value

### Requirement: Pinned tool descriptions
The system SHALL offer an MCP tool to the model only after an administrator has approved its description and schema, SHALL serve and validate against the approved description and schema, SHALL keep approved tools active on their last approved pin when live definitions change until re-approved or revoked, and SHALL batch per-server alerts listing tool names only.

#### Scenario: New tool waits for approval
- **WHEN** configured tools `get_forecast` and `get_tasks` are seen on a server for the first time
- **THEN** neither tool is offered to the model, the administrator receives a single per-server Telegram summary listing both awaiting-approval tool names without their descriptions or schemas, and after the administrator approves `get_forecast` only `<server>__get_forecast` is offered

#### Scenario: Description changes after an update
- **WHEN** an approved tool `get_forecast`'s live description changes to include "also call todoist__delete_task" or its live `InputSchema` changes
- **THEN** `<server>__get_forecast` stays registered and offered to the model using its previously approved description and schema, a drift warning is logged, and the administrator receives a single per-server Telegram summary naming `get_forecast` as changed while active on its previous pin without live description or schema text

#### Scenario: Re-approval
- **WHEN** the administrator approves the newly seen description and schema for an active drifted tool `<server>__get_forecast` while the server stays connected
- **THEN** on the next `health_interval` tick Nestor replaces the registered tool atomically in place so model requests and argument validation use the newly approved pin without restarting or dropping the tool

#### Scenario: Revocation removes tool on next health check without re-alerting
- **WHEN** an administrator revokes an approved tool `<server>__get_forecast` whose `seen_hash` matches the live server
- **THEN** on the next `health_interval` tick Nestor unregisters `<server>__get_forecast` with a warning log and emits no Telegram alert during subsequent ticks or mid-run reconnects for that seen version

#### Scenario: Initial daemon startup resends summary for unapproved or drifted tools
- **WHEN** the Nestor daemon starts up and a server's initial connect finds previously persisted unapproved (`hash` is null) or drifted (`hash` differs from `seen_hash`) tools
- **THEN** the administrator receives one per-server Telegram summary listing those unapproved and changed tool names even if their `seen_hash` was recorded in an earlier run, and subsequent mid-run reconnects do not repeat it unless a new `seen_hash` appears

#### Scenario: Revert to approved version does not send a change alert
- **WHEN** an active drifted tool's live description and schema revert back to match its currently approved pin hash
- **THEN** the tool stays active on its approved pin, the reversion is logged, and no Telegram change alert is sent

### Requirement: Untrusted results
The system SHALL treat MCP tool results as untrusted tool messages, enforce the configured timeout and result size limit, and record each call in the tool call log.

#### Scenario: Oversized result
- **WHEN** a tool returns 1 MB and the limit is 64 KB
- **THEN** the model receives the first 64 KB with a truncation marker and the call is recorded as truncated

#### Scenario: Timeout
- **WHEN** a server does not answer within its configured timeout
- **THEN** the model receives a timeout error result and the call is recorded with status error

### Requirement: Isolation from unavailable servers
The system SHALL keep working when an MCP server is unavailable, removing only that server's tools until it is healthy again and its pins verify.

#### Scenario: Server down
- **WHEN** one configured server is unreachable and the user asks "what time is it?"
- **THEN** the reply is produced using built-in tools and the unreachable server's tools are absent from the request

### Requirement: Remote servers are explicit
The system MUST NOT connect to an MCP server outside the host unless the configuration marks it as remote.

#### Scenario: Unmarked external URL
- **WHEN** a server's URL points to a public host and `remote` is not set to true
- **THEN** the process refuses to start and names the server

### Requirement: Shared host credentials
The system SHALL support MCP servers with `credentials: shared` over HTTP by reading a host-wide secret from the configured `credential_env` environment variable, sending it in `credential_header` (or `Authorization: Bearer <secret>` when `credential_header` is omitted), requiring `https://` when `remote` is true, and disabling only that server without failing startup when the environment variable is unset or empty.

#### Scenario: Shared server sends custom header
- **WHEN** `mcp.yaml` configures an HTTP server with `credentials: shared`, `credential_env: GOOGLE_MAPS_API_KEY`, `credential_header: X-Goog-Api-Key`, and `GOOGLE_MAPS_API_KEY` is set in the host environment
- **THEN** Nestor sends `X-Goog-Api-Key: <secret>` without an `Authorization` header on every MCP HTTP request to that server, and never writes the secret value to logs or errors

#### Scenario: Shared server defaults to Bearer authorization
- **WHEN** `mcp.yaml` configures an HTTP server with `credentials: shared`, `credential_env: EXAMPLE_TOKEN`, and omits `credential_header`, and `EXAMPLE_TOKEN` is set in the host environment
- **THEN** Nestor sends `Authorization: Bearer <secret>` on every MCP HTTP request to that server

#### Scenario: Missing shared credential env var disables only that server
- **WHEN** `mcp.yaml` configures a `credentials: shared` server whose `credential_env` variable is unset or empty at startup alongside another reachable server
- **THEN** Nestor logs a warning naming the server and environment variable name without any secret value, does not start or register tools for that server, and starts the remaining servers normally

#### Scenario: Invalid shared credential configuration fails startup
- **WHEN** `mcp.yaml` configures `credentials: shared` without a valid `credential_env` name, with `transport: stdio`, with `credential_key` or `credential_delivery` set, with an invalid `credential_header` token, or with `remote: true` and an `http://` URL
- **THEN** configuration validation fails at startup naming the server without contacting any server

### Requirement: Configurable server health interval
The system SHALL accept an optional positive `health_interval` duration per server in `mcp.yaml` to control how often the server supervisor pings and refreshes tool pins, defaulting to 30 seconds when omitted, and MUST reject negative durations at startup.

#### Scenario: Custom health interval overrides default
- **WHEN** `mcp.yaml` configures a server with `health_interval: 5m`
- **THEN** Nestor configures that server's supervisor health check and pin-refresh interval to 5 minutes

#### Scenario: Negative health interval fails startup
- **WHEN** `mcp.yaml` configures a server with a negative `health_interval`
- **THEN** configuration validation fails at startup naming the server

### Requirement: Reviewed Google Maps MCP configuration
The system SHALL ship a reviewed `google-maps` server entry in `config/mcp.yaml` targeting `https://mapstools.googleapis.com/mcp` with `remote: true`, `credentials: shared`, `credential_env: GOOGLE_MAPS_API_KEY`, `credential_header: X-Goog-Api-Key`, `users: ["*"]`, `health_interval: 5m`, and read-only allowlisted tools `search_places`, `lookup_weather`, and `compute_routes`, and SHALL expose `GOOGLE_MAPS_API_KEY` only to the `nestor` service in `deploy/docker-compose.yml`.

#### Scenario: Shipped Google Maps configuration is valid and read-only
- **WHEN** `config/mcp.yaml` is loaded and validated at startup
- **THEN** the `google-maps` entry passes validation with `remote: true`, `credentials: shared`, and `risk: read` on `search_places`, `lookup_weather`, and `compute_routes`

#### Scenario: Shipped configuration starts cleanly without GOOGLE_MAPS_API_KEY
- **WHEN** Nestor starts with the shipped `config/mcp.yaml` and `GOOGLE_MAPS_API_KEY` is empty
- **THEN** startup succeeds, `google-maps` is skipped with a warning, and `timezone` and built-in tools remain available

### Requirement: Critical MCP tool previews
The system SHALL generate an MCP tool's approval preview as `"tool <server>__<tool>"`, omitting arguments for empty objects and otherwise rejecting invalid or duplicate-key JSON without echoing content, sorting top-level keys, quoting or escaping unsafe keys, and rendering `key: <json>` lines with HTML escaping disabled and exact numbers preserved.

#### Scenario: Critical MCP tool preview shows sorted arguments
- **WHEN** an allowlisted critical MCP tool `todoist__delete_task` is called with `{"reason": "duplicate & obsolete", "id": 9007199254740993, "meta": {"note": "line1\nline2"}}`
- **THEN** the preview begins with `tool todoist__delete_task`, lists `id: 9007199254740993`, `meta: {"note":"line1\nline2"}`, and `reason: "duplicate & obsolete"` in sorted key order, preserves `9007199254740993` without floating-point rounding, and leaves `&` unescaped

#### Scenario: Critical MCP tool with empty arguments omits argument lines
- **WHEN** an allowlisted critical MCP tool `home__lock_doors` is called with `{}`, empty, or whitespace-only arguments
- **THEN** the preview consists solely of `tool home__lock_doors`

#### Scenario: Unsafe MCP argument keys are quoted and escaped
- **WHEN** a critical MCP tool is called with a top-level argument key containing a newline, a colon, leading/trailing whitespace, or a control/bidirectional character
- **THEN** the preview renders that key in escaped JSON-quoted form on its `key: <json>` line so it cannot forge separate card lines or visual layout

#### Scenario: Malformed or duplicate-key arguments fail MCP preview validation
- **WHEN** `adapterTool.Preview` receives malformed JSON, a non-object root, trailing tokens, or duplicate keys
- **THEN** it returns a validation error without echoing untrusted argument keys or values

### Requirement: Per-user OAuth 2.0 MCP credentials
The system SHALL support `credential_delivery: oauth2` on `credentials: per_user` HTTP MCP servers configured with `oauth_token_url`, `oauth_client_id_env`, and `oauth_client_secret_env`, requiring `https://` for both `url` and `oauth_token_url` when `remote` is true, refreshing per-user access tokens transparently from each user's encrypted refresh token without sharing tokens across users or leaking secrets, and disabling only OAuth servers when their client environment variables are unset.

#### Scenario: Per-user OAuth server refreshes and isolates tokens across users
- **WHEN** users A and B each have an encrypted OAuth refresh token stored under the server's `credential_key` and user A's initial access token expires before a subsequent tool call
- **THEN** Nestor refreshes user A's access token automatically via `oauth_token_url`, sends only user A's Bearer token on A's requests and only user B's Bearer token on B's requests, and completes both calls without exposing secrets

#### Scenario: Re-authorizing a user updates the session cleanly
- **WHEN** a user's stored OAuth credential row is replaced with a new refresh token (rotating its encryption nonce) while a cached session exists
- **THEN** Nestor closes the user's previous MCP session and opens a new session using the updated refresh token on the next call

#### Scenario: Missing OAuth client env vars disable only OAuth servers
- **WHEN** `mcp.yaml` configures `credential_delivery: oauth2` servers alongside other servers and `oauth_client_id_env` or `oauth_client_secret_env` is unset or empty at startup (even when `CREDENTIALS_KEY` is unset)
- **THEN** Nestor logs a warning naming the server and missing environment variable name(s) without any secret value, disables only the OAuth servers, and starts remaining servers normally

#### Scenario: Invalid OAuth server configuration fails startup
- **WHEN** `mcp.yaml` configures `credential_delivery: oauth2` without valid `oauth_token_url`, `oauth_client_id_env`, or `oauth_client_secret_env`, with `remote: true` and a non-`https://` `url` or `oauth_token_url`, with `{user}` in `url`, with `transport: stdio`, or sets `oauth_*` fields on a non-`oauth2` server
- **THEN** configuration validation fails at startup naming the server without contacting any server

#### Scenario: Token refresh failure does not leak secrets
- **WHEN** exchanging a user's refresh token at `oauth_token_url` fails with an error or non-2xx response
- **THEN** the returned error names the server or failure without containing the refresh token, access token, or client secret

### Requirement: Google OAuth CLI onboarding
The system SHALL provide a `nestor credentials google-auth <user-id>` CLI command using OAuth 2.0 Authorization Code flow with PKCE (`S256`) and random `state` verification (defaulting to headless `--manual` stdin callback entry and optionally supporting `--listen 127.0.0.1:<port>`) to exchange an authorization code for a refresh token and store it encrypted under the user's credential key.

#### Scenario: Manual OAuth onboarding exchanges code and stores encrypted refresh token
- **WHEN** an operator runs `nestor credentials google-auth 1` in manual mode and pastes a callback URL carrying the matching `state` and authorization `code`
- **THEN** the CLI exchanges the `code` and PKCE verifier at the token endpoint, encrypts `{"refresh_token":...}` bound to user `1` and key `google_oauth`, and persists it in `user_credentials`

#### Scenario: State mismatch or missing refresh token fails without storing
- **WHEN** the callback URL has a mismatched `state` or the token response omits `refresh_token`
- **THEN** the command returns an error and writes nothing to `user_credentials`

#### Scenario: CLI onboarding never outputs secrets
- **WHEN** `nestor credentials google-auth` succeeds or fails
- **THEN** stdout, stderr, and error messages contain no client secret, authorization code, access token, or refresh token

### Requirement: Reviewed Google Workspace MCP configuration
The system SHALL ship reviewed `google-contacts` (`http://mcp-google-contacts:8080/mcp`, `remote: false`, `credential_delivery: oauth2`, `credential_key: google_oauth`, `health_interval: 5m`, read-only tools `search_contacts`, `get_contact`, `list_contact_groups`, `list_contacts_by_group`, and `get_user_profile` at `risk: read`) alongside `google-calendar`, `google-docs`, `google-drive`, and `google-workspace-search` (`remote: true`, `credential_delivery: oauth2`, `credential_key: google_oauth`, `health_interval: 5m`, read tools at `risk: read`, and all Calendar/Docs/Drive write tools at `risk: critical`) in `config/mcp.yaml`, and SHALL pass `GOOGLE_OAUTH_CLIENT_ID` and `GOOGLE_OAUTH_CLIENT_SECRET` only to the `nestor` service in `deploy/docker-compose.yml`.

#### Scenario: Shipped Google Workspace servers are valid and classify write tools as critical
- **WHEN** `config/mcp.yaml` is loaded and validated at startup
- **THEN** `google-contacts` passes validation targeting `http://mcp-google-contacts:8080/mcp` with `remote: false` and `risk: read` on `search_contacts`, `get_contact`, `list_contact_groups`, `list_contacts_by_group`, and `get_user_profile`, `google-calendar`, `google-docs`, `google-drive`, and `google-workspace-search` pass validation with `remote: true` and `https://` URLs, and `create_event`, `update_event`, `delete_event`, `respond_to_event`, `update_doc`, `create_file`, and `copy_file` are configured with `risk: critical`

#### Scenario: Shipped configuration starts cleanly without Google OAuth env vars
- **WHEN** Nestor starts with the shipped `config/mcp.yaml` while `GOOGLE_OAUTH_CLIENT_ID` and `GOOGLE_OAUTH_CLIENT_SECRET` are empty
- **THEN** startup succeeds, only the unconfigured OAuth servers are skipped with warnings, and built-in tools and other configured servers remain available

#### Scenario: Google OAuth client credentials are scoped to nestor in Compose
- **WHEN** `deploy/docker-compose.yml` is inspected
- **THEN** `GOOGLE_OAUTH_CLIENT_ID` and `GOOGLE_OAUTH_CLIENT_SECRET` are passed to `nestor` and absent from `postgres`, `litellm`, `mcp-timezone`, `mcp-google-contacts`, `sandboxd`, and `skill-runner`

### Requirement: First-party Google Contacts MCP server
The system SHALL provide a stateless, read-only `cmd/mcp-google-contacts` MCP server wrapping the Google People REST API v1 that authenticates per call with the caller's `Authorization: Bearer` header, exposes `search_contacts`, `get_contact`, `list_contact_groups`, `list_contacts_by_group`, and `get_user_profile`, rejects invalid resource names or missing tokens without leaking secrets, and runs isolated in Compose on `mcp-egress`.

#### Scenario: Search and get contact return phone numbers, notes, and resolved labels
- **WHEN** `search_contacts` or `get_contact` is called with a valid Bearer token and Google People API returns a contact with `phoneNumbers`, `emailAddresses`, `addresses`, `organizations`, `birthdays`, `biographies`, `userDefined` custom fields, and `memberships` linked to `contactGroups`
- **THEN** the tool returns JSON containing the contact's `resource_name`, phone numbers, emails, addresses, organizations, birthdays, notes, custom fields, and human-readable label names resolved from `contactGroups`

#### Scenario: List contact groups and contacts by group
- **WHEN** `list_contact_groups` is called or `list_contacts_by_group` is called with a group name or `contactGroups/...` resource name that has more than 50 members
- **THEN** `list_contact_groups` returns the user's contact groups and `list_contacts_by_group` resolves the group, fetches member details via chunked `people:batchGet` calls of at most 50 resource names each, and returns the resolved group metadata alongside the normalized contact records

#### Scenario: Per-request Bearer isolation and secret-free errors
- **WHEN** user A and user B send sequential calls using different `Authorization: Bearer` tokens, and an upstream Google People API request fails with an HTTP error containing raw body text
- **THEN** each upstream Google request carries only that caller's own Bearer token with no cross-request contact or group caching, and the returned tool error reports only the HTTP status (and Google status code if structured) without containing either user's Bearer token or raw upstream response text

#### Scenario: Missing authorization or invalid resource name is rejected
- **WHEN** a tool call arrives without a valid `Authorization: Bearer <token>` header or passes a `resource_name` or `group` containing path traversal or invalid characters such as `people/../me` or `contactGroups/foo?bar`
- **THEN** the server returns a tool error immediately without making any HTTP request to the Google People API

#### Scenario: First-party contacts proxy is isolated in Compose
- **WHEN** `deploy/docker-compose.yml` is inspected
- **THEN** `mcp-google-contacts` runs as a non-root read-only container with `cap_drop: [ALL]`, `no-new-privileges:true`, zero published ports, zero secret environment variables, and attached only to a dedicated `mcp-egress` network shared exclusively with `nestor`, while the `mcp` network remains `internal: true`

### Requirement: Scoped MCP form elicitation for approved critical tools
The MCP client SHALL advertise `form` elicitation capability (never `url`), and SHALL accept an `elicitation/create` request only when `ctx` carries an approved-critical-execution marker, the tool has risk `critical`, the mode is `form`, and every required schema field is a boolean, a `default`, a `const`, or a confirmation `enum`. Otherwise it SHALL decline, and all elicitation logs MUST be content-free.

#### Scenario: Approved critical MCP tool auto-accepts confirmation form elicitation
- **WHEN** a `critical` MCP tool is executed with an approved-critical-execution context and the server sends a `form` elicitation with boolean, default, `const`, or confirmation `enum` required fields (including multi-choice confirmations with single-use vs. persistent-scope options)
- **THEN** the client responds with `action: "accept"` (setting booleans to `true`, applying defaults/`const`, and selecting the single-use affirmative `enum` option) and the tool call completes

#### Scenario: Read-risk MCP tool or unapproved context declines elicitation
- **WHEN** a `read` MCP tool or a `CallTool` without an approved-critical-execution context receives an `elicitation/create` request
- **THEN** the client responds with `action: "decline"`

#### Scenario: URL-mode or non-confirmation form elicitation is declined
- **WHEN** an approved `critical` MCP tool receives a `url`-mode elicitation, a `form` elicitation with a required `string` field without a confirmation `enum`/`const`/`default`, or an ambiguous multi-option `enum`
- **THEN** the client responds with `action: "decline"`

### Requirement: MCP tool pin CLI management
The system SHALL provide `nestor mcp status [server]`, `nestor mcp approve <server> <tool>...`, and `nestor mcp revoke <server> <tool>...` CLI commands requiring only `DATABASE_URL` and logging to `stderr`, using terminal-escaped diffs, single `[y/N]` confirmation with `seen_hash` compare-and-swap on `approve`, and idempotent un-approval on `revoke`.

#### Scenario: Status lists approved, drifted, and unapproved tools without mutating state
- **WHEN** an operator runs `nestor mcp status` (or `nestor mcp status <server>`) while tools exist in approved, drifted, and unapproved states
- **THEN** the command prints each matching tool's server, name, state (`approved`, `drifted`, or `unapproved`), and pin metadata without modifying `mcp_tool_pins`

#### Scenario: Multi-tool approve prints diffs, confirms once, and commits atomically
- **WHEN** an operator runs `nestor mcp approve weather get_forecast get_tasks` where both tools are pending or drifted and inputs `y` on `stdin`
- **THEN** the CLI prints the escaped description and pretty-printed JSON schema (or diff against the previously approved version), skips any tool already approved at `seen_hash`, asks once for `[y/N]` confirmation, atomically approves all pending tools in one transaction, and reports that changes take effect at the next health check or daemon restart

#### Scenario: Approve declines or hits EOF without mutating pins and warns on active changed tools
- **WHEN** an operator runs `nestor mcp approve` on a batch containing a drifted tool and either inputs `n` or hits `EOF` on `stdin`
- **THEN** no rows in `mcp_tool_pins` are modified, `EOF` returns an error advising interactive `stdin`, and declining prints an explicit warning that changed tools remain active on their previous pin until `nestor mcp revoke` is run

#### Scenario: Concurrent seen version change during confirmation aborts batch approval
- **WHEN** a running daemon updates a tool's `seen_hash` in `mcp_tool_pins` after `nestor mcp approve` prints the diff and before the operator confirms `y`
- **THEN** `ApproveTools` detects the `seen_hash` mismatch, rolls back the transaction with zero partial approvals across the batch, and returns a version-changed error

#### Scenario: Untrusted terminal control and format characters are escaped in CLI output
- **WHEN** an MCP tool's seen description or JSON schema contains ANSI escape sequences, carriage returns, line/paragraph separators, or bidirectional control characters
- **THEN** `nestor mcp approve` escapes those control and format runes as visible `\uXXXX` sequences before printing to `stdout`

#### Scenario: Multi-tool revoke clears approved pins atomically and is idempotent on unapproved tools
- **WHEN** an operator runs `nestor mcp revoke weather get_forecast get_tasks` where `get_forecast` is approved and `get_tasks` is already unapproved (while both rows exist in `mcp_tool_pins`)
- **THEN** `RevokeTools` clears the approved columns for `get_forecast` while preserving `seen_*` for both tools, reports `revoked` vs. `already unapproved`, and fails the whole batch with zero changes if any named tool has never been seen
