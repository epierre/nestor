## MODIFIED Requirements

### Requirement: No secrets in logs
The system MUST NOT write API keys, the Telegram bot token, user passwords, password hashes, HTTP session tokens, or `Cookie` and `Set-Cookie` header values to application logs or to the call log.

#### Scenario: Request logging
- **WHEN** a model request is recorded
- **THEN** the stored request contains no Authorization header or API key value

#### Scenario: HTTP auth and session requests omit passwords and cookies from logs
- **WHEN** a client submits `POST /api/auth/login` with password `"super-secret-pass"` and subsequently calls `GET /api/conversations` carrying `__Host-nestor_session=secret-cookie-token`
- **THEN** zero emitted application log lines contain `"super-secret-pass"`, its Argon2id hash, `"secret-cookie-token"`, or raw `Cookie` / `Set-Cookie` headers

### Requirement: Structured application logs
The system SHALL emit application logs as structured JSON lines carrying a request ID and, when acting for a user, the internal user ID across channel events, HTTP API requests and authentication events, model calls, tool dispatches, outcome notices, and background sweeps or reminder ticks, without logging message text, conversation previews, email `thread_key` values, or tool contents.

#### Scenario: Trace one message
- **WHEN** a user sends one message that results in one model call
- **THEN** the log lines for receiving, calling the model and replying share the same request ID and user ID

#### Scenario: Tool dispatch logged without tool contents
- **WHEN** a user message triggers a tool call carrying secret-looking argument text `"top-secret-arg"`
- **THEN** a structured log line `"tool call finished"` is emitted with the same `request_id` and `user_id`, naming the tool, risk, status, and `latency_ms`, and no log line contains `"top-secret-arg"`

#### Scenario: Background sweep and reminder tick carry request ID
- **WHEN** a stale-approval sweep fails an action or a reminder tick delivers a due reminder
- **THEN** the structured log lines emitted during that run carry both a non-empty `request_id` and the owner's `user_id`

#### Scenario: Authenticated HTTP conversation reads log request_id and user_id without transcript contents
- **WHEN** authenticated user A requests `GET /api/conversations` and `GET /api/conversations/{id}/messages` for a conversation containing `"private-transcript-body"` and email thread key `"<secret-thread@example.com>"`
- **THEN** the structured HTTP request log lines carry a non-empty `request_id`, user A's `user_id`, `method`, route pattern, `status`, and `latency_ms`, and no log line contains `"private-transcript-body"` or `"<secret-thread@example.com>"`
