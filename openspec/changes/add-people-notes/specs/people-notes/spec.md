# people-notes Specification

## Purpose

Lets Nestor store, tag, search, and update user-scoped profiles and timestamped notes about people in PostgreSQL—optionally linked to Google Contacts by `google_resource_name`—so knowledge about people accumulates safely on the host over time.

## ADDED Requirements

### Requirement: People records belong to one user
The system SHALL store every person profile, tag, and note with exactly one user ID, and every store operation and tool execution MUST act only on records belonging to the user in the request context, never distinguishing nonexistent IDs from another user's IDs.

#### Scenario: Another user's person or note ID is isolated
- **WHEN** user A calls `person_get`, `person_save`, `person_tag`, `person_add_note`, `person_delete_note`, or `person_delete` targeting a `person_id`, `note_id`, or `google_resource_name` owned by user B
- **THEN** the operation fails with a not-found error and user B's profile, tags, and notes remain unchanged

#### Scenario: Unscoped people store call is rejected
- **WHEN** any people store method on `postgres.Store` or `testutil.FakeStore` is called with a context carrying no user ID or carrying a different user ID than the method's `user` argument
- **THEN** it returns `identity.ErrNoUser` or `store.ErrUserMismatch` without executing any query or mutation

### Requirement: Storing and linking people profiles
The system SHALL provide a reversible (`risk: reversible`) `person_save` tool that creates or updates a person profile (display name, optional aliases, optional `google_resource_name`, optional tags, and optional initial/appended note) without approval, matching and enriching an existing record for that user when `id` is omitted and `google_resource_name` already exists, and rejecting invalid or conflicting Google resource names.

#### Scenario: Create a person with tags and initial note without approval
- **WHEN** the model calls `person_save` with `display_name: "Marc"`, `aliases: ["Marco"]`, `tags: ["College Friends", "Lyon"]`, and `note: "Drinks Barolo and lives in Croix-Rousse"`
- **THEN** `person_save` executes immediately without creating a pending action, persists the profile with normalized tags `college-friends` and `lyon` and the timestamped note, and returns the new person ID

#### Scenario: Upsert and link a person by Google resource name
- **WHEN** a person already exists for the user linked to `people/c123` and the model calls `person_save` without `id` and with `google_resource_name: "people/c123"`, `tags: ["climbing"]`, and `note: "Prefers morning coffees"`
- **THEN** the existing person record is updated with the added tag and appended note without creating a duplicate person row

#### Scenario: Invalid or conflicting Google resource name is rejected
- **WHEN** `person_save` is called with a malformed `google_resource_name` (such as `"people/../me"` or `"invalid/1"`) or with a `google_resource_name` already linked to a different person record of the same user
- **THEN** validation or store conflict enforcement rejects the call without creating or modifying any record

### Requirement: Tagging people without approval
The system SHALL provide a reversible (`risk: reversible`) `person_tag` tool to add and remove normalized tags on a user's person record and a read-only (`risk: read`) `people_list_tags` tool returning the user's distinct tags and person counts.

#### Scenario: Add, normalize, list, and remove tags
- **WHEN** the model calls `person_tag` adding `["  Wine Lover  ", "Lyon"]`, calls `people_list_tags`, and later calls `person_tag` removing `["lyon"]`
- **THEN** tags are stored normalized as `wine-lover` and `lyon`, `people_list_tags` reports their accurate per-user counts, and after removal `lyon` no longer appears on that person

#### Scenario: Blank or invalid tag is rejected
- **WHEN** `person_tag` or `person_save` receives a blank tag, a tag exceeding 64 runes, or a tag containing characters outside letters, digits, `-`, `_`, and `.` (such as `"!@#"` or `"-bad"`)
- **THEN** validation rejects the call and the person's tags remain unchanged

### Requirement: Accumulating and correcting notes without approval
The system SHALL provide reversible (`risk: reversible`) `person_add_note` and `person_delete_note` tools so Nestor can append multiple timestamped notes to a person over time and remove individual notes without approval.

#### Scenario: Append multiple timestamped notes and delete one by ID
- **WHEN** the model appends two notes to the same person via `person_add_note` and then calls `person_delete_note` with the first note's ID
- **THEN** both notes are persisted individually with IDs and timestamps prior to deletion, and after `person_delete_note` only the second note remains on the person profile

#### Scenario: Oversized or blank note is rejected
- **WHEN** `person_add_note` or `person_save` is called with a whitespace-only note or a note exceeding 1000 runes
- **THEN** validation rejects the call and no note is persisted

### Requirement: Searching and reading people knowledge
The system SHALL provide read-only (`risk: read`) `people_search` and `person_get` tools that query a user's people records by tag and/or case-insensitive text across display name, aliases, tags, and notes (or fetch a single record by `id` or `google_resource_name`), returning results as `[data]`-marked tool messages capped at 32768 bytes with UTF-8-safe truncation.

#### Scenario: Search people by tag, alias, or note text
- **WHEN** a user has saved multiple people with different aliases, tags, and notes (including notes containing literal `%` or `_`) and the model calls `people_search` filtering by `tag` and/or `query`
- **THEN** only matching records belonging to that user are returned as `[data]` tool messages, with SQL LIKE wildcards treated literally

#### Scenario: Get person by ID or Google resource name
- **WHEN** the model calls `person_get` with either a valid `id` or a valid `google_resource_name` (and not both or neither)
- **THEN** it returns the full profile, aliases, `google_resource_name`, sorted tags, and timestamped notes newest first, and rejects calls providing both or neither argument

#### Scenario: Oversized search output is truncated safely
- **WHEN** `people_search` or `person_get` formats output exceeding 32768 bytes (including multi-byte UTF-8 characters)
- **THEN** the result is truncated on a valid UTF-8 rune boundary with `\n[truncated: N bytes omitted]` and `tool_calls` records status `truncated`

### Requirement: Deleting a person profile requires approval
The system MUST treat deleting an entire person profile (`person_delete`) as a critical action (`risk: critical`) that executes only after the owner approves the proposed deletion, with an approval preview naming the person's display name and tag/note counts.

#### Scenario: Delete proposed with preview
- **WHEN** the model calls `person_delete` for a person named `"Marc"` who has 2 tags and 3 notes
- **THEN** no record is deleted, a pending action is created, and its approval preview names `"Marc"` alongside the 2 tags and 3 notes

#### Scenario: Delete approved cascades tags and notes
- **WHEN** the owner approves the `person_delete` pending action
- **THEN** the person row and all associated `person_tags` and `person_notes` rows are deleted once and the outcome is reported to the owner
