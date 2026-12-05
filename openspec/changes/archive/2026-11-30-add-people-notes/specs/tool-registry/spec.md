## MODIFIED Requirements

### Requirement: Tool declaration
The system SHALL expose to the model only tools registered in the tool registry, each with a name, description, argument schema and a risk level of read, reversible or critical defined in code; built-in task, reminder, `web_search` (`risk: read`), and people-notes (`people_search`, `person_get`, `people_list_tags` at `risk: read`; `person_save`, `person_add_note`, `person_delete_note`, `person_tag` at `risk: reversible`; `person_delete` at `risk: critical`) tools SHALL always be registered, while demo tools SHALL be registered only when `ENABLE_DEMO_TOOLS` is enabled.

#### Scenario: Tools offered to the model
- **WHEN** `ENABLE_DEMO_TOOLS` is enabled and a user sends a message
- **THEN** the model request lists the built-in task, reminder, `web_search`, and people-notes tools together with `current_time` and `notify_self` with their schemas, and no unregistered tools

#### Scenario: Built-in tools registered by default
- **WHEN** `ENABLE_DEMO_TOOLS` is disabled
- **THEN** the registry contains the built-in task, reminder, `web_search`, and people-notes tools (`task_add`, `task_list`, `task_complete`, `task_delete`, `reminder_add`, `reminder_list`, `reminder_cancel`, `web_search`, `people_search`, `person_get`, `people_list_tags`, `person_save`, `person_add_note`, `person_delete_note`, `person_tag`, `person_delete`) and neither `current_time` nor `notify_self`
