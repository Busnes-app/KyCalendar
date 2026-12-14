# Engineering principles

**Boundary discipline.** Validate, narrow types, and handle errors at system boundaries — CLI
args, config files, network and wire formats, external APIs. Inside the boundary, trust the
types: no redundant nil checks deep in call chains. Business logic lives in pure functions the
transport layer just calls. Do not re-export transport, storage, or framework types through a
public surface. Test: "is this data crossing a boundary right now?" If no, the validation is
redundant.

**Separate before serializing shared state.** When two concurrent actors might write the same
file, branch, key, or object, first eliminate the sharing — give each its own owned file or
key and merge at the read boundary. Two workers writing their own field into one `state.json`
is still shared mutation; `indexer-state.json` + `metrics-state.json` is not. Reach for a lock,
sequential phase, or single-writer actor only when one shared write target is a real invariant.
Treat "we need a lock" as a smell to check, not the default answer.

# DOX framework

- DOX is highly performant AGENTS.md hierarchy installed here
- Agent must follow DOX instructions across any edits

## Core Contract

- AGENTS.md files are binding work contracts for their subtrees
- Work products, source materials, instructions, records, assets, and durable docs must stay understandable from the nearest applicable AGENTS.md plus every parent AGENTS.md above it

## Read Before Editing

1. Read the root AGENTS.md
2. Identify every file or folder you expect to touch
3. Walk from the repository root to each target path
4. Read every AGENTS.md found along each route
5. If a parent AGENTS.md lists a child AGENTS.md whose scope contains the path, read that child and continue from there
6. Use the nearest AGENTS.md as the local contract and parent docs for repo-wide rules
7. If docs conflict, the closer doc controls local work details, but no child doc may weaken DOX

Do not rely on memory. Re-read the applicable DOX chain in the current session before editing.

## Update After Editing

- Keep this root file under 16 KB; put new detail in the child doc that owns it.

Every meaningful change requires a DOX pass before the task is done.

Update the closest owning AGENTS.md when a change affects:

- purpose, scope, ownership, or responsibilities
- durable structure, contracts, workflows, or operating rules
- required inputs, outputs, permissions, constraints, side effects, or artifacts
- user preferences about behavior, communication, process, organization, or quality
- AGENTS.md creation, deletion, move, rename, or index contents

Update parent docs when parent-level structure, ownership, workflow, or child index changes. Update child docs when parent changes alter local rules. Remove stale or contradictory text immediately. Small edits that do not change behavior or contracts may leave docs unchanged, but the DOX pass still must happen.

## Hierarchy

- Root AGENTS.md is the DOX rail: project-wide instructions, global preferences, durable workflow rules, and the top-level Child DOX Index
- Child AGENTS.md files own domain-specific instructions and their own Child DOX Index
- Each parent explains what its direct children cover and what stays owned by the parent
- The closer a doc is to the work, the more specific and practical it must be

## Child Doc Shape

- Create a child AGENTS.md when a folder becomes a durable boundary with its own purpose, rules, responsibilities, workflow, materials, or quality standards
- Work Guidance must reflect the current standards of the project or user instructions; if there are no specific standards or instructions yet, leave it empty
- Verification must reflect an existing check; if no verification framework exists yet, leave it empty and update it when one exists

Default section order:
- Purpose
- Ownership
- Local Contracts
- Work Guidance
- Verification
- Child DOX Index

## Style

- Keep docs concise, current, and operational
- Document stable contracts, not diary entries
- Put broad rules in parent docs and concrete details in child docs
- Prefer direct bullets with explicit names
- Do not duplicate rules across many files unless each scope needs a local version
- Delete stale notes instead of explaining history
- Trim obvious statements, repeated rules, misplaced detail, and warnings for risks that no longer exist

## Closeout

1. Re-check changed paths against the DOX chain
2. Update nearest owning docs and any affected parents or children
3. Refresh every affected Child DOX Index
4. Remove stale or contradictory text
5. Run existing verification when relevant
6. Report any docs intentionally left unchanged and why

## CI merge gate

- Merge gate `Go build, vet & tests (SQLite)` requires every application CI job in `.github/workflows/ci.yml` to succeed on pull requests and merge-queue candidates.


## KyCalendar

- Purpose: the suite calendar, a separate product serving personal and group calendars to the web UI and E2EE sync clients (Option 2: single strictly-E2EE binary everywhere; `v0.6.x` frozen as the legacy CalDAV line).

## Child DOX Index

- `docs/agents/kycalendar.md#kyrecovery-integration` — covers KyRecovery integration; read before editing the related project area.
- `docs/agents/kycalendar.md#sequence` — covers Sequence; read before editing the related project area.
- `docs/agents/kycalendar.md#invariants` — covers Invariants; read before editing the related project area.
- `docs/agents/kycalendar.md#per-product-status` — covers Per-product status; read before editing the related project area.
- `docs/agents/kycalendar.md#user-preferences` — covers User Preferences; read before editing the related project area.
- `docs/agents/kycalendar.md#child-dox-index` — covers Child DOX Index; read before editing the related project area.
- `docs/agents/kycalendar.md#kycalendar` — covers KyCalendar; read before editing the related project area.
- `docs/agents/kycalendar.md#server-contracts` — covers Server contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#operating-rules` — covers Operating rules; read before editing the related project area.
- `docs/agents/kycalendar.md#verification` — covers Verification; read before editing the related project area.
- `docs/agents/kycalendar.md#calendar,-scheduling-&-removed-legacy-surface-contracts` — covers Calendar, scheduling & removed legacy surface contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#plan-2-access-contracts` — covers Plan 2 access contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#plan-3-recurrence-and-event-api-contracts` — covers Plan 3 recurrence and event API contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#plan-3b-web-calendar-contracts` — covers Plan 3b web calendar contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#plan-4-backup-and-restore-contracts` — covers Plan 4 backup and restore contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#standalone-administration-contracts` — covers Standalone administration contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#ics-subscription-contracts` — covers ICS subscription contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#room-and-equipment-contracts` — covers Room and equipment contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#csv-import-contracts` — covers CSV import contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#booking-page-contracts` — covers Booking page contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#tasks-contracts` — covers Tasks contracts; read before editing the related project area.
- `docs/agents/kycalendar.md#installer-setup` — covers Installer setup; read before editing the related project area.
- `docs/agents/kycalendar.md#server-child-dox-index` — covers Server child DOX index; read before editing the related project area.
- `docs/agents/kycalendar.md#operator-documentation` — covers Operator documentation; read before editing the related project area.
- `docs/agents/kycalendar.md#readme-and-topic-guides` — covers README and topic guides; read before editing the related project area.
- `docs/agents/kycalendar.md#key-strength-and-tls-configuration` — covers Key strength and TLS configuration; read before editing the related project area.
- `docs/agents/kycalendar.md#release-notes` — covers Release notes; read before editing the related project area.
- `docs/AGENTS.md` and package child instructions — documentation and code-area contracts.

## Verification

Use the CI merge gate above; detailed repository checks remain in `docs/agents/kycalendar.md`.
