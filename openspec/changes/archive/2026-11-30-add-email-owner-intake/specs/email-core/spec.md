# email-core Delta Specification

## MODIFIED Requirements

### Requirement: Per-user mail accounts and split encrypted credentials
The system SHALL store mail account metadata (`personal` or `assistant` role, address, display name, IMAP/SMTP connection settings, local hourly/daily send caps, and `owner_addresses`) scoped by `user_id`, SHALL encrypt IMAP and SMTP secrets per user under `CREDENTIALS_KEY` using separate keys `mail_imap_<account>` and `mail_smtp_<account>`, and MUST enforce `store.RequireUser` on every mail store and credential operation.

#### Scenario: Two users' mail accounts and credentials stay isolated
- **WHEN** user A and user B each configure a mail account with the same account slug `"primary"`
- **THEN** each user's queries, updates, deletions, and send-log counts act solely on that user's rows, and `DeleteMailAccount` for user A deletes only user A's `mail_accounts` row, `mail_send_log` entries, and `mail_imap_primary` / `mail_smtp_primary` credentials without affecting user B

#### Scenario: Unscoped mail store call is rejected
- **WHEN** any mail store method on `postgres.Store` or `testutil.FakeStore` is called with a context carrying no user ID or carrying a different user ID than the method's `user` argument
- **THEN** it returns `identity.ErrNoUser` or `store.ErrUserMismatch` without executing any database query or mutation

#### Scenario: Split IMAP and SMTP secrets remain separated
- **WHEN** a user configures an IMAP identity credential under `mail_imap_primary` and a separate SMTP send credential under `mail_smtp_primary`
- **THEN** read, label, and draft operations decrypt only `mail_imap_primary`, and `mail_send` decrypts `mail_smtp_primary` only when executing an approved send

### Requirement: Mail CLI onboarding and connection testing
The system SHALL provide `nestor credentials mail` CLI subcommands (`upsert`, `set-secret`, `list`, `test`, `delete`) supporting `--owner-addresses` on `upsert` to record normalized allowlisted owner addresses for `assistant` intake, reading secrets strictly from stdin, never accepting secrets on command-line flags or echoing them in output or logs, and testing IMAP/SMTP connectivity without requiring `SYSTEM_PROMPT_FILE`.

#### Scenario: Setting and testing mail credentials via CLI without echoing secrets
- **WHEN** an administrator runs `nestor credentials mail upsert` and pipes a secret into `nestor credentials mail set-secret <user-id> primary --kind imap` with `SYSTEM_PROMPT_FILE` unset, followed by `nestor credentials mail test <user-id> primary`
- **THEN** the secret is stored encrypted in `user_credentials`, stdout/logs name only the user ID, account slug, and key name without echoing the secret, and `test` verifies IMAP login and `\Drafts` folder discovery without sending email

#### Scenario: Configuring and listing normalized owner intake addresses via CLI
- **WHEN** an administrator runs `nestor credentials mail upsert <user-id> nestor --role assistant --address nestor@example.com --owner-addresses "Alias@Example.com, owner@example.com"` and then `nestor credentials mail list <user-id>`
- **THEN** `mail_accounts.owner_addresses` stores normalized lowercased deduplicated addresses `["alias@example.com", "owner@example.com"]` scoped solely to that user and `list` displays them cleanly
