## ADDED Requirements

### Requirement: First-party app conversations and channel context
`Agent.HandleAppTurn` SHALL run turns on `'app'` conversations serialized per `(user_id, conversation_id)` without acquiring the Telegram user lock or treating `"/new"` as a reset command, SHALL surface open `[From ...]` trusted-contact intake tasks strictly as `[data]`-marked `RoleTool` messages, and SHALL add `'app'` channel guidance in `Agent.systemPrompt`. `TITLE_MODEL` SHALL default to `"cheap"` and be exempt on administrative CLI subcommands.

#### Scenario: Concurrent app conversations and literal /new do not disturb Telegram or each other
- **WHEN** user A has an open `'telegram'` conversation and sends `"/new"` in an `'app'` conversation alongside a concurrent message in a second `'app'` conversation
- **THEN** user A's `'telegram'` conversation remains open, each `'app'` conversation keeps isolated history, and `"/new"` is sent to the model as ordinary user text without closing any conversation

#### Scenario: Open trusted-contact intake tasks are surfaced as data in app conversations
- **WHEN** user A has an open task `"[From Alice] Review contract (thread <m1>)"` created by `intake_add_request` and runs a turn in an `'app'` conversation
- **THEN** the model request includes that open task summary strictly as a `[data]`-marked `RoleTool` message alongside `'app'` channel guidance in the system message

#### Scenario: Administrative CLI subcommands run without TITLE_MODEL validation failure
- **WHEN** `nestor auth list` or `nestor db` runs without `TITLE_MODEL` or `SYSTEM_PROMPT_FILE` set
- **THEN** configuration loading succeeds without requiring a title model
