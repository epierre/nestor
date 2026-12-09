## MODIFIED Requirements

### Requirement: Base system prompt file
The assistant daemon SHALL load its base system prompt at startup from the regular UTF-8 file named by `SYSTEM_PROMPT_FILE`, trim whitespace, log the path, raw byte length and SHA-256 digest without logging prompt text, and use it in every model request. Administrative CLI subcommands (`auth`, `credentials`, `db`, `mcp`, `skills`) SHALL NOT require `SYSTEM_PROMPT_FILE`.

#### Scenario: Valid system prompt file loaded at startup
- **WHEN** `SYSTEM_PROMPT_FILE` points to a regular UTF-8 file of at most 4096 bytes containing non-whitespace text and a user sends a message
- **THEN** startup logs the file path, raw byte length and `sha256`-prefixed digest without logging the prompt text, and the system message in the model request begins with the file's trimmed text

#### Scenario: Administrative subcommands run without system prompt file
- **WHEN** `nestor auth`, `nestor credentials`, `nestor db`, `nestor mcp`, or `nestor skills` is invoked with `SYSTEM_PROMPT_FILE` unset
- **THEN** configuration loading succeeds without reading a system prompt file
