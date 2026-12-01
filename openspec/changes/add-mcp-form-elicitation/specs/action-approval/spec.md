## MODIFIED Requirements

### Requirement: Execute at most once
The system SHALL execute an approved action at most once regardless of how many times Approve is activated, and SHALL pass an approved-critical-execution marker in context to `tool.Execute`.

#### Scenario: Double tap
- **WHEN** the user taps Approve twice in quick succession
- **THEN** the tool executes exactly once and the second tap yields "This action is no longer pending"

#### Scenario: Approved execution carries the approved-critical-execution marker
- **WHEN** the gate executes an approved critical tool
- **THEN** the context passed to `tool.Execute` reports true for `IsApprovedCriticalExecution(ctx)`
