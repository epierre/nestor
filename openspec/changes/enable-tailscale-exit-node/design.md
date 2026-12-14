# Design: Tailscale Exit Node on Compose Sidecar

## Context and architecture

Currently, `deploy/docker-compose.yml` runs `tailscale/tailscale:v1.104.7` in userspace mode (`TS_USERSPACE=true`, `cap_drop: [ALL]`, no `devices`, no `sysctls`) solely for Tailscale Serve TLS termination (`deploy/tailscale/serve.json`) in front of `caddy` (`network_mode: service:tailscale`) -> `nestor:8080` over the `internal: true` `web` network.

Userspace networking cannot perform kernel-level IP forwarding for `--advertise-exit-node`. To act as an exit node, `tailscaled` must create a kernel TUN interface (`/dev/net/tun`), configure routing/netfilter rules (`NET_ADMIN`, `NET_RAW`), and forward IPv4/IPv6 packets (`net.ipv4.ip_forward=1`, `net.ipv6.conf.all.forwarding=1`) out through `tailscale-egress`.

## Compose configuration changes (`deploy/docker-compose.yml`)

- `TS_USERSPACE`: `"false"`
- `TS_EXTRA_ARGS`: `"--advertise-exit-node ${TS_EXTRA_ARGS:-}"` — ensures `--advertise-exit-node` is always passed to `tailscale up` even if an operator sets `TS_EXTRA_ARGS` (e.g., `--advertise-tags=tag:nestor`) in `deploy/.env`.
- `cap_drop`: `[ALL]` (retained)
- `cap_add`: `[NET_ADMIN, NET_RAW]` (minimal capabilities for TUN + iptables/nftables NAT/masquerading; no `SYS_ADMIN` or `privileged: true`)
- `devices`: `[/dev/net/tun:/dev/net/tun]`
- `sysctls`:
  - `net.ipv4.ip_forward: 1`
  - `net.ipv6.conf.all.forwarding: 1`
- Unchanged: `security_opt: [no-new-privileges:true]`, `mem_limit: 128m`, `networks: [tailscale-egress, web]`, zero published host ports, zero Nestor/DB/LLM/Telegram/encryption secrets, and `caddy` in `network_mode: service:tailscale`.

## Security boundary analysis

- **Network & secret isolation:** `tailscale` remains isolated from `database`, `default` (LiteLLM), `mcp`, `mcp-egress`, and `sandbox`, and receives zero application secrets.
- **Internal `web` network:** `nestor` listens on `:8080` on `web` (`internal: true`), and all `/api/*` data endpoints require an authenticated `__Host-nestor_session` cookie (only `/api/auth/login` and `/api/auth/logout` are unauthenticated).
- **Minimal capabilities:** Using `cap_drop: [ALL]` + `cap_add: [NET_ADMIN, NET_RAW]` + `/dev/net/tun` avoids `privileged: true` and `network_mode: host`, keeping the container confined to its own network namespace (`tailscale-egress` + `web`).

## External dependencies

No new external dependencies or container images are added; the existing digest-pinned `tailscale/tailscale:v1.104.7` image is reused.

## Failure modes

- **Host lacks `/dev/net/tun` or kernel forwarding support:** `tailscale` container fails to start and logs the TUN/sysctl error, while `nestor` (Telegram, email, reminders, briefings), `postgres`, `litellm`, and `mail-indexer` continue operating normally (`nestor` has no `depends_on: tailscale`).
- **Exit node not yet approved in Tailscale admin console:** Tailscale Serve (`https://<hostname>.<tailnet>.ts.net`) continues serving the Web UI normally; tailnet clients cannot use the node as an exit node until an admin approves the exit-node route in the Tailscale admin console.
- **Tailscale unauthenticated or control plane unavailable:** `tailscale` logs enrollment/connection errors in `docker compose logs tailscale`; backend services continue unaffected.
