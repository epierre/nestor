# observability Specification

## Purpose
Makes every model interaction inspectable after the fact: what was sent, what came back,
how long it took and what it cost.

## Requirements

### Requirement: Model call log
The system SHALL record every model call with user ID, conversation ID, model name, `purpose` (`'chat'`, `'web_search'`, `'briefing'`, or `'title'`), start time, latency, prompt tokens, completion tokens, estimated cost, status, error text, full request and full response.

#### Scenario: Successful call recorded
- **WHEN** a user sends a message and the model replies successfully
- **THEN** one model call row exists with that user's ID, status ok, non-zero latency, token counts from the response usage, and the request and response bodies

#### Scenario: Failed call recorded
- **WHEN** a model call times out
- **THEN** a model call row exists with status error, the timeout as error text, and the request body

#### Scenario: Web search tool model call recorded
- **WHEN** a user message triggers `web_search`
- **THEN** every attempt made by `web_search` is recorded in `model_calls` with the requesting user's ID, the active conversation ID, the configured `WEB_SEARCH_MODEL` alias, `purpose: "web_search"`, latency, tokens, proxy-reported cost (or null), status, and redacted request/response bodies, and structured logs share the turn's `request_id` and `user_id` without logging query or response text

#### Scenario: App auto-title model call recorded with title purpose
- **WHEN** a new `'app'` conversation triggers async title generation using `TITLE_MODEL` (whether succeeding or timing out)
- **THEN** the attempt is recorded in `model_calls` under the owner's `user_id` and new `conversation_id` with `purpose: "title"` and the configured `TITLE_MODEL` alias

### Requirement: Cost estimate
The system SHALL store the cost reported by the proxy for each call when present, and SHALL store null (not zero) when no cost is reported.

#### Scenario: Proxy omits cost
- **WHEN** the proxy response carries no cost information
- **THEN** the call row's cost is null

#### Scenario: Cost per user
- **WHEN** two users have each made model calls
- **THEN** total cost per user can be computed from the call log alone

### Requirement: No secrets in logs
The system MUST NOT write API keys, the Telegram bot token, user passwords, password hashes, HTTP session tokens, or `Cookie` and `Set-Cookie` header values to application logs or to the call log.

#### Scenario: Request logging
- **WHEN** a model request is recorded
- **THEN** the stored request contains no Authorization header or API key value

#### Scenario: HTTP auth and session requests omit passwords and cookies from logs
- **WHEN** a client submits `POST /api/auth/login` with password `"super-secret-pass"` and subsequently calls `GET /api/conversations` carrying `__Host-nestor_session=secret-cookie-token`
- **THEN** zero emitted application log lines contain `"super-secret-pass"`, its Argon2id hash, `"secret-cookie-token"`, or raw `Cookie` / `Set-Cookie` headers

### Requirement: Structured application logs
The system SHALL emit structured JSON logs carrying `request_id` and `user_id` across channel events, HTTP requests, detached `'app'` turns (`origin_request_id` and `turn_id`), auth events, model calls, tool dispatches, outcome notices, and background sweeps without logging message text, conversation titles, previews, `thread_key` values, or tool contents.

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

#### Scenario: App conversation mutations and background turns log correlation without titles or message text
- **WHEN** user A submits `POST /api/conversations` with `"secret-app-prompt"` and `PATCH /api/conversations/{id}` with `"Secret Custom Title"`, triggering a background turn and async title call
- **THEN** HTTP and worker logs include `request_id`, `origin_request_id`, `turn_id`, `user_id`, `conversation_id`, `purpose`, and status fields, and zero log lines contain `"secret-app-prompt"` or `"Secret Custom Title"`
