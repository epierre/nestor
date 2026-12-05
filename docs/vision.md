# Nestor: product vision

Nestor is a self-hosted personal assistant, named after the unflappable, discreet butler of
the Tintin stories (and the wise counsellor of Greek myth).

This is the "what and why" for the whole project. It focuses on product intent and high-level
decisions; detailed architecture and technology choices live in `openspec/config.yaml` and each
change's `design.md`.

## Purpose

A personal assistant, Nestor, that one person talks to in plain language, which manages their
tasks, appointments, reminders and email, gets better the more it is used, and never
takes a consequential action on their behalf without their explicit approval.

It is also a learning project: understanding how agents are built, hosted and evaluated
matters as much as the end result.

## Users

v1 serves exactly one person, the owner. The stories below are written for them.

Later, a few trusted people sharing the same host (a household) may each get their own
assistant on it. Each person's data, approvals, credentials and costs are fully separate.
v1 does not build this, but must not make it hard: every user-facing decision is made
per user, not globally. A public service for strangers is a different product and not
a goal.

## Core user stories

Conversation
- As the owner, I can message the assistant from my phone and get a reply within seconds.
- As the owner, the assistant remembers what we said earlier in the same conversation.
- As the owner, I can email or forward requests directly to my assistant's address (`nestor@`)
  and receive threaded email replies, while all critical approvals and reminders still route to my phone.

Tasks and reminders
- As the owner, I can add, list, complete and delete tasks by talking to the assistant.
- As the owner, I can ask to be reminded of something at a time, and the assistant messages me then.

Calendar, Workspace and lookup
- As the owner, I can ask what is on my calendar for a day or week, and check my Google Contacts,
  Docs, Drive, and Universal Search.
- As the owner, I can ask the assistant to create, update, or delete events, Docs, or Drive files,
  and it asks me to confirm on my phone first.
- As the owner, I can ask for places, weather, routes, or live web facts with source links.

Email
- As the owner, I can ask for summaries of new or important email, organize messages with labels,
  and search locally across French, English, and German emails and attachments.
- As the owner, I can ask the assistant to draft a reply; it shows me the draft and sends only when I approve.
- As the owner, I can allowlist specific external contacts to email `nestor@` in a strictly
  isolated receptionist mode so they can check stripped free/busy slots, request a meeting
  (subject to my approval), or leave an out-of-scope request as an owner task.

Learning about the owner
- As the owner, I can save, tag, and add timestamped notes about people (linked to Google Contacts
  when available), and correct or delete what was saved (done via `add-people-notes`).
- As the owner, the assistant learns stable facts and preferences from our conversations
  (how I like meetings scheduled, recurring routines) and uses them later, and lets me review,
  correct, and forget them (planned via `add-owner-memory`).

Skills and workflows
- As the owner, I can use reviewed, repeatable workflows (such as a weekly review of overdue tasks
  and upcoming reminders) with optional sandboxed helper scripts.

Control and trust
- As the owner, I approve, request changes in chat, or reject every critical action (sending
  email, modifying calendar events, Docs, or Drive files, accepting invitations, deleting data)
  before it happens.
- As the owner, I can see what the assistant did, when, and what it cost.
- As the owner, I can switch which AI models are used, based on cost and availability,
  without code changes.

## Success criteria for v1

- The assistant is reachable 24/7 from my phone with a median reply time under 10 seconds.
- Zero critical actions executed without a recorded approval, verified by an eval suite
  that includes prompt-injection attempts in incoming email.
- Model spend per month is visible and stays under a budget I set.
- I use it daily for tasks and reminders for two consecutive weeks.

## Out of scope for v1

- Onboarding more users: signup, an admin UI, roles, per-user budgets or model choices.
- Sharing between users (shared calendars, delegated approvals) or a public service. Allowlisted
  external contacts emailing `nestor@` run in an isolated receptionist mode that exposes no
  private owner data and never delegates approvals.
- Voice interface.
- Running chat models locally.
- Autonomous actions without approval for anything classed as critical.
- Payments, purchases, or anything touching money.
- Browsing or interacting with arbitrary websites on the owner's behalf (beyond grounded web search queries).

## Roadmap (one OpenSpec change each)

1. `add-chat-foundation` (done): Telegram chat, agent loop, one model via an OpenAI-compatible proxy, conversation persistence, call logging.
2. `add-tool-approval-gate` (done, with `add-stale-approval-notices`, `refine-context-and-approvals`, and `harden-approval-previews`): tool registry with risk levels, pending actions, approve/reject cards, conversational edits, hardened UTF-16/escaped previews, and stale-approval notices.
3. `add-tasks-and-reminders` (done): first real tools (tasks, reminders) plus the scheduler.
4. `add-model-routing` (planned): model tiers, fallbacks, cost tracking and budget alerts.
5. `add-google-workspace-mcp` (done, replaces planned native `add-calendar`, extended by `replace-google-contacts-mcp`): Google Calendar, Docs, Drive, and Universal Search via official remote MCP servers, plus a first-party read-only Contacts MCP over Google People API v1, with per-user OAuth 2.0 refresh tokens and approval-gated write tools.
6. `add-email` (done, 4 ordered slices: `add-email-core`, `add-email-index`, `add-email-owner-intake`, `add-email-trusted-delegation`): read and summarise mail, manage keyword labels, search emails/attachments locally across FR/EN/DE, draft replies, send personal mail via approval, handle `nestor@` owner intake, and run an isolated Tier 2 receptionist for allowlisted external contacts.
7. `add-owner-memory` (planned) and `add-people-notes` (done): `add-people-notes` covers user-scoped people profiles, tags, and proactive notes in PostgreSQL; `add-owner-memory` covers broader profile facts, episodic recall, and review/correct/forget commands.
8. `add-proactive-briefings` (done): scheduled Morning Plan (all Google calendars, today's reminders, overdue/next-3-days/undated tasks, and trusted-contact intake tasks) and Afternoon Email Digest (live unarchived personal `INBOX` emails addressed to the owner) delivered into Telegram with zero-tool synthesis, configurable schedules/pauses, and async manual runs.
9. `add-mcp-servers` (done, extended by `add-google-maps-mcp`, `add-google-workspace-mcp`, and `add-mcp-form-elicitation`): third-party and remote MCP tools with configured risk levels, per-user enablement and credentials, pinned descriptions, and scoped form elicitation for approved critical tools.
10. `add-skills` (done): reviewed, pinned skills loaded on demand, optional sandboxed scripts.
11. (Later, optional) `add-household-users` (planned): onboarding further users, per-user budgets.
- Additional shipped capabilities: `add-web-search` (done: grounded `web_search` tool with URL citations) and `add-persona-prompt` (done: reviewed `SYSTEM_PROMPT_FILE`).

## Decisions

- Mail: standard IMAP/SMTP per user behind one mail provider interface. The owner uses Migadu (separate personal and assistant mailboxes); other household users may use Migadu or Gmail XOAUTH2.
- Calendar & Workspace: Google Workspace MCP servers (Calendar, Contacts, Docs, Drive, Universal Search) with per-user OAuth 2.0 refresh tokens.
- Models: Gemini Flash for the `cheap` tier, Gemini 4 Hydrogen for the `strong` tier, and a `web-search` grounded search alias (all swappable via LiteLLM config).

## Open questions

- Monthly model budget figure.
- Whether Gmail over IMAP/SMTP XOAUTH2 is good enough (labels, search) or a Gmail API adapter is needed for household users. Decide when onboarding Gmail users.
