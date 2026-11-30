## MODIFIED Requirements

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

## ADDED Requirements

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
