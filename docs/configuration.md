# Configuration

Nestor follows a three-tier configuration model:

1. **Host / Bootstrap (environment variables and host secrets):** Infrastructure values needed
   to start and secure the stack (`DATABASE_URL`, `CREDENTIALS_KEY`, proxy keys, provider API
   keys, channel tokens).
2. **Instance / Admin (reviewed config files and/or audited admin controls):** Model aliases and
   routing ([`deploy/litellm.yaml`](../deploy/litellm.yaml)), MCP server definitions and tool
   risk/pins ([`config/mcp.yaml`](../config/mcp.yaml)), skills allowlist/hashes
   ([`config/skills.yaml`](../config/skills.yaml)), and base prompts
   ([`config/system_prompt.md`](../config/system_prompt.md), [`config/briefings/`](../config/briefings/)).
3. **User runtime (PostgreSQL-persisted per user):** Connected mail accounts, Google OAuth
   refresh tokens, proactive briefing schedules and morning `calendar_ids` allowlists, and
   trusted external contacts.

## Environment variables

Set these in `deploy/.env`, which git ignores (or via Compose-managed container env for internal
paths and URLs), read and validated by [`internal/config/config.go`](../internal/config/config.go),
[`cmd/nestor/mcpstart.go`](../cmd/nestor/mcpstart.go),
[`cmd/nestor/google_auth.go`](../cmd/nestor/google_auth.go),
[`cmd/nestor/db.go`](../cmd/nestor/db.go), [`cmd/nestor/mcp.go`](../cmd/nestor/mcp.go),
[`cmd/mail-indexer/main.go`](../cmd/mail-indexer/main.go), and
[`cmd/sandboxd/main.go`](../cmd/sandboxd/main.go).

| Variable | Required | Meaning |
|---|---|---|
| `TELEGRAM_BOT_TOKEN` | Yes | The bot's token |
| `ALLOWED_TELEGRAM_USERS` | Yes | Comma-separated `telegram_id:display_name` pairs. Only these people are served; removing one disables them and keeps their data |
| `DATABASE_URL` | Yes (`nestor`, `mail-indexer`, `db`/`mcp` CLI) | PostgreSQL connection URL (constructed in `deploy/docker-compose.yml` from `POSTGRES_PASSWORD` for `nestor` and `MAIL_INDEXER_POSTGRES_PASSWORD` for `mail-indexer`) |
| `POSTGRES_PASSWORD` | Yes | Database password, also used inside a URL, so keep it URL-safe |
| `MAIL_INDEXER_POSTGRES_PASSWORD` | Yes (Compose) | Password for the least-privilege `mail_indexer` Postgres role, provisioned via `nestor db provision-mail-indexer` |
| `LLM_BASE_URL` | Yes (`nestor`) | OpenAI-compatible LiteLLM base URL (`http` or `https`). Set by `docker-compose.yml` to `http://litellm:4000/v1` |
| `LLM_API_KEY` | Yes (`nestor`) | API key sent to `LLM_BASE_URL`. Set by `docker-compose.yml` from `LITELLM_MASTER_KEY` |
| `LITELLM_MASTER_KEY` | Yes | Key Nestor uses to reach the LiteLLM proxy. Must start with `sk-` |
| `GEMINI_API_KEY` | Yes | Provider key for the `cheap`, `strong`, and `web-search` aliases in `deploy/litellm.yaml`. Stays inside the LiteLLM container |
| `ANTHROPIC_API_KEY` | No | Optional provider key if an Anthropic model is enabled in `deploy/litellm.yaml`. Stays inside the LiteLLM container |
| `SYSTEM_PROMPT_FILE` | Yes (bot daemon) | Path to the reviewed UTF-8 system prompt file (`<= 4096` bytes). Set by `docker-compose.yml`, which mounts [`config/system_prompt.md`](../config/system_prompt.md) read-only. CLI subcommands (`auth`, `credentials`, `db`, `mcp`, `skills`) do not require it |
| `CREDENTIALS_KEY` | Yes (`mail-indexer`, OAuth2/header MCP) | Base64 of 32 random bytes (`openssl rand -base64 32`) encrypting per-user mail, Google OAuth, and MCP credentials. Required by `mail-indexer` and fatal to `nestor` daemon startup whenever an enabled MCP server uses `header` or `oauth2` delivery (including Google servers when `GOOGLE_OAUTH_CLIENT_ID` and `GOOGLE_OAUTH_CLIENT_SECRET` are set); also needed for mail tools, mail intake, and `credentials set`/`google-auth`/`mail` CLI commands (`credentials mail-contacts` does not require it) |
| `LLM_MODEL` | No | Model alias to use. Default `cheap` |
| `WEB_SEARCH_MODEL` | No | Model alias used by the `web_search` tool. Default `web-search` |
| `TITLE_MODEL` | No | Model alias used for asynchronous zero-tool auto-titling of new Web UI `app` conversations. Default `cheap` |
| `HISTORY_LIMIT` | No | Messages of the conversation sent to the model. Default `30` |
| `MAX_LOOP_ITERATIONS` | No | Model calls allowed for one owner message. Default `32` (Tier 2 receptionist turns stay capped at `8`) |
| `ENABLE_DEMO_TOOLS` | No | Register `current_time` and `notify_self` demo tools. Default `false` |
| `APPROVAL_TTL` | No | How long a proposed critical action waits for an approval decision before expiring. Default `24h` |
| `APPROVAL_STALE_AFTER` | No | How long an approved action may run before a sweep marks its outcome unknown and notifies the owner. Default `5m` |
| `MAIL_INTAKE_SWEEP_INTERVAL` | No | Fallback sweep interval for `email_inbox_events`. Default `30s` |
| `MAIL_SYNC_INTERVAL` | No | `mail-indexer` incremental IMAP sync interval. Default `2m` |
| `MAIL_SYNC_BATCH_SIZE` | No | Messages indexed per batch in `mail-indexer`. Default `50` |
| `MAIL_FLAG_REFRESH_INTERVAL` | No | How often `mail-indexer` refreshes flags/expunges when `CONDSTORE` is unavailable. Default `15m` |
| `MAIL_IDLE_CYCLE_INTERVAL` | No | IMAP `IDLE` watcher renewal cycle on `assistant` `INBOX` (`<= 29m`). Default `20m` |
| `TIMEZONE` | No | IANA timezone for local clock context, tasks and reminders. Default `Europe/Zurich` |
| `MCP_CONFIG` | No | Path of the reviewed `mcp.yaml`. Set by `docker-compose.yml`, which mounts [`config/mcp.yaml`](../config/mcp.yaml). Unset: no MCP servers |
| `SKILLS_CONFIG` | Yes (`sandboxd`); No (`nestor`) | Path of the reviewed `skills.yaml`. Set by `docker-compose.yml`, which mounts [`config/skills.yaml`](../config/skills.yaml) read-only. Required by `sandboxd`; unset on `nestor` disables skills |
| `SKILLS_DIR` | Yes (`sandboxd`); with `SKILLS_CONFIG` (`nestor`) | Folder with one subfolder per skill. Set by `docker-compose.yml`, which mounts [`skills/`](../skills/) read-only |
| `SANDBOXD_URL` | No | Where `nestor` (skill scripts and on-demand `mail_read_attachment` PDF fallback) and `mail-indexer` (PDF extraction) reach `sandboxd`; must be an `http` URL to an internal host. Set by `docker-compose.yml` to `http://sandboxd:8080` |
| `SANDBOXD_ADDR` | No | Listen address for `sandboxd` ([`cmd/sandboxd/main.go`](../cmd/sandboxd/main.go)). Default `:8080` |
| `ADMIN_USER_ID` | No | Internal user ID (not a Telegram ID) who receives operational alerts, such as an MCP tool waiting for `nestor mcp approve`. Unset: alerts are only logged |
| `GOOGLE_MAPS_API_KEY` | No | Optional API key for the `google-maps` MCP server in `config/mcp.yaml`. Unset: only `google-maps` is disabled |
| `GOOGLE_OAUTH_CLIENT_ID` | No | Optional Google OAuth 2.0 client ID for all five OAuth2 Google servers in `config/mcp.yaml` (first-party `google-contacts` plus `google-calendar`, `google-docs`, `google-drive`, `google-workspace-search`) and required by `nestor credentials google-auth` ([`cmd/nestor/google_auth.go`](../cmd/nestor/google_auth.go)). Unset: those five MCP servers are disabled at startup |
| `GOOGLE_OAUTH_CLIENT_SECRET` | No | Optional Google OAuth 2.0 client secret paired with `GOOGLE_OAUTH_CLIENT_ID` (required by the same five OAuth2 Google MCP servers and `nestor credentials google-auth`) |
| `BRIEFINGS_DIR` | No | Directory containing reviewed `morning.md` and `afternoon.md` prompts (mounted read-only at `/etc/nestor/briefings` on `nestor` in Compose). Unset: briefing scheduler disabled. CLI subcommands (`auth`, `credentials`, `db`, `mcp`, `skills`) never read it |
| `BRIEFING_MODEL` | No | LiteLLM alias used for briefing synthesis (default: `LLM_MODEL` / `cheap`) |
| `BRIEFING_SYNTHESIS_TIMEOUT` | No | Per-request timeout for briefing synthesis model calls (default `60s`) |
| `BRIEFING_TICK_INTERVAL` | No | Scheduler tick interval for proactive briefings (default `30s`) |
| `HTTP_LISTEN_ADDR` | No | TCP bind address for Nestor's HTTP REST API and embedded UI (e.g. `:8080` in Compose, `127.0.0.1:8080` locally). Empty disables the HTTP server |
| `HTTP_SESSION_TTL` | No | Lifetime of HTTP browser sessions (positive duration, default `168h`) |
| `HTTP_INSECURE_COOKIE` | No | Allow non-`Secure` `nestor_session` cookies strictly when `HTTP_LISTEN_ADDR` binds loopback (`127.0.0.1`, `::1`, `localhost`). Default `false`; fatal startup error on non-loopback addresses |
| `HTTP_TRUST_PROXY_HEADERS` | No | Trust rightmost `X-Forwarded-For` IP from Caddy for login rate limiting. Default `false` (`true` in Compose) |
| `TAILSCALE_HOSTNAME` | No | Tailscale MagicDNS node name for the Compose sidecar (`TS_HOSTNAME`). Default `nestor` (served at `https://<hostname>.<tailnet>.ts.net`) |
| `TS_AUTHKEY` | No | Optional Tailscale pre-auth key or OAuth client secret for headless sidecar enrollment. If empty, `containerboot` prints an interactive login URL in `docker compose logs tailscale` |
| `TS_EXTRA_ARGS` | No | Optional extra flags appended after `--advertise-exit-node` in `tailscale up` (e.g. `--advertise-tags=tag:nestor` when pairing with an OAuth client secret) |

## Web UI authentication and Tailscale TLS

Web login accounts bind an existing internal user (`users.id`) to a lowercase login name
(`^[a-z0-9._-]{3,64}$`) and a salted Argon2id password hash (`12`–`128` UTF-8 bytes without NUL or
control characters) stored in `web_credentials`, managed solely via [`cmd/nestor/auth.go`](../cmd/nestor/auth.go)
with `DATABASE_URL`:

```sh
# List users, web credential status, and active HTTP session counts
docker compose -f deploy/docker-compose.yml exec nestor /nestor auth list

# Set or rotate a user's web password via stdin (revokes existing HTTP sessions)
printf 'correct-horse-battery\n' | \
  docker compose -f deploy/docker-compose.yml exec -T nestor /nestor auth set-password 1 etienne

# Revoke active HTTP sessions or disable web access for a user
docker compose -f deploy/docker-compose.yml exec nestor /nestor auth revoke-sessions 1
docker compose -f deploy/docker-compose.yml exec nestor /nestor auth disable 1
```

In Compose, a dedicated kernel-mode `tailscale` sidecar (`TS_USERSPACE=false`, `/dev/net/tun`,
`NET_ADMIN`/`NET_RAW`, IP forwarding sysctls, `--advertise-exit-node`, zero host ports or host
socket mounts) terminates `*.ts.net` TLS via [`deploy/tailscale/serve.json`](../deploy/tailscale/serve.json)
(`AllowFunnel: false`) and proxies to [`deploy/Caddyfile`](../deploy/Caddyfile) running inside
`network_mode: service:tailscale` (`bind 127.0.0.1` on `:8080`), which forwards over the
`internal: true` `web` network to `nestor:8080` while preserving client IPs for rate limiting.
Enable **MagicDNS** and **HTTPS Certificates** in your Tailscale admin console (`DNS` settings),
then either set `TS_AUTHKEY` (plus `TS_EXTRA_ARGS` if using tagged OAuth secrets) in `deploy/.env`
or approve the interactive URL printed by `docker compose -f deploy/docker-compose.yml logs tailscale`.
To use the sidecar as a tailnet exit node, approve the **Exit Node** route for the machine in the
Tailscale admin console (requires `/dev/net/tun` on the host).
For local development without Tailscale, run `nestor` directly with `HTTP_LISTEN_ADDR=127.0.0.1:8080`
and `HTTP_INSECURE_COOKIE=true`.

## Models

LLM requests go exclusively through [`deploy/litellm.yaml`](../deploy/litellm.yaml), which maps
the logical aliases `cheap`, `strong`, and `web-search` to concrete provider models. Swapping a
model is a config change in `deploy/litellm.yaml` (and `LLM_MODEL` / `WEB_SEARCH_MODEL` /
`BRIEFING_MODEL` / `TITLE_MODEL` if changing which alias is used) with no Go code changes.

## MCP servers

[`config/mcp.yaml`](../config/mcp.yaml) lists the MCP servers Nestor connects to (`timezone`,
`google-maps`, `google-contacts`, `google-calendar`, `google-docs`, `google-drive`, and
`google-workspace-search`) and the risk of each tool it may use (validated and started by
[`cmd/nestor/mcpstart.go`](../cmd/nestor/mcpstart.go)). Every tool stays disabled until an
administrator approves it via [`cmd/nestor/mcp.go`](../cmd/nestor/mcp.go) after reviewing its
description and schema; once approved, a tool remains active using its previously approved pin if its
live definition changes until re-approved or revoked. Health checks
([`internal/mcp/health.go`](../internal/mcp/health.go)) run on each server's `health_interval`
(default `30s`; `5m` for Google servers). Set `ADMIN_USER_ID` to your internal user ID
(`SELECT id, display_name FROM users;`) to receive one batched Telegram summary per server when
tools await initial approval or change (plus a one-time startup resend for any unapproved or drifted
pins).

```sh
# Inspect pin states (approved, drifted, unapproved)
docker compose -f deploy/docker-compose.yml exec nestor /nestor mcp status

# Review diffs and confirm [y/N] interactively for one or more tools on a server
docker compose -f deploy/docker-compose.yml exec -it nestor /nestor mcp approve timezone get_time convert_time

# Disable one or more approved tools (takes effect at the next health check or restart)
docker compose -f deploy/docker-compose.yml exec nestor /nestor mcp revoke timezone convert_time
```

Approved updates hot-reload and revocations unregister at the next `health_interval` tick or
daemon restart. The first-party MCP server binaries accept `-addr` (default `:8080`) on
[`cmd/mcp-timezone/main.go`](../cmd/mcp-timezone/main.go) and `-addr` (default `:8080`) plus
`-people-base-url` on [`cmd/mcp-google-contacts/main.go`](../cmd/mcp-google-contacts/main.go). For
Google Workspace setup, OAuth onboarding (`nestor credentials google-auth <user-id>`), and approving
Workspace tools, see [the Google MCP guide](google_mcps.md) and
[the Google OAuth guide](google_oauth.md). For any other per-user credential, store each user's
secret from stdin via [`cmd/nestor/credentials.go`](../cmd/nestor/credentials.go) (never in shell
history or logs):

```sh
docker compose -f deploy/docker-compose.yml exec -T nestor /nestor credentials set 1 todoist_token < token.txt
```

## Email setup and trusted contacts

Configure personal and assistant (`nestor@`) IMAP/SMTP accounts per internal user ID
([`cmd/nestor/mail.go`](../cmd/nestor/mail.go)), store IMAP and SMTP secrets separately from stdin,
verify connectivity, and manage Tier 2 trusted external contacts
([`cmd/nestor/mail_contacts.go`](../cmd/nestor/mail_contacts.go)):

```sh
# Configure an account and store its split IMAP/SMTP secrets from stdin
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail upsert 1 primary --role personal --address you@example.com
docker compose -f deploy/docker-compose.yml exec -T nestor /nestor credentials mail set-secret 1 primary --kind imap < imap_pass.txt
docker compose -f deploy/docker-compose.yml exec -T nestor /nestor credentials mail set-secret 1 primary --kind smtp < smtp_pass.txt
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail list 1
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail test 1 primary --smtp

# Allowlist a Tier 2 trusted external contact for nestor@ intake
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail-contacts upsert 1 colleague@example.com --name "Colleague"
docker compose -f deploy/docker-compose.yml exec nestor /nestor credentials mail-contacts list 1
```

- **`mail upsert` flags and defaults:** `--display-name`, `--imap-host` (default `imap.migadu.com`),
  `--imap-port` (default `993`), `--imap-username` (defaults to `--address`), `--smtp-host` (default
  `smtp.migadu.com`), `--smtp-port` (default `465`), `--smtp-tls` (`implicit|starttls`, default
  `implicit`), `--smtp-username` (defaults to `--address`), `--max-per-hour` (default `10`),
  `--max-per-day` (default `20`), and `--owner-addresses` (comma-separated owner addresses allowed
  for `assistant` intake).
- **`mail-contacts upsert` flags:** `--name`, `--capabilities` (default
  `schedule_meeting,intake_request`), `--max-replies-per-day` (default `10`), and `--enabled`
  (default `true`).
- Other subcommands: `mail delete <user-id> <account>` and
  `mail-contacts <disable|delete> <user-id> <email>`.

## Skills

Reviewed skills live under [`skills/`](../skills/README.md) and are enabled per user in
[`config/skills.yaml`](../config/skills.yaml) with pinned content hashes
([`internal/skills/load.go`](../internal/skills/load.go), [`cmd/nestor/skills.go`](../cmd/nestor/skills.go)).
After reviewing every file in a skill folder, compute its pin entry with:

```sh
go run ./cmd/nestor skills pin weekly-review
```

Paste the printed entry into `config/skills.yaml`. Any unpinned change disables the skill at load.

## System prompt and proactive briefings

- **Base prompt:** [`config/system_prompt.md`](../config/system_prompt.md) is mounted read-only
  at `SYSTEM_PROMPT_FILE` (validated by [`internal/prompt/prompt.go`](../internal/prompt/prompt.go)
  as a regular UTF-8 file, `<= 4096` bytes).
- **Briefing templates:** [`config/briefings/morning.md`](../config/briefings/morning.md) and
  [`config/briefings/afternoon.md`](../config/briefings/afternoon.md) are mounted read-only at
  `BRIEFINGS_DIR` and validated with the same regular UTF-8 `<= 4096` byte rules.
- **Per-user briefing runtime settings:** Schedules, pauses (`pause_until`), manual runs, and
  optional morning `calendar_ids` allowlists (to target specific calendars or bypass
  `list_calendars` DLP/grounding restrictions; clear back to all calendars with `[]`) are
  configured per user in conversation via `briefing_configure` (`briefing_list`, `briefing_run`,
  implemented in [`internal/briefings/tools.go`](../internal/briefings/tools.go)).
