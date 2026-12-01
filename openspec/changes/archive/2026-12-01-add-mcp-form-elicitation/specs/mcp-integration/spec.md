## ADDED Requirements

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
