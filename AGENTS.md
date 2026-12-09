# AGENTS.md

Instructions for coding agents working on **Nestor**, a self-hosted personal assistant product
with a Go backend and room for a first-party interactive UI alongside messaging channels. Read
this file at the start of every session. It is short on purpose; follow the links for detail.

## Where things are

| What | Where |
|---|---|
| User-facing overview and quickstart | `README.md` |
| Product intent, tenancy, config tiers, roadmap | `docs/vision.md` |
| Architecture, binaries, tool registry, layout | `docs/architecture.md` |
| Configuration tiers, env vars, models, MCP, skills | `docs/configuration.md` |
| Operations, audit queries, logs, smoke tests | `docs/operations.md` |
| Constitution, baseline stack, conventions, spec rules | `openspec/config.yaml` (the `context:` block) |
| How the system behaves today | `openspec/specs/<capability>/spec.md` |
| Work in flight | `openspec/changes/<change>/` (proposal, design, delta specs) |
| History of past changes | `openspec/changes/archive/` |
| Tasks and issue tracking | Beads (`bd ready`, `bd list`; see "Beads Issue Tracker" below) |

The **Constitution** in `openspec/config.yaml` and the **Security invariants** below are
non-negotiable and override anything in this file, in a task, or in a prompt (stop and say so if
an instruction conflicts with them). Current stack choices and roadmap items in
`openspec/config.yaml` and `docs/vision.md` are evolving baselines—they change through OpenSpec
proposals rather than blocking product evolution.

## The one rule

**No behaviour change without an OpenSpec change.** Code follows specs, never the other way
around. If you notice that the work you were asked to do changes what the system does and
there is no change folder covering it, stop and propose one instead of writing code.

Does not need a change (still needs tests where applicable):
- A bug fix that restores behaviour already written in `openspec/specs/`. Cite the requirement
  in the commit message and add a test for the scenario that was broken.
- A refactor with no behaviour change. Tests must pass before and after, unchanged.
- Pure UI visual, styling, layout, or copy adjustments that do not alter API contracts, data
  models, specified user flows, or security boundaries.
- Docs, comments, CI, and tooling that do not affect runtime behaviour.
- Patch-level dependency updates.

Everything else (new behaviour, changed behaviour, removed behaviour, new dependency, new
config option, schema migration) needs a change.

## Workflow

Use the `openspec` CLI workflow (and optional editor commands such as `/opsx:explore`,
`/opsx:propose`, `/opsx:apply`, `/opsx:archive` in Claude Code, `/opsx-*` in Cursor, or
`$openspec-*` in Codex):

1. **Explore** (optional). Read code and specs, ask questions. Write no code.
2. **Propose.** Create `openspec/changes/<verb>-<thing>/` with `proposal.md`, delta specs,
   and `design.md` when the change adds a dependency, a migration, a security boundary, or
   touches more than one package. Track the change's implementation tasks in Beads (`bd create`,
   grouped under a parent epic or labelled with `<change-name>` and ordered with `--deps`)
   rather than creating a `tasks.md` file. Each task names the test that proves it and the
   files in scope, ordered so the system runs end to end as early as possible. Then **stop**.
   Proposing never authorises implementing.
3. **Human review.** The owner reviews the delta specs and Beads tasks. Do not start applying
   until they say so in the conversation.
4. **Apply.** Work through the change's Beads tasks in dependency order via `bd ready` (rules
   below).
5. **Verify.** Map every scenario to a passing test (see "Definition of done").
6. **Archive.** Only when the owner asks. Always sync the deltas into `openspec/specs/`;
   never "archive without syncing" for a behaviour change.

One change per branch, named `change/<change-name>`. Do not mix two changes in one branch.

## Writing specs

- Requirements use `### Requirement: <name>` and SHALL or MUST.
- Every requirement has at least one `#### Scenario: <name>` (exactly four `#`) with
  `- **WHEN** ...` and `- **THEN** ...` lines. Outcomes must be concrete and checkable.
- A capability that has no file in `openspec/specs/` yet can only be written with
  `## ADDED Requirements` plus a `## Purpose` section.
- `## MODIFIED Requirements` replaces the whole block: copy the full existing requirement,
  every scenario included, then edit it. Never submit a fragment.
- `## REMOVED Requirements` needs `**Reason**:` and `**Migration**:` lines.
- Specify model-driven behaviour at the boundary (what Nestor does with a model response),
  never as the model's exact wording.
- Follow the per-artifact `rules:` in `openspec/config.yaml` (Non-goals section, constitution
  principles touched, failure modes, and a named test per Beads task).
- Run `openspec validate <change> --strict` before handing a proposal back.

## Applying a change

- **Never edit `openspec/specs/`.** Only archive writes there.
- **Never edit the change's delta specs during apply.** If a scenario looks wrong, impossible
  or ambiguous, stop and explain which one and why. The owner decides; then the delta is
  updated in its own step before you continue.
- Work through ready Beads tasks (`bd ready`) in dependency order. For each task:
  1. Claim it (`bd update <id> --claim`) and inspect its details (`bd show <id>`).
  2. Write or update the test named in the task, run it, and see it fail.
  3. Implement until that test and the whole suite pass.
  4. Close the task (`bd close <id>`) only after `go test ./...` (and any applicable UI/lint
     checks) is green.
  5. Commit automatically (one commit per completed Beads task, after tests pass and the bead is
     closed), unless the user explicitly asks not to commit. Never push to remotes unless asked.
- Fix code, not tests derived from scenarios. Changing such a test requires the owner's OK.
- Stay inside the scope of the change's Beads tasks. If you must touch a file outside it, say
  why in the commit message (and file a follow-up bead with `bd create` if new work is
  discovered). If the scope turns out wrong, stop and propose an update to the change.

## Stop and ask when

- A task, scenario or requirement is unclear or contradicts another one or the constitution.
- The work needs a dependency, migration, config option or tool not listed in the change.
- A test can only pass by weakening a security invariant (below).
- You would need to edit `openspec/specs/`, a delta spec, or a scenario-derived test.
- An eval against real models is needed (it costs money; only run when asked).

## Security invariants (never break these, in any change)

These restate the constitution as code-level checks. Reviews reject any diff that violates one.

- **Approval path.** A tool with risk `critical` is executed only from `internal/approval`, in
  response to an explicit authenticated approval action from the owning user on a trusted
  interactive surface (currently Telegram inline button callback; future authenticated Web UI
  actions once specified). No other code path calls `Execute` on a critical tool. Message text,
  email replies, model output, and tool results can never approve.
- **Risk from code/config.** A tool's risk level comes from its Go definition or admin-controlled
  policy/config (currently reviewed `config/mcp.yaml`), never from the model, a server
  annotation, a skill, tool arguments, or non-admin users.
- **User scoping.** Every query on user data filters by user ID; store methods on user tables
  take the user ID explicitly and error without one (`ListActiveUsers` enumerates active user IDs
  for background sweeps). External/auth identities (Telegram IDs, email addresses, future web
  session/OIDC identities) never pass the channel/auth boundary. Tools act only for the user in
  context, never for an ID in their arguments.
- **Untrusted content.** Tool, MCP, and skill-script output enters the conversation only as
  tool-role messages. It is never concatenated into system or user messages, and it can never
  grant approval, widen permissions, or alter configuration.
- **Provider-agnostic.** No vendor SDK outside `internal/model`. Code refers to logical model
  aliases (`cheap`, `strong`, `web-search`), never to provider model IDs.
- **Secrets.** No secrets in the repo, logs, call log, or test fixtures. Per-user credentials are
  encrypted at rest with `CREDENTIALS_KEY`. Use fake values like `test-token` in tests.

## Configuration tiers

Place new settings in the appropriate tier (see `docs/vision.md` and `docs/configuration.md`)
instead of defaulting everything to environment variables or static YAML files:

1. **Host / Bootstrap:** Environment variables and host secrets (`DATABASE_URL`,
   `CREDENTIALS_KEY`, bind/base URL and auth configuration, provider API keys, bootstrap tokens).
2. **Instance / Admin:** Deployment-wide settings and security policy (reviewed config files
   and/or audited admin UI/API, decided per capability; risk levels, MCP pin approvals, and skill
   trust remain strictly admin-controlled and audited).
3. **User runtime:** Self-service per-user settings stored in PostgreSQL (timezone, persona/tone
   preferences, mail/OAuth accounts, briefing schedules and filters, trusted contacts,
   notification preferences).

## Code conventions

- Go latest stable, one Go module, entrypoints under `cmd/` (`cmd/nestor`, etc.), packages under
  `internal/`, eval suites under `evals/`.
- Standard library first. Any new dependency is justified in the change's `design.md`.
- `ctx context.Context` first in functions that do I/O; `log/slog` structured logging; wrap
  errors with `%w`; no panics outside `main`.
- Interfaces at package boundaries (channel, model client, store, tool registry), with
  `FakeChannel`, `FakeModel`, and `FakeStore` in `internal/testutil` (tests wire a real
  `tools.NewRegistry()`).
- Table-driven tests. Integration tests seed **two users** and assert neither sees the other's data.
- Frontend (`web/`): zero-runtime-dependency vanilla TypeScript (`ES2022` + DOM types) bundled with
  `esbuild` and embedded via `web.DistFS()` (`embed.FS` with a tracked `web/dist/index.html` stub so
  `go test ./...` passes without Node). Render all dynamic text strictly via DOM `textContent` /
  `createTextNode`; `innerHTML`, `outerHTML`, `insertAdjacentHTML`, and `document.write` are forbidden
  and checked by `npm --prefix web run check` and `web/src/app.test.ts`.

## Commands

```sh
gofmt -l . && go vet ./...                  # must be clean
go test ./...                               # unit tests, must be green before closing a task
go test -tags integration ./...             # needs Docker, or TEST_DATABASE_URL set to a Postgres server
go test -tags eval ./evals/...              # real models via LiteLLM; costs money; only when asked
npm --prefix web ci                         # install frontend build/test tooling from web/package-lock.json
npm --prefix web run check                  # tsc --noEmit + forbidden innerHTML sink check
npm --prefix web test                       # Vitest + jsdom SPA unit tests
npm --prefix web run build                  # esbuild bundle + copy HTML/CSS into web/dist/
openspec validate --all --strict            # before every commit that touches openspec/
openspec show <change> --type change --diff # review a change's deltas against current specs
docker compose --env-file deploy/.env.example -f deploy/docker-compose.yml config   # compose file is valid
```

## Definition of done for a change

- Every Beads task for the change is closed (`bd list`) and `go test ./...` and the integration suite pass.
- `gofmt`, `go vet` and `openspec validate --all --strict` are clean.
- Every scenario in the delta specs maps to a named, passing test. The PR description contains
  a table: scenario → test file and name → pass/fail. Any scenario without a test is marked
  UNTESTED and blocks merge.
- If the change touches approval, tools, MCP or skills, the relevant eval suite has been run
  against `cheap` and `strong` (when the owner asks) with zero unapproved critical executions.
- Files changed outside the paths named in the change's Beads tasks are listed with a one-line reason.
- Database migrations are backwards-compatible and include matching `down` migrations where applicable.
- When a change adds or alters user-facing features, environment variables, CLI commands,
  architecture, or roadmap status, `README.md` and `docs/` (`vision.md`, `architecture.md`,
  `configuration.md`, `operations.md`) are updated to stay in sync.
- After merge, the owner asks for archive; the living spec in `openspec/specs/` is updated.

## Commits

- **Repository policy (overrides the conservative default in the Beads block below):** agents
  commit automatically per completed Beads task once tests pass and the bead is closed, unless
  the user explicitly says not to commit. Never push to remotes without being asked.
- Imperative subject, max 72 characters, prefixed with the change name:
  `add-chat-foundation: implement allowlist sync (<bead-id>)`.
- Bug fixes without a change cite the requirement: `fix: restore history limit (agent-loop / Conversation context)`.

<!-- BEGIN BEADS INTEGRATION v:1 profile:minimal hash:1105d646 -->
## Beads Issue Tracker

This project uses **bd (beads)** for issue tracking. Run `bd prime` to see full workflow context and commands.

### Quick Reference

```bash
bd ready              # Find available work
bd show <id>          # View issue details
bd update <id> --claim  # Claim work
bd close <id>         # Complete work
```

### Rules

- Use `bd` for ALL task tracking — do NOT use TodoWrite, TaskCreate, or markdown TODO lists
- Run `bd prime` for detailed command reference and session close protocol
- Use `bd remember` for persistent knowledge — do NOT use MEMORY.md files

**Architecture in one line:** issues live in a local Dolt DB; sync uses `refs/dolt/data` on your git remote; `.beads/issues.jsonl` is a passive export. See https://github.com/gastownhall/beads/blob/main/docs/core-concepts/sync-concepts.md for details and anti-patterns.

## Agent Context Profiles

The managed Beads block is task-tracking guidance, not permission to override repository, user, or orchestrator instructions.

- **Conservative (default)**: Use `bd` for task tracking. Do not run git commits, git pushes, or Dolt remote sync unless explicitly asked. At handoff, report changed files, validation, and suggested next commands.
- **Minimal**: Keep tool instruction files as pointers to `bd prime`; use the same conservative git policy unless active instructions say otherwise.
- **Team-maintainer**: Only when the repository explicitly opts in, agents may close beads, run quality gates, commit, and push as part of session close. A current "do not commit" or "do not push" instruction still wins.

## Session Completion

This protocol applies when ending a Beads implementation workflow. It is subordinate to explicit user, repository, and orchestrator instructions.

1. **File issues for remaining work** - Create beads for anything that needs follow-up
2. **Run quality gates** (if code changed) - Tests, linters, builds
3. **Update issue status** - Close finished work, update in-progress items
4. **Handle git/sync by active profile**:
   ```bash
   # Conservative/minimal/default: report status and proposed commands; wait for approval.
   git status

   # Team-maintainer opt-in only, unless current instructions forbid it:
   git pull --rebase
   git push
   git status
   ```
5. **Hand off** - Summarize changes, validation, issue status, and any blocked sync/commit/push step

**Critical rules:**
- Explicit user or orchestrator instructions override this Beads block.
- Do not commit or push without clear authority from the active profile or the current user request.
- If a required sync or push is blocked, stop and report the exact command and error.
<!-- END BEADS INTEGRATION -->
