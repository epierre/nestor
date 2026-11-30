## MODIFIED Requirements

### Requirement: No Docker socket in the agent
The system MUST NOT give the agent process or `mail-indexer` direct access to the container runtime; sandbox runs SHALL go through a sidecar that only accepts fixed reviewed operations (`POST /run` for a bundled script of an enabled skill, and `POST /extract-pdf` for isolated `pdftotext` extraction in a pinned networkless extractor image) and refuses arbitrary images or commands.

#### Scenario: Arbitrary image request
- **WHEN** the agent asks the sidecar to run an image or command other than a bundled skill script
- **THEN** the sidecar refuses and logs the request

#### Scenario: PDF extraction runs without arbitrary image or command
- **WHEN** `mail-indexer` sends raw PDF bytes to `sandboxd` via `POST /extract-pdf`
- **THEN** `sandboxd` executes only `pdftotext` inside a networkless throwaway `nestor-pdf-extractor` container with read-only rootfs, dropped capabilities, memory/PID/timeout limits, and capped stdout capture, never accepting an arbitrary image or command
