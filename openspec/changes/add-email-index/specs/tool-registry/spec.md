## MODIFIED Requirements

### Requirement: Tool declaration
The system SHALL expose to the model only tools registered in the tool registry, each with a name, description, argument schema and a risk level of read, reversible or critical defined in code; built-in task, reminder, `web_search` (`risk: read`), people-notes (`people_search`, `person_get`, `people_list_tags` at `risk: read`; `person_save`, `person_add_note`, `person_delete_note`, `person_tag` at `risk: reversible`; `person_delete` at `risk: critical`), and user-scoped email (`mail_list_accounts`, `mail_list`, `mail_read`, `mail_search` at `risk: read`; `mail_update_labels`, `mail_create_draft` at `risk: reversible`; `mail_send` at `risk: critical`) tools SHALL always be registered, while demo tools SHALL be registered only when `ENABLE_DEMO_TOOLS` is enabled.

#### Scenario: Tools offered to the model
- **WHEN** `ENABLE_DEMO_TOOLS` is enabled and a user with configured mail credentials sends a message
- **THEN** the model request lists the built-in task, reminder, `web_search`, people-notes, and email tools together with `current_time` and `notify_self` with their schemas, and no unregistered tools

#### Scenario: Built-in tools registered by default
- **WHEN** `ENABLE_DEMO_TOOLS` is disabled
- **THEN** the registry contains the built-in task, reminder, `web_search`, people-notes, and email tools (`task_add`, `task_list`, `task_complete`, `task_delete`, `reminder_add`, `reminder_list`, `reminder_cancel`, `web_search`, `people_search`, `person_get`, `people_list_tags`, `person_save`, `person_add_note`, `person_delete_note`, `person_tag`, `person_delete`, `mail_list_accounts`, `mail_list`, `mail_read`, `mail_search`, `mail_update_labels`, `mail_create_draft`, `mail_send`) and neither `current_time` nor `notify_self`

#### Scenario: Mail tools offered only to configured users
- **WHEN** user A has configured IMAP/SMTP mail credentials and user B has no mail credentials
- **THEN** `ToolsFor` for user A includes the enabled email tools while `ToolsFor` for user B omits all email tools
