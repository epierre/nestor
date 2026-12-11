## MODIFIED Requirements

### Requirement: Bounded loop
The system MUST stop processing a message after the configured maximum number of model calls (`MAX_LOOP_ITERATIONS`, defaulting to `32` for owner turns) and reply with an error notice.

#### Scenario: Runaway loop
- **WHEN** the model keeps returning tool calls and the maximum is 8
- **THEN** exactly 8 model calls are recorded for that message and the user receives an error notice

#### Scenario: Default owner loop limit allows 32 iterations
- **WHEN** `MAX_LOOP_ITERATIONS` is unset in configuration
- **THEN** `config.Load` sets `MaxLoopIterations` to `32` so owner turns can execute multi-chunk attachment reading and follow-up calls
