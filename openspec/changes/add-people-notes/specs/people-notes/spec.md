# people-notes Specification

## Purpose

Lets Nestor store, tag, search, and update user-scoped profiles and timestamped notes about people in PostgreSQL—optionally linked to Google Contacts by `google_resource_name`—so knowledge about people accumulates safely on the host over time.

## ADDED Requirements

### Requirement: People records belong to one user
The system SHALL store every person profile, tag, and note with exactly one user ID, and every store operation and tool execution MUST act only on records belonging to the user in the request context, never distinguishing nonexistent IDs from another user's IDs.

#### Scenario: Another user's person or note ID is isolated
- **WHEN** user A calls `person_get` (by `id` or `google_resource_name`), `person_save` (with `id`), `person_tag`, `person_add_note`, `person_delete_note`, or `person_delete` targeting a `person_id`, `note_id`, or `google_resource_name` owned by user B
- **THEN** `person_delete` proposal preview reports no such person and every operation fails with a not-found error while user B's profile, tags, and notes remain unchanged

#### Scenario: Search, tag listing, and Google-linked save stay isolated per user
- **WHEN** user B has saved people and tags including a person linked to `"people/c123"`, and user A calls `people_search`, `people_list_tags`, or `person_save` without `id` passing `display_name: "Alice"` and `google_resource_name: "people/c123"`
- **THEN** `people_search` and `people_list_tags` reveal none of user B's records or tags, and `person_save` creates a separate person record owned by user A without reading or modifying user B's record

#### Scenario: Unscoped people store call is rejected
- **WHEN** any people store method on `postgres.Store` or `testutil.FakeStore` is called with a context carrying no user ID or carrying a different user ID than the method's `user` argument
- **THEN** it returns `identity.ErrNoUser` or `store.ErrUserMismatch` without executing any query or mutation

### Requirement: Storing and linking people profiles
The system SHALL provide a reversible (`risk: reversible`) `person_save` tool that creates or updates a person profile (display name, aliases, optional `google_resource_name`, tags, and note) without approval, validating all fields upfront, persisting atomically, matching an existing record by non-empty `google_resource_name` when `id` is omitted, and rejecting invalid or conflicting inputs.

#### Scenario: Create a person with tags and initial note without approval
- **WHEN** the model calls `person_save` with `display_name: "Marc"`, `aliases: ["Marco"]`, `tags: ["College Friends", "Lyon"]`, and `note: "Drinks Barolo and lives in Croix-Rousse"`
- **THEN** `person_save` executes immediately without creating a pending action, persists the profile with normalized tags `college-friends` and `lyon` and the timestamped note, and returns the new person ID

#### Scenario: Upsert and link a person by Google resource name
- **WHEN** a person already exists for the user linked to `people/c123` and the model calls `person_save` without `id` and with `google_resource_name: "people/c123"`, `tags: ["climbing"]`, and `note: "Prefers morning coffees"`
- **THEN** the existing person record is updated with the added tag and appended note without creating a duplicate person row

#### Scenario: Update profile fields and unlink Google resource by ID
- **WHEN** a person exists for the user with aliases and a `google_resource_name`, and the model calls `person_save` with `id`, a new `display_name`, `aliases: []`, and `google_resource_name: ""`, or later calls `person_save` with only `id` and no fields, tags, or note to change
- **THEN** the first call updates `display_name`, clears all aliases, and sets `google_resource_name` to `NULL` so another person can later link that resource, and the empty-update call is rejected with a validation error

#### Scenario: Invalid display name, aliases, or trailing field errors are rejected without mutation
- **WHEN** `person_save` is called with a blank or >200-rune `display_name`, more than 20 aliases or a blank/>100-rune alias, or a valid `display_name` paired with an invalid tag or blank note (or `aliases` containing case-variant duplicates such as `["Marc", "marc"]`)
- **THEN** invalid inputs are rejected upfront without creating or modifying any person row, and valid `aliases` are deduplicated case-insensitively preserving first-seen casing

#### Scenario: Invalid or conflicting Google resource name is rejected
- **WHEN** `person_save` is called with a malformed `google_resource_name` (such as `"people/../me"` or `"invalid/1"`) or with a `google_resource_name` already linked to a different person record of the same user
- **THEN** validation or store conflict enforcement rejects the call without creating or modifying any record

### Requirement: Tagging people without approval
The system SHALL provide a reversible (`risk: reversible`) `person_tag` tool to add and remove normalized tags atomically on a user's person record and a read-only (`risk: read`) `people_list_tags` tool returning the user's distinct tags and person counts capped at 32768 bytes with UTF-8-safe truncation.

#### Scenario: Add, normalize, list, and remove tags
- **WHEN** the model calls `person_tag` adding `["  Wine Lover  ", "Lyon"]`, calls `people_list_tags`, and later calls `person_tag` removing `["lyon"]`
- **THEN** tags are stored normalized as `wine-lover` and `lyon`, `people_list_tags` reports their accurate per-user counts, and after removal `lyon` no longer appears on that person

#### Scenario: Blank or invalid tag is rejected
- **WHEN** `person_tag` or `person_save` receives a blank tag, a tag exceeding 64 runes, more than 50 tags in one argument list, or a tag containing characters outside letters, digits, `-`, `_`, and `.` (such as `"!@#"` or `"-bad"`)
- **THEN** validation rejects the call upfront and the person's tags remain unchanged

#### Scenario: Empty or overlapping tag updates are rejected
- **WHEN** `person_tag` is called with both `add` and `remove` empty, or with the same normalized tag in both `add` and `remove` (such as `add: ["Wine Lover"]`, `remove: ["wine-lover"]`)
- **THEN** validation rejects the call upfront without mutating any tags

#### Scenario: Oversized tag list output is truncated safely
- **WHEN** `people_list_tags` formats output exceeding 32768 bytes (including multi-byte UTF-8 tag names)
- **THEN** the result is truncated on a valid UTF-8 rune boundary within 32768 bytes including `\n[truncated: N bytes omitted]` and `tool_calls` records status `truncated`

### Requirement: Accumulating and correcting notes without approval
The system SHALL provide reversible (`risk: reversible`) `person_add_note` and `person_delete_note` tools so Nestor can append multiple timestamped notes to a person over time and soft-delete individual active notes (`deleted_at`) without approval, returning the removed note's ID and text.

#### Scenario: Append multiple timestamped notes and delete one by ID
- **WHEN** the model appends two notes to the same person via `person_add_note`, calls `person_delete_note` with the first note's ID, and later calls `person_delete_note` again with that same ID
- **THEN** both notes are persisted individually with IDs and timestamps prior to deletion, the first `person_delete_note` soft-deletes the note and returns its ID and body text while leaving only the second note visible on reads and searches, and the second `person_delete_note` call fails with not-found

#### Scenario: Oversized or blank note is rejected
- **WHEN** `person_add_note` or `person_save` is called with a whitespace-only note or a note exceeding 1000 runes
- **THEN** validation rejects the call and no note is persisted

### Requirement: Searching and reading people knowledge
The system SHALL provide read-only (`risk: read`) `people_search` and `person_get` tools to search a user's people by normalized tag and text across profiles, tags, and active notes or fetch one record by `id` or `google_resource_name`, returning `[data]`-marked tool messages capped at 32768 bytes with UTF-8-safe truncation.

#### Scenario: Search people by tag, alias, or note text
- **WHEN** a user has saved multiple people with different aliases, tags, and notes (including notes containing literal `%` or `_`, and soft-deleted notes) and the model calls `people_search` filtering by `tag` and/or `query`
- **THEN** only matching records belonging to that user are returned as `[data]` tool messages, soft-deleted notes neither match nor appear, SQL LIKE wildcards are treated literally, and each match shows at most 3 recent active notes with an indicator when earlier notes exist

#### Scenario: List recent people and normalize tag filters
- **WHEN** the model calls `people_search` with `{}` to browse recent people, calls `people_search` with `tag: "College Friends"`, or calls `people_search` with an invalid tag such as `"!@#"`
- **THEN** `{}` returns the user's most recently updated people up to the limit, `"College Friends"` normalizes to `"college-friends"` and matches tagged people, and `"!@#"` is rejected with a validation error

#### Scenario: Get person by ID or Google resource name
- **WHEN** the model calls `person_get` with either a valid `id` or a valid `google_resource_name` (and not both or neither)
- **THEN** it returns the full profile, aliases, `google_resource_name`, sorted tags, and all active timestamped notes newest first, and rejects calls providing both or neither argument

#### Scenario: Oversized search output is truncated safely
- **WHEN** `people_search` or `person_get` formats output exceeding 32768 bytes (including multi-byte UTF-8 characters)
- **THEN** the result is truncated on a valid UTF-8 rune boundary within 32768 bytes including `\n[truncated: N bytes omitted]` and `tool_calls` records status `truncated`

### Requirement: Deleting a person profile requires approval
The system MUST treat deleting an entire person profile (`person_delete`) as a critical action (`risk: critical`) that executes only after the owner approves the proposed deletion, with an approval preview naming the person's display name and tag/active-note counts.

#### Scenario: Delete proposed with preview
- **WHEN** the model calls `person_delete` for a person named `"Marc"` who has 2 tags, 3 active notes, and 1 soft-deleted note
- **THEN** no record is deleted, a pending action is created, and its approval preview names `"Marc"` alongside the 2 tags and 3 active notes

#### Scenario: Delete approved cascades tags and notes
- **WHEN** the owner approves the `person_delete` pending action
- **THEN** the person row and all associated `person_tags` and `person_notes` rows (active and soft-deleted) are hard-deleted once and the outcome is reported to the owner
