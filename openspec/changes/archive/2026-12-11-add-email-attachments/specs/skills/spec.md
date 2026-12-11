## MODIFIED Requirements

### Requirement: No Docker socket in the agent
The system MUST NOT give the agent process or `mail-indexer` direct access to the container runtime; sandbox runs SHALL go through a sidecar (`sandboxd`, reachable on the internal `sandbox` network by `mail-indexer` and `nestor`) that only accepts fixed reviewed operations (`POST /run` for a bundled script of an enabled skill, and `POST /extract-pdf` for isolated `pdftotext` extraction in a pinned networkless extractor image), refuses arbitrary images or commands, acquires its single-container PDF slot before streaming request payloads into container `stdin` (rejecting empty payloads with HTTP `400` and payloads exceeding `25 MiB` with HTTP `413` without pre-slot full-body `io.ReadAll` buffering), and logs content-free `request_id`, `caller`, `queue_wait_ms`, and `oom_killed` status.

#### Scenario: Arbitrary image request
- **WHEN** the agent asks the sidecar to run an image or command other than a bundled skill script
- **THEN** the sidecar refuses and logs the request

#### Scenario: PDF extraction runs without arbitrary image or command
- **WHEN** `mail-indexer` or `nestor` sends raw PDF bytes to `sandboxd` via `POST /extract-pdf`
- **THEN** `sandboxd` acquires its PDF extraction slot first, streams the payload directly into `pdftotext` inside a networkless throwaway `nestor-pdf-extractor` container with read-only rootfs, dropped capabilities, memory/PID/timeout limits, and capped stdout capture without pre-slot full-body buffering, logs `request_id`, `caller`, `queue_wait_ms`, and `oom_killed` status (`exit_code == 137`), and never accepts an arbitrary image or command

#### Scenario: Oversized or empty PDF request is rejected cleanly
- **WHEN** a caller posts an empty body or a payload exceeding `25 MiB` to `POST /extract-pdf`
- **THEN** `sandboxd` rejects the request with HTTP `400` (empty) or HTTP `413` (oversized) without exceeding its memory cap or creating a container
