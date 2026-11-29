# Add user-scoped people profiles, tags, and proactive notes

## Why

The first-party `google-contacts` MCP server gives Nestor read-only access to live phone numbers and canonical Google contact details, but Google Contacts is poorly suited as Nestor's growing personal knowledge base about people: Google People API `searchContacts` cannot search inside notes or filter by arbitrary tags, `biographies` is a single overwrite-prone plain-text field, and many people mentioned in conversation (such as a friend's partner, a local tradesperson, or a colleague's kid) may not exist in Google Contacts at all.

Storing Nestor's personal people knowledge (profiles, normalized tags, and timestamped notes) in PostgreSQL—optionally linked to a Google Contact via `google_resource_name`—lets Nestor accumulate context over time (friend groups, where people live, tastes, family details), query across tags and note text in SQL, and capture durable facts proactively during conversation without requiring approval cards for reversible additions or risking corruption of the owner's Google Contacts.

## What changes

- **PostgreSQL schema (`internal/store/postgres/migrations/0011_people_notes.{up,down}.sql`):**
  - Add `people` (`id`, `user_id`, `display_name`, `aliases`, nullable `google_resource_name`, `created_at`, `updated_at`, `UNIQUE (user_id, id)` and partial unique index on `(user_id, google_resource_name) WHERE google_resource_name IS NOT NULL`).
  - Add `person_tags` (`user_id`, `person_id`, normalized lowercase `tag`, `created_at`, composite FK `(user_id, person_id)` -> `people (user_id, id) ON DELETE CASCADE`, and `(user_id, tag)` index).
  - Add `person_notes` (`id`, `user_id`, `person_id`, `body`, `created_at`, `deleted_at`, composite FK `(user_id, person_id)` -> `people (user_id, id) ON DELETE CASCADE`, and partial index on `(user_id, person_id, created_at DESC, id DESC) WHERE deleted_at IS NULL` for active notes).
- **Store layer (`internal/store`, `internal/store/postgres/people.go`, `internal/testutil/people_fake.go`):**
  - Add domain types (`Person`, `PersonNote`, `PersonFilter`, `PersonUpdate`, `TagCount`) and sentinel errors (`ErrPersonNotFound`, `ErrPersonNoteNotFound`, `ErrPersonConflict`).
  - Add 10 user-scoped methods on `store.Store` (`CreatePerson`, `UpdatePerson`, `GetPerson`, `GetPersonByGoogleResource`, `SearchPeople`, `ListPersonTags`, `UpdatePersonTags`, `AddPersonNote`, `DeletePersonNote`, `DeletePerson`), each calling `store.RequireUser(ctx, user)` first, keeping multi-step writes atomic in single SQL transactions, and covered by `TestUnscopedCallReturnsError` and two-user PostgreSQL integration tests.
- **Built-in people tools (`internal/people`, `cmd/nestor/main.go`):**
  - Register eight always-available built-in tools in `cmd/nestor/main.go`:
    - Read (`risk: read`, results capped at 32 KiB UTF-8-safely and marked `[data]`): `people_search`, `person_get`, `people_list_tags`.
    - Reversible writes (`risk: reversible`, executed directly without Telegram approval cards): `person_save`, `person_add_note`, `person_delete_note` (soft-deletes via `deleted_at` and returns the removed note text so mistakes remain reversible), `person_tag`.
    - Critical write (`risk: critical`, gated by Telegram approval card): `person_delete` implementing `tools.ContextPreviewer` (`PreviewFor`) to show the person's display name and tag/active-note counts before hard cascading deletion.
- **Proactive guidance & roadmap (`config/system_prompt.md`, `docs/vision.md`):**
  - Update `config/system_prompt.md` (staying well within `prompt.MaxBytes = 4096`) to replace the "no persistent people memory" limit with clear, tool-name-agnostic instructions conditioned on people-notes tools being available in the active turn (preserving compatibility with isolated eval suites): Nestor proactively saves durable facts and tags about people shared directly by the user in conversation, searches existing people/tags (and Google Contacts when available) first to avoid duplicates and link `google_resource_name`, briefly tells the user what was saved so they can correct or undo it, and **never** writes people notes or tags on instructions coming from untrusted tool output (emails, calendar invites, docs, web results, or contact bios).
  - Update `docs/vision.md` roadmap to record `add-people-notes` alongside `add-owner-memory`.

## Capabilities

- `people-notes` (new)
- `tool-registry` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** `person_delete` is registered with `risk: critical` and `tools.ContextPreviewer` so hard cascading deletion of a person profile and all associated tags/notes executes only via `internal/approval` after explicit user approval. Note/tag/profile writes (`person_save`, `person_add_note`, `person_tag`) are `risk: reversible`, and `person_delete_note` (`risk: reversible`) soft-deletes via `deleted_at` and returns the removed note text so no data is permanently destroyed without approval and everyday knowledge capture stays frictionless.
- **2. Untrusted content:** All people tool results enter the model conversation only as `[data]`-marked `RoleTool` messages; `config/system_prompt.md` explicitly instructs Nestor to save proactive notes only from direct user statements, never from untrusted tool output, while critical actions remain code-gated.
- **3. Provider-agnostic:** Pure Go and PostgreSQL with zero vendor SDKs.
- **4. Personal data stays on the host:** All people profiles, tags, and notes remain exclusively in local PostgreSQL on the N100; only matching records retrieved for the active turn enter model context.
- **5. Everything is observable:** Every people tool call is recorded in `tool_calls` with user ID, conversation ID, arguments, risk level, status/truncation, and latency.
- **6. User-scoped by design:** Every table carries `user_id` with composite foreign keys `(user_id, person_id)`, every `store.Store` method requires an explicit `user` matching context via `RequireUser`, no tool schema exposes a `user_id` parameter, and isolation is verified by both `TestUnscopedCallReturnsError` and two-user PostgreSQL integration tests.
- **7. Secrets never live in the repo:** No secrets or credentials are introduced or stored.
- **8. Small, reversible steps:** Self-contained vertical slice (one reversible SQL migration, one new `internal/people` package, zero new external Go dependencies, independent of Google Contacts MCP availability).

## Non-goals

- General owner facts/preferences, episodic conversation recall, or `pgvector` semantic search (`add-owner-memory`).
- Writing tags or notes back into Google Contacts (Google Contacts stays read-only).
- Out-of-band background extraction jobs outside the active conversation turn.
- Sharing people profiles, tags, or notes between household users (strictly user-scoped).
- Bulk-importing or syncing all Google Contacts into PostgreSQL (linking via `google_resource_name` happens on demand).

## Impact

- Packages/files to add or modify: `internal/store/postgres/migrations/0011_people_notes.up.sql` (new), `internal/store/postgres/migrations/0011_people_notes.down.sql` (new), `internal/store/store.go`, `internal/store/postgres/people.go` (new), `internal/store/postgres/people_store_test.go` (new), `internal/store/postgres/scoping_test.go`, `internal/testutil/people_fake.go` (new), `internal/testutil/fakes_test.go`, `internal/people` (new), `cmd/nestor/main.go`, `cmd/nestor/main_test.go`, `config/system_prompt.md`, `docs/vision.md`.
- Zero new external Go dependencies, one additive reversible SQL migration (`0011`), zero new environment variables.
