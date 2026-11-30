# Nestor: product vision

Nestor is a self-hosted personal assistant, named after the unflappable, discreet butler of
the Tintin stories (and the wise counsellor of Greek myth).

This is the "what and why" for the whole project. It deliberately contains no technology
choices (those live in `openspec/config.yaml` and each change's `design.md`).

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

Tasks and reminders
- As the owner, I can add, list, complete and delete tasks by talking to the assistant.
- As the owner, I can ask to be reminded of something at a time, and the assistant messages me then.

Calendar
- As the owner, I can ask what is on my calendar for a day or week.
- As the owner, I can ask the assistant to create or move an event, and it asks me to confirm first.

Email
- As the owner, I can ask for a summary of new or important email.
- As the owner, I can ask the assistant to draft a reply; it shows me the draft and sends only when I approve.

Learning about the owner
- As the owner, the assistant learns stable facts and preferences from our conversations
  (people I mention, how I like meetings scheduled) and uses them later.
- As the owner, I can see what the assistant has learned about me, correct it, and make it forget things.

Control and trust
- As the owner, I approve, request changes in chat, or reject every critical action (sending
  email, accepting invitations, deleting data) before it happens.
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
- Sharing between users (shared calendars, delegated approvals) or a public service.
- Voice interface.
- Running chat models locally.
- Autonomous actions without approval for anything classed as critical.
- Payments, purchases, or anything touching money.
- Browsing arbitrary websites on the owner's behalf.

## Roadmap (one OpenSpec change each, in order)

1. `add-chat-foundation` (done): Telegram chat, agent loop, one model via an OpenAI-compatible proxy, conversation persistence, call logging.
2. `add-tool-approval-gate` (done, with `add-stale-approval-notices` and `refine-context-and-approvals`): tool registry with risk levels, pending actions, approve/reject cards, conversational edits, and stale-approval notices.
3. `add-tasks-and-reminders` (done): first real tools (tasks, reminders) plus the scheduler.
4. `add-model-routing` (planned): model tiers, fallbacks, cost tracking and budget alerts.
5. `add-google-workspace-mcp` (replaces planned native `add-calendar`): Google Calendar, Contacts, Docs, Drive, and Universal Search via official remote MCP servers with per-user OAuth 2.0 refresh tokens and approval-gated write tools.
6. `add-email` (in progress, 4 ordered slices: `add-email-core`, `add-email-index`, `add-email-owner-intake`, `add-email-trusted-delegation`): read and summarise mail, manage keyword labels, search emails/attachments locally, draft replies, send personal mail via approval, and handle assistant-mailbox intake.
7. `add-owner-memory` (planned, alongside `add-people-notes`): profile facts, episodic recall, review/correct/forget commands (`add-people-notes` covers user-scoped people profiles, tags, and proactive notes in PostgreSQL).
8. `add-proactive-briefings` (planned): morning summary and important-mail alerts.
9. `add-mcp-servers` (done, extended by `add-google-maps-mcp` and `add-google-workspace-mcp`): third-party and remote MCP tools with configured risk levels, per-user enablement and credentials, pinned descriptions.
10. `add-skills` (done): reviewed, pinned skills loaded on demand, optional sandboxed scripts.
11. (Later, optional) `add-household-users` (planned): onboarding further users, per-user budgets.

Changes 9 and 10 depend only on change 2 and can be pulled earlier whenever useful.

## Decisions

- Mail: standard IMAP/SMTP per user behind one mail provider interface. The owner uses Migadu (separate personal and assistant mailboxes); other household users may use Migadu or Gmail XOAUTH2.
- Calendar: Google Calendar for all users.
- Models: Gemini Flash for the cheap tier, Gemini 4 Hydrogen for the strong tier (swappable via LiteLLM config).

## Open questions

- Monthly model budget figure.
- Whether Gmail over IMAP/SMTP XOAUTH2 is good enough (labels, search) or a Gmail API adapter is needed for household users. Decide when onboarding Gmail users.
