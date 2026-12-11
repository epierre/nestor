## MODIFIED Requirements

### Requirement: Safe text-only attachment extraction
The system SHALL keep raw attachment binaries on IMAP, SHALL extract text in pure Go for text, HTML, CSV, JSON, ICS, nested EML (max depth 2), and Office XML/ODT formats with zip-bomb guards using encoding-aware `BODYSTRUCTURE` size checks (`<= 38 MiB` wire hint, enforcing `<= 25 MiB` strictly on decoded binary bytes with encoding-aware IMAP `wireCap` bounds), SHALL extract text-layer PDFs (`<= 25 MiB` decoded) exclusively via `sandboxd`'s isolated `pdftotext` endpoint with `X-Request-Id` and `X-Caller` telemetry, SHALL record `content_sha256` and `text_truncated` on `email_attachments`, and SHALL record `empty` or `unsupported` for scanned PDFs and binary attachments with filenames indexed.

#### Scenario: Pure-Go extractors index text and Office/ICS/EML attachments without storing binaries
- **WHEN** `mail-indexer` syncs an email with `.txt`, `.html`, `.csv`, `.json`, `.ics`, nested `.eml`, `.docx`, `.xlsx`, `.pptx`, and `.odt` attachments
- **THEN** extracted sanitized plain text (capped at 256 KiB per attachment, with `text_truncated` set when clipped) and decoded-payload `content_sha256` are indexed in `email_attachments`, raw attachment bytes are not stored in PostgreSQL, and nested `.eml` recursion stops at depth 2

#### Scenario: Zip bombs, oversized files, malformed payloads, and unsupported binaries do not halt sync
- **WHEN** a message includes an Office zip bomb exceeding the entry-count or compression-ratio guard, a corrupted archive, an attachment larger than 25 MiB decoded, or a PNG image attachment
- **THEN** the attachment records `too_large`, `failed`, or `unsupported` with its `filename` still indexed, and `mail-indexer` continues syncing the remaining attachments and messages

#### Scenario: Text-layer PDF uses isolated sandboxd and retries when sandboxd is unavailable
- **WHEN** `mail-indexer` encounters a text-layer PDF attachment while `sandboxd` is temporarily unreachable, and `sandboxd` recovers on a later cycle
- **THEN** the attachment is first saved as `extraction_status = 'pending'` (with `filename` indexed) without failing message sync, and on the subsequent cycle `mail-indexer` extracts the PDF text via `sandboxd` `POST /extract-pdf` (sending `X-Request-Id` and `X-Caller: mail-indexer`) and updates `extraction_status = 'ok'`

#### Scenario: Scanned PDF with zero text records empty with filename indexed
- **WHEN** `sandboxd` returns exit code 0 and empty stdout text for a scanned image-only PDF named `scan_reçu_2026.pdf`
- **THEN** `email_attachments` stores `extraction_status = 'empty'` and `filename = 'scan_reçu_2026.pdf'` remains searchable via `search_tsv` and `pg_trgm`

#### Scenario: Near-25 MiB base64 PDF is extracted rather than prematurely rejected or truncated
- **WHEN** a message carries a `24.5 MiB` decoded PDF whose RFC 2045 base64 `BODYSTRUCTURE` size is `~33.5 MiB`
- **THEN** `ShouldFetch` permits fetching, `fetchPartOnClient` fetches the full base64 payload without mid-stream `wireCap` clipping, and `mail-indexer` records `content_sha256` and extracts its text via `sandboxd`

### Requirement: Multilingual FR/EN/DE local mail search tool
The system SHALL register a read-only (`risk: read`) `tools.UserScoped` `mail_search` tool enabled only for users with a decryptable `mail_imap_*` credential, supporting multi-language `queries` (`fr`, `en`, `de`, `simple`) and structured filters over local PostgreSQL `tsvector` (`unaccent` + dual stemming), `pg_trgm`, and `flags`, returning sanitized snippets with `uidvalidity` and per-attachment `part_id`, `size_bytes`, and attribution capped at 32 KiB as `[data]`.

#### Scenario: mail_search is user-scoped and hidden from unconfigured users
- **WHEN** user A has a configured `mail_imap_primary` credential and user B has no mail credentials
- **THEN** `mail_search.EnabledFor` returns `true` for user A and `false` for user B, and calling `mail_search` for user A never returns user B's indexed messages

#### Scenario: Multilingual FR/EN/DE search matches accents, German compounds, and attachments in one call
- **WHEN** user A's archive contains a French email mentioning `"électricité"`, an English email with a `.docx` attachment mentioning `"electricity invoice"`, and a German PDF attachment named `"Stromrechnung_2025.pdf"` containing `"Jahresabrechnung"`, and `mail_search` is called with `queries` covering `fr`, `en`, and `de` terms (e.g. `electricite`, `electricity`, `strom`, `rechnung`)
- **THEN** `mail_search` returns ranked matches across all three languages via `unaccent` and `pg_trgm`, includes `uidvalidity`, `part_id`, and `size_bytes`, attributes the attachment hits explicitly as `matched in attachment "<filename>"`, and caps the sanitized `[data]` output at 32 KiB on a UTF-8 rune boundary

#### Scenario: Filtering by custom IMAP keyword labels and structured filters
- **WHEN** `mail_search` is called with `labels: ["tax-2026"]`, `has_attachment: true`, and a date window `after` / `before`
- **THEN** only user A's indexed messages carrying all requested labels, matching the date window, and having attachments are returned
