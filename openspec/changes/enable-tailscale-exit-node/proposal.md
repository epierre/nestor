# Enable Tailscale exit node on Compose sidecar

## Why

The `tailscale` sidecar in `deploy/docker-compose.yml` currently runs in userspace networking mode (`TS_USERSPACE=true`, `cap_drop: [ALL]`, no `/dev/net/tun` device) solely to terminate `*.ts.net` TLS via Tailscale Serve for Nestor's Web UI. Self-hosted users who already run Nestor's always-on Tailscale node on their home server or VPS also want that node to act as a Tailscale exit node (`--advertise-exit-node`).

Tailscale's userspace networking mode does not support kernel-level exit-node packet forwarding. Switching the `tailscale` sidecar to kernel TUN mode (`/dev/net/tun`, `TS_USERSPACE=false`, minimal `NET_ADMIN` + `NET_RAW` capabilities, and IP forwarding sysctls) and advertising `--advertise-exit-node` enables exit-node routing alongside existing Tailscale Serve HTTPS termination while preserving `tailscale` and `caddy` network and secret isolation from Nestor's backend services.

## What changes

- **Compose topology (`deploy/docker-compose.yml`):**
  - Switch `tailscale` from `TS_USERSPACE: "true"` to `TS_USERSPACE: "false"`.
  - Always include `--advertise-exit-node` in `TS_EXTRA_ARGS` (`"--advertise-exit-node ${TS_EXTRA_ARGS:-}"`) so custom user flags (such as `--advertise-tags=...`) append without dropping exit-node advertisement.
  - Keep `cap_drop: [ALL]` and `security_opt: [no-new-privileges:true]`, and grant only `cap_add: [NET_ADMIN, NET_RAW]`, `devices: [/dev/net/tun:/dev/net/tun]`, and `sysctls` (`net.ipv4.ip_forward: 1`, `net.ipv6.conf.all.forwarding: 1`) required for kernel TUN exit-node forwarding.
  - Keep `tailscale` attached strictly to `tailscale-egress` and `web` (`internal: true`), with zero host ports and zero Nestor, database, LLM, Telegram, or encryption secrets. Keep `caddy` unchanged in `network_mode: service:tailscale`.
- **Compose isolation tests (`deploy/compose_test.go`):**
  - Update `TestTailscaleSidecarAndCaddyIsolated` to verify kernel-mode exit-node settings (`TS_USERSPACE=false`, `--advertise-exit-node`, `NET_ADMIN`/`NET_RAW`, `/dev/net/tun`, IP forwarding sysctls) while continuing to enforce zero ports, zero Nestor secrets, and strict network/Caddy isolation.
- **Documentation (`deploy/.env.example`, `README.md`, `docs/architecture.md`, `docs/configuration.md`, `docs/operations.md`):**
  - Document that the `tailscale` sidecar advertises itself as an exit node and requires one-time approval in the Tailscale admin console, plus host `/dev/net/tun` availability.

## Capabilities

- `http-conversations` (modified)

## Constitution principles touched

- **4. Personal data stays on the host:** `tailscale` remains self-hosted on the operator's host and still holds zero Nestor, database, LLM, Telegram, or credential data; `web` remains `internal: true` and `nestor` HTTP endpoints remain session-authenticated.
- **7. Secrets never live in the repo:** `tailscale` continues to receive only optional `TS_AUTHKEY` / `TS_EXTRA_ARGS` from environment variables; no keys or tokens are committed.
- **8. Small, reversible steps:** Scoped strictly to Compose deployment config, `deploy/compose_test.go`, and docs with zero Go runtime or database schema changes.

## Non-goals

- Adding Tailscale subnet routing (`--advertise-routes`), Tailscale Funnel (`AllowFunnel` remains `false`), or `network_mode: host` on `tailscale`.
- Changing `nestor`, `caddy`, `mail-indexer`, `sandboxd`, or any Go runtime package.
- Automating exit-node approval in the Tailscale admin console via API.
