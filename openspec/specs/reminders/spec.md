# reminders Specification

## Purpose
Lets the owner ask to be reminded of something at a time, and delivers each reminder to the chat it
was asked in when it is due.

## Requirements

### Requirement: Reminders are delivered when due
The system SHALL send a reminder's text to the chat it was created in once it is due, and MUST NOT send a reminder that was cancelled or already delivered.

#### Scenario: Due reminder delivered
- **WHEN** a reminder "Call the dentist" becomes due
- **THEN** its text is sent to the chat it was created in, and it is marked delivered

#### Scenario: Delivery retried after a failed send
- **WHEN** sending a due reminder fails
- **THEN** the reminder remains undelivered and is sent on a later scheduler tick

### Requirement: Reminder times are read in the configured zone
The system SHALL read reminder times in the configured `TIMEZONE`, refuse times that are in the past or cannot be parsed, and show due times in that zone.

#### Scenario: Time read in the configured zone
- **WHEN** the model creates a reminder for "15:00" with `TIMEZONE` at its default, Europe/Zurich
- **THEN** the reminder is due at 15:00 in Europe/Zurich

#### Scenario: Past time refused
- **WHEN** the model creates a reminder for a time already past
- **THEN** no reminder is created and the model receives an error result

### Requirement: Cancelling a reminder requires approval
The system MUST treat cancelling a reminder as a critical action, carried out only after the owner approves it, and SHALL resolve only pending (undelivered and uncancelled) reminders owned by the requesting user when previewing or executing a cancellation.

#### Scenario: Cancel approved
- **WHEN** the owner approves cancelling a pending reminder
- **THEN** the reminder is cancelled and is never delivered

#### Scenario: Delivered or cancelled reminder treated as not found
- **WHEN** a reminder has already been delivered or cancelled and `reminder_cancel` previews or executes for its ID
- **THEN** the reminder is treated as not found (`no such reminder` in the preview and an error on execution) rather than shown as a pending reminder

### Requirement: Reminders are user-scoped in delivery
The scheduler MUST list active users from the identity directory rather than querying reminders across users, MUST fetch each active user's due reminders with that user in context, and MUST NOT deliver a reminder to a chat other than the one it was created in.

#### Scenario: Two users due at once
- **WHEN** two users each have a reminder due at the same tick
- **THEN** each reminder is delivered only to its creator's chat, and neither user receives the other's text

### Requirement: Reminders created during email turns deliver to Telegram DM
When `reminder_add` executes during an `'email'` channel turn, it SHALL record the owning user's Telegram DM chat ID resolved at the Telegram channel boundary so the scheduler delivers the reminder to Telegram when due.

#### Scenario: Reminder created in an email thread records owner Telegram DM chat and delivers in Telegram when due
- **WHEN** user A asks by email on `nestor@` to be reminded of an appointment at `15:00` and the due time arrives
- **THEN** `reminder_add` stores user A's Telegram DM `chat_id` without exposing the Telegram ID to the agent or model, and `reminders.Run` delivers the reminder in Telegram

### Requirement: Reminders created during app turns deliver to Telegram DM
When `reminder_add` executes during an `'app'` channel turn, it SHALL resolve the owning user's Telegram DM chat ID at the channel boundary so the scheduler delivers due reminders in Telegram, and SHALL return an error instructing the user to message the Telegram bot first when no Telegram DM chat is available.

#### Scenario: Reminder created in app conversation records owner Telegram DM chat and delivers in Telegram
- **WHEN** user A asks in an `'app'` conversation to be reminded at `15:00` and the due time arrives
- **THEN** `reminder_add` stores user A's Telegram DM `chat_id` without exposing the Telegram ID to the agent or model, and `reminders.Run` delivers the reminder in Telegram

#### Scenario: Reminder in app turn without linked Telegram DM instructs user to message bot first
- **WHEN** user A invokes `reminder_add` during an `'app'` conversation while no Telegram DM chat can be resolved for user A
- **THEN** `reminder_add` creates no reminder row and returns a tool error instructing user A to message the Telegram bot first
