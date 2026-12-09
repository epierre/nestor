## MODIFIED Requirements

### Requirement: Reviewed briefing prompt files
When `BRIEFINGS_DIR` is set, the assistant daemon SHALL load `morning.md` and `afternoon.md` at startup, validate each as a regular non-empty UTF-8 file without NUL bytes and at most 4096 bytes, log `path`, `bytes`, and `sha256` without prompt text, and MUST fail fast on invalid files. Administrative CLI subcommands (`auth`, `credentials`, `db`, `mcp`, `skills`) SHALL NOT require `BRIEFINGS_DIR`.

#### Scenario: Valid briefing prompts loaded at daemon startup
- **WHEN** the assistant daemon starts with `BRIEFINGS_DIR` pointing to a read-only directory containing valid `morning.md` and `afternoon.md` files
- **THEN** startup logs `path`, `bytes`, and `sha256` for both files without logging prompt contents, and `deploy/docker-compose.yml` mounts `config/briefings` read-only on `nestor` only

#### Scenario: Invalid or missing briefing prompt file stops daemon startup
- **WHEN** the assistant daemon starts with `BRIEFINGS_DIR` set and `morning.md` or `afternoon.md` is missing, non-regular, empty, invalid UTF-8, NUL-containing, or larger than 4096 bytes
- **THEN** the daemon exits with a non-zero status naming the offending prompt file before serving any message

#### Scenario: Administrative CLI subcommands run without BRIEFINGS_DIR
- **WHEN** `nestor auth`, `nestor credentials`, `nestor db`, `nestor mcp`, or `nestor skills` runs with `BRIEFINGS_DIR` unset
- **THEN** configuration loading succeeds without reading any briefing prompt files
