# Tenancy: single-tenant and multi-tenant (SaaS), KyCalendar design

Date: 2026-11-20. Status: implementation in progress. Step 6's startup requirements, D1 recording,
the staff bootstrap and cells are built (2026-11-24); hosted startup
stays refused at its last gate (`multiTenantStartup`, `internal/config/config.go`) until the
end-to-end run with KyIdentity, KyPost and KyMessages passes.
As-built audit against `origin/main` at `03ee886` (2026-11-23): schema and isolation (1–2), identity
and peers (3), lifecycle/quota/export/scheduling/groups/freshness (4a–g, 4j), restore erasure
reconciliation, staff routes (5), and 4i's handover/revocation are merged through `d44eca3`.
This phase adds 4h's shared-database report state and write admission. Remaining: 4i's
slug-collision decision (question 12), the 4h transport/worker and operator CLI integration,
content encryption after CE1, and hosted startup plus two-replica
and suite acceptance (6). KyIdentity's pool contract is now published in its tenancy spec at
`95305c4` ("POST /api/suite/storage"); ky-primitives `b1501fc` has no storage-report client yet.
Those dependencies do not block the local lifecycle work here.

Owner decisions (fixed, not reopened here):

1. One binary, both modes. Single-tenant (today's self-hosted) is unchanged on upgrade.
   Multi-tenant is a mode.
2. Organisations under one sign-in: one KyIdentity issuer for every customer. **Every paid
   account is an org** (owner decision 2026-11-23): Personal is an org of 1 member, Couple 2,
   Family up to 6, and Business N seats (small teams). Tokens carry an opaque `org_id`. KyCalendar is one shared
   install that separates data by org. Per-customer realms were rejected.
3. One org per account. There is no org switcher.
4. No administrators inside customer orgs. Only our staff are administrators. Customers are
   members. Single-tenant installs keep their own administrators.
5. **All four plans (Personal, Couple, Family, Business) run on the shared multi-tenant,
   multi-server install.** Only Enterprise gets a dedicated install, set up by hand, which is
   single-tenant; SQLite is fine there (owner decision 2026-11-23, superseding "businesses get
   their own install"). Plans, kinds and seat caps are KyIdentity's (T "Entitlements", and its
   2026-11-23 amendment adding a business org kind and seat caps); KyCalendar reads none of them
   (D13).
6. Stripe lives only in a separate billing service, built later.

Line references are to KyCalendar `origin/main` at `8f59677`, and to KyIdentity `origin/master` at
`7aa1cca` for its tenancy spec (`docs/superpowers/specs/2026-11-19-tenancy-design.md`, cited below
as **T**). "Unverified" marks a claim this spec did not check in code.

## Summary

| | Single-tenant (self-hosted, Enterprise) | Multi-tenant (hosted: Personal, Couple, Family, Business) |
|---|---|---|
| Mode | `KYCALENDAR_TENANCY=single` (default) | `KYCALENDAR_TENANCY=multi` |
| Database | SQLite or PostgreSQL, as today | PostgreSQL only (D2) |
| Sign-in | any provider an admin configures (`AGENTS.md:380`) | KyIdentity only, fixed by `KY_KYSIGNON_ISSUER` |
| Org of a row | the default org, one per install | the account's `org_id`, from KyIdentity |
| Administrators | local admins and `kycalendar.admin` holders | staff only: `kycalendar.admin` in the staff org (D7) |
| Groups and group calendars | local, SCIM and suite groups | suite groups only (D9) |
| Invitations and free/busy between members of one org | every account on the install, as today | internal, within the org (D5) |
| Invitations to people in another org | n/a | email (iTIP/iMIP through KyPost) only (D5) |
| Code paths | one: handlers get an org-bound store bound to the default org | the same code, bound to the caller's org |

## Decisions this spec makes

| # | Decision | Why |
|---|---|---|
| D1 | `KYCALENDAR_TENANCY=single` (default) or `multi`, recorded in `server_settings` at first start. A later start with the other value refuses to start. In multi-tenant mode `KYCALENDAR_STAFF_ORG_ID` (D7) gets the same treatment: recorded at first start, a later start with another value refuses to start, and setting it in single-tenant mode is a startup error. Both join the replica configuration fingerprint (`internal/config/replica.go:17`). | Install-time, as decided. A replica started in the wrong mode must not serve. Mirrors T D1. The staff org decides every admin grant and owns the break-glass accounts. If it changed on a restart, existing staff would silently lose admin, and the new org would have no seeded row. If it differed between replicas, they would make different admin decisions on one database. |
| D2 | **Multi-tenant requires PostgreSQL**, and a KyIdentity provider fixed by environment (`KY_KYSIGNON_ISSUER`, `internal/sso/settings.go:85-114`). The admin Sign-in save is refused in multi-tenant mode. `KY_SSO_AUTO_PROVISION=false` is a startup error in multi-tenant mode. **Multi-tenant also runs as several replicas across hosts** (owner decision, 2026-11-22): it requires the PostgreSQL replica configuration (`docs/RUNNING.md` "PostgreSQL and replicas": the start guards and the shared-settings fingerprint, `internal/config/replica.go`), and every limit that guards security or abuse lives in the database, so N replicas never allow N times a limit. | Auto-provisioning is what makes a skipped webhook create harmless (Directory webhook): the first sign-in creates the account. The hosted service runs PostgreSQL replicas anyway (`AGENTS.md:356`), as T D2 requires for KyIdentity. One issuer (owner decision 2) means the binding never changes, so the binding-change paths (`internal/api/signin.go:69-157`, reattach) are out of scope there. |
| D3 | Isolation is enforced in the application, through an org-bound store handle (`OrgStore`), as T D3 does. | Each migration names a SQL text per backend (`internal/store/migrations/migrations.go:13-18`). From version 20 on, the registry entries (`migrations.go:571-607`, versions 20–36) give both backends one text, with only column types swapped. The exception is version 32's task search index (`taskSearchSQLite` and `taskSearchPostgres`, `:603`). The table SQL itself lives in constants later in the file, which the Inventory cites. Single-tenant installs on SQLite run the same handlers. App-level scoping covers both. |
| D4 | Single-tenant installs get one **default org** (`00000000-0000-0000-0000-000000000001`, T's default-org ID). Every org-owned row carries it after the upgrade. Tokens there carry no `org_id` (T D4), and KyCalendar reads none. | One code path. With one org, every query returns what it returns today, which is the zero-change argument the upgrade test proves. |
| D5 | **In multi-tenant mode an address is internal only within the org it is looked up for.** `CalendarUser(ctx, org, email)` (`internal/store/scheduling.go`) finds an active everyday account with that email **in `org`**, and answers `ErrNotFound` for an account in any other org, exactly as for a stranger. Each caller passes the org of the account it acts for (L1–L9). In single-tenant mode `org` is the default org, so nothing changes. The caller's own address (`EmailOwner`, L2) is unchanged. | Owner decision 2026-11-23 (given in the KyCalendar thread): members of one org, on every plan, get internal scheduling (direct delivery, free/busy, the local out-of-office comment, meeting membership), and nothing crosses orgs. It replaces the 2026-11-21 rule "every address external, inside one org too", whose reason (an org wanting internal scheduling gets its own install) no longer holds now that Business runs here. That one lookup decides every internal path (Isolation, below), so scoping it by org scopes them all. KyIdentity keeps emails unique across the install (T D5), so an email names at most one account, and the org check only decides whether it counts. |
| D6 | KyCalendar keeps a local mirror of `/api/suite/orgs` (`orgs` table), polled about every 60 s by the elected worker. Every access check reads the user's org status from that mirror in the same query as the user. | T D6 and Downstream contract 5 and 6. Reading status with the user, as T's `active_principals` does, means a suspension takes effect at the next request on every replica. |
| D7 | In multi-tenant mode an account is an administrator only when the ID token carries `kycalendar.admin` (`internal/access/admin.go:9-12`) **and** its `org_id` equals the configured staff org (`KYCALENDAR_STAFF_ORG_ID`, required in multi). Every other account is an everyday member, whatever its roles. | Owner decision 4. T D8 already keeps admin roles and delegations in the staff org. This check is defence in depth: a staff mistake that assigns the app role in a customer org grants nothing here. |
| D8 | Local accounts in multi-tenant mode are staff-only bootstrap/CLI records. The 30 November SSO-first decision supersedes the staff password sign-in exception: all hosted web sign-in is KyIdentity. `create-user` and admin People writes are refused. | A customer account's org must come from a verified token, a signed webhook or a suite answer (Downstream contract 4). A local account has none of those, so it cannot be a customer. |
| D9 | In multi-tenant mode, local groups, SCIM, rooms and equipment, admin-made group calendars and reattach are off (404). Group calendars come only from KyIdentity suite groups. | Business features. They stay off for every plan on the shared install in v1, Business included (owner decision 2026-11-23), and stay in single-tenant Enterprise installs, as T "Per-org features" does for KyIdentity's business features (SCIM and HR provisioning off in multi-tenant v1). A Business org gets group calendars through suite groups; rooms and equipment wait until an org can have administrators (owner decision 4). It also leaves the only group names in use as `suite-group:<KyIdentity id>` (`internal/store/suite_groups.go:33`), which are already unique across orgs. So `groups.display_name UNIQUE` (`migrations.go:76`) and `resources_name` (`migrations.go:663`) need no per-org rewrite. |
| D10 | Every KyCalendar↔KyPost and KyCalendar↔KyMessages body gains `org_id` in multi-tenant mode. KyCalendar fills it from the account row. On receipt, KyCalendar resolves the account by `(sub, issuer)` as today and requires the body's `org_id` to equal the account's. A mismatch or an absent `org_id` answers exactly like an unknown user. | T "Suite directory", `/api/suite/peer`: the pair secret is per pair, not per org, so the org must travel in the signed body and be checked. A peer's `org_id` is a check, never a source: KyCalendar never assigns an org from a peer. |
| D11 | Org quotas come from `/api/suite/orgs` `quotas`, which is KyCalendar's `org_apps.quotas_json` row for that org in KyIdentity, set per org (T "Entitlements"). Keys: `max_bytes` (the org's total calendar storage), `max_bytes_per_user`, `booking_pages` (bool). An absent key falls back to today's install setting. Both byte keys are optional and combine, so a plan can be pooled (`max_bytes` only, for example Family), per person (`max_bytes_per_user` only), or both; KyCalendar needs no change for either (owner decision 2026-11-23 leaves Family's choice open). | Downstream contract 6. Today's caps are per owner and per install (`internal/config/config.go:296-307`). A shared install needs an org total between the two. |
| D12 | A `deleted` org is purged by the elected worker in short, resumable batches behind a fail-closed audit row (Lifecycle, Deleted). It is never one transaction, which would hold `calendar-total` and block every other org's writes. Its `orgs` mirror row stays as a tombstone, so a late token or peer message naming it is refused. | Downstream contract 5. T keeps the same tombstone rule for its own `orgs` rows. |
| D13 | **KyCalendar has no per-plan or per-kind rule.** It never reads an org's plan, kind (`person`, `household`, `business`) or seat cap. A Business org of N seats runs on exactly the rules a Personal org of 1 does; size changes only how many accounts and rows it has. Seats are enforced by KyIdentity when it adds a member (T "Entitlements"); KyCalendar never refuses an account for its org's size. | Owner decision 2026-11-23 puts every plan on one install. A rule keyed on a plan would drift from KyIdentity's plans and need a release for each plan change. Every rule written with households in mind is checked against a Business org of N seats below (Plans and org size). |
| D14 | **One storage pool per org, across apps, held by KyIdentity.** KyCalendar counts `orgUsed` (objects, pending outbox bodies, cancellation reservations and pending cancellation growth), reports it to `POST /api/suite/storage`, and stores the returned reserved-byte `ceiling_bytes` plus expiry in the shared `orgs` row. A growing write must fit both D11 and the last grant, checked inside its own `calendar-total` transaction. A shrink, delete or move adds no usage and always passes this pool check. The report sequence comes from the shared database. Expiry is the database time the report snapshot was prepared plus `ttl_seconds` (at most 900), never receipt time. A grant KyIdentity did not renew is still spent, up to its ceiling, until 24 hours after its report was sent (owner decision 2026-12-22); any answer replaces it at once. A stale sequence fences reporting until an operator advances it; no automatic jump to KyIdentity's sequence is allowed. | Authoritative contract: KyIdentity tenancy spec at `95305c4`, "POST /api/suite/storage" and "The check an app makes". This supersedes the earlier pool-minus-other-apps calculation: a grant reserves capacity, so another app cannot concurrently spend it. Plan sizes are KyIdentity's; KyCalendar reads no plan. Before the first report, D11 alone applies for 15 minutes from `pool_since` (migration/first mirror insert); a poll never resets that date. Once reporting begins, growth needs a grant, answered within the last 24 hours. Default/staff orgs and single-tenant installs have no pool check. Files linked from KyDrive count there, and metadata is outside `orgUsed`. Content-encryption accounting must be extended when sealed copies are written. |
| D15 | **Multi-tenant mode keeps no file on a disk volume** (owner decision 2026-11-23, `Busnes-app/ky-launch#4`: object storage only in multi-tenant mode, with no disk-volume fallback). Every byte of content is already a PostgreSQL row (D14 lists them), so `KY_DATA_DIR` holds only these, each handled here: **(1)** `encryption.key`: `KY_ENCRYPTION_KEY` is required, and the fallback to a file in `KY_DATA_DIR` (`internal/config/config.go:235-243`) is a startup error. **(2)** `initial-admin-password`: on an empty database `KY_ADMIN_PASSWORD` is required (`cmd/server/bootstrap.go:33`), and no password is generated into a file. **(3)** `recovery.pub`: rebuilt from the sealed record in the database at every start (`SyncRecoveryKey`, `internal/backup/recoverykey.go:207`), so it is a cache. **(4)** The backup scratch directory (`internal/backup/scratch.go`): emptied at the end of every run. **(5)** The backup's local copies (`KYCALENDAR_BACKUP_KEEP`). (3) to (5) arise only in a single-tenant install: a multi-tenant server makes no capsule at all (`backup.Refused`, since 2026-12-29), the hosting operator backs up the database and object storage, and a pairing, key or schedule already stored does nothing. Object storage holds the restore marks. Startup in multi-tenant mode refuses without the object storage settings. | A replica's disk can be lost with the host (D2: replicas across hosts), so state there either is rebuilt from the database or lives in object storage. Single-tenant installs keep their volume and every file on it, unchanged. |
| D16 | **Delete everything hands shared calendars over** (owner decision 2026-11-23: shared content passes to the longest-standing admin, then an editor, then any member). When `user.erased` deletes an account (`internal/api/tenant_directory.go:133`), each calendar it owns (`owner_kind = 'user'`) that a grant shares with another active account of the same org passes to one of them, in the same transaction as the deletion: the longest-standing account whose highest role on the calendar, across its groups' grants, is `manager` (earliest `users.created_at`, then ID), else the longest-standing `editor`, else the longest-standing `reader`. Only `owner_id` changes. The grants, objects, sync history and ETags stay, so every member's clients keep syncing with no change. Each handover is audited `calendar.owner_transferred` with the calendar and both account IDs. A calendar nobody else can read is deleted, as today. Group calendars already belong to their group and are untouched. Nothing other accounts wrote is deleted: copies of the erased person's invitations in other calendars, and their replies, stay. The handover never fails for the new owner's calendar cap (`KY_CALENDAR_MAX_CALENDARS_PER_USER`) or quota, since it moves bytes within one org and adds none. | Deleting a calendar other people use would delete their data with the leaver's. A manager already runs the calendar, so they get it first. With content encryption on (content encryption spec, E13), the new owner reads it through the key they already hold. A calendar whose key no other holder has yet keeps only its times. |
| D17 | **No automatic version pruning at launch** (owner decision 2026-11-23). KyCalendar keeps no object versions: a write replaces the object's one row. Its pruning jobs remove expired records, never a version of content: sync history past its window (`PruneChanges`, `internal/store/calendars.go:579`), task completion history (`PruneTasks`), delivered outbox rows, ended bookings and old audit rows. They stay as they are, and nothing in this spec adds a version or a pruning job. | The decision is suite-wide. For KyCalendar it confirms the current behaviour. |

## Inventory

Classes, as in T's appendix:

- **O** (org-owned): gets `org_id TEXT NOT NULL`.
- **D** (derived): scoped through the parent named, with no column of its own.
- **P** (platform): global.
- **Off**: a business feature, off in multi-tenant mode (D9). The table stays and holds no rows
  there.

All tables are created in `internal/store/migrations/migrations.go` (cited as `mig.go`). The
highest version is 36 (`mig.go:607`). Where two lines are given, they are SQLite then Postgres.
From version 20 on, one SQL text serves both, apart from column types and the task search index.

| Table | Created | Class | Reasoning |
|---|---|---|---|
| `schema_migrations` | `mig.go:968` / `:961` | P | Schema version |
| `users` | `mig.go:25` / `:106` | O | Root of every org's data. `username UNIQUE` (`mig.go:27`) stays global: in multi-tenant mode KyIdentity's username is the email and globally unique (T D5). Email is not unique here (`mig.go:46`), and KyIdentity keeps it globally unique (T D5). |
| `sessions` | `mig.go:49` / `:130` | D | `user_id` FK, cascade |
| `restored_sign_ins` | migration 74 | D | `user_id` FK, cascade. Browser sign-ins that a restore of KyIdentity ended, by token hash. Rows expire. |
| `mfa_challenges` | `mig.go:191` / `:199` | D | `user_id` FK |
| `device_pairings` | `mig.go:227` / `:240` | O | `user_id` has **no FK** (recreated in v5). The feature is removed (`AGENTS.md:300`). The org column lets the purge find any leftover rows without proving a join. |
| `groups` | `mig.go:74` / `:155` | O | `display_name UNIQUE` stays global (D9) |
| `group_members` | `mig.go:82` / `:163` | O | Joins two org-owned rows. A composite FK keeps both in one org. |
| `audit_records` | `mig.go:88` / `:169` | O | `user_id` has no FK. **Nullable** `org_id`: NULL is a platform row (restore, backup, staff platform actions), as T does for `audit_events`. |
| `server_settings` | `mig.go:99` / `:180` | P | Install-wide keys only. Every key in use is install-wide (`internal/store/sqlstore.go:1807-1949`). Future per-org settings go in a new table, never in prefixed keys. |
| `calendars` | `mig.go:257` / `:298` | O | `owner_id` has no FK (`mig.go:259-260`). For a user it names the user. For a group calendar it is the calendar's own ID (`AGENTS.md:334`). A trigger ties a personal calendar's `org_id` to its owner's. A group calendar takes the suite group's org at creation (Isolation). |
| `calendar_objects` | `mig.go:270` / `:311` | O | It has a `calendar_id` FK, but carries its own `org_id`, for the usage triggers alone. A calendar delete removes its objects by cascade (`internal/store/calendars.go:138`, `internal/store/sqlstore.go:449`). A delete trigger that looked up the parent calendar for the org could then find it already gone, and `org_usage` would drift upward. With the column, the trigger reads `OLD.org_id`. An insert trigger requires it to equal the calendar's `org_id`, and the immutability trigger keeps it. `invitation_sender`, `_attendee` and `_recipient` are user IDs with no FK (`mig.go:861-863`). In multi-tenant mode nothing is delivered internally (D5), so they never name another org's user. |
| `calendar_changes` | `mig.go:283` / `:324` | D | `calendar_id` FK |
| `calendar_meta` | `mig.go:292` / `:333` | P | One row, `sync_epoch` (`mig.go:296`) |
| `app_passwords` | `mig.go:343` / `:353` | D | `user_id` FK. Covers DAV and MCP tokens. |
| `calendar_grants` | `mig.go:368` / `:376` | O | Joins a calendar and a group, both org-owned. Composite FKs `(org_id, calendar_id)` and `(org_id, group_id)` make a cross-org grant impossible to write. |
| `calendar_usage` | `mig.go:877` | P | The single install-wide byte total (`CHECK (id = 1)`), kept by triggers (`mig.go:410-428`). It stays as the instance cap. |
| `mcp_events` | `mig.go:442` / `:449` | D | `token_id` and `calendar_id` FKs |
| `calendar_subscriptions` | `mig.go:460` / `:473` | D | `calendar_id` FK. The feed URL is sealed (`AGENTS.md:400`). |
| `scheduling_outbox` | `mig.go:500` / `:514` | O | `sender_id` has no FK, and a queued message must be found by org on suspension and purge. `dedupe_key UNIQUE` stays global: it is a hash over the sender ID (`internal/davbackend/scheduling.go:242-243`). |
| `sso_logouts` | `mig.go:536` / `:542` | P | A fence keyed by `binding + sid`. Rows expire. |
| `sso_subject_logouts` | `mig.go:552` / `:559` | P | A fence keyed by `(issuer, subject)`. KyIdentity subjects are opaque and global. The purge deletes the org's subjects' rows. |
| `sso_ended_subjects` | migration 66 | P | The directory's last word about a person without an account, keyed by `(issuer, subject)`. Its `org_id` is what the event named and may be unknown here, so it has no FK. The purge deletes the org's rows and those of its people, and an org deleted here gets no new one. A new account takes its row over, and another sign-in provider drops the rows of the one before. |
| `invitation_byte_budget` | `mig.go:864` | O | `sender_id` has no FK |
| `cancellation_reservations` | `mig.go:851` | D | `sender_id` FK and `calendar_objects` FK |
| `video_meetings` | `mig.go:759` | D | `user_id` FK, cascade |
| `meeting_guests` | `mig.go:744` | D | `meeting_id` FK |
| `booking_types` | `mig.go:697` | D | `user_id` FK. `slug UNIQUE` (`mig.go:700`) stays global: 32 random hex characters (`internal/api/booking.go:390-392`) on one public route. |
| `bookings` | `mig.go:717` | D | `type_id` and `user_id` FKs |
| `resources`, `resource_groups`, `resource_approvers`, `resource_bookings`, `resource_busy` | `mig.go:648-1061` | Off | Rooms and equipment are install-wide (`internal/store/resource_bookings.go:59-63`: audience `everyone` means every active member) |
| `kypost_out_of_office` | `mig.go:680` | D | `user_id` FK |
| `presence_pushes` | `mig.go:1027` | D | `user_id` FK |
| `suite_group_calendars` | `mig.go:637` | O | Joins a calendar and a group. A composite FK keeps both in one org, and the org must equal the suite group's org from `/api/suite/groups`. |
| `task_areas`, `task_views`, `task_goals`, `task_prefs`, `task_completions` | `mig.go:781-834` | D | `user_id` FK |
| `task_search` | `mig.go:841` (FTS5) / `:843` | D | Postgres has the `calendar_id` FK (`mig.go:844`). The SQLite FTS5 table has none (pruned at `internal/store/tasks.go:298`), but multi-tenant is Postgres only (D2). |
| `security_windows`, `spent_challenges`, `kypost_replay` | `mig.go:615-626` | P | Rate windows, CAPTCHA salts and the KyPost replay ledger. Keys hold user IDs or event IDs, never content, and expire. |

Tables this spec adds:

| Table | Class | Reasoning |
|---|---|---|
| `orgs` (`id`, `status`, `revision`, `enabled`, `quotas_json`, `seen_at`, `purged_at`) | P | The local mirror of `/api/suite/orgs` (D6), and the target of every `org_id`. Holds the default org in single-tenant mode. A deleted org stays as a tombstone (D12). |
| `org_usage` (`org_id`, `bytes`) | O | The org's stored object bytes for `max_bytes` (D11). It is kept by triggers on `calendar_objects`, beside `calendar_usage`'s, keyed by the object's own `org_id` (`NEW.org_id` / `OLD.org_id`) with no parent lookup. Queued outbox bytes and reservations are added at check time (Quotas). |

**Files and process state.** None of these are per user, and none change class in multi-tenant mode. In multi-tenant mode none of the files needs a volume (D15).

- On disk: the SQLite database, `encryption.key`, `initial-admin-password`, `recovery.pub`, the
  installer socket and the backup and snapshot directories (`internal/config/config.go:202-243`,
  `cmd/server/bootstrap.go:19`, `internal/backup/scratch.go:14-29`). All are P. Multi-tenant
  is Postgres, and `apply-setup` is already refused there (`AGENTS.md:359`).
- In memory: per-IP and per-account rate windows (`internal/api/windows.go:33-83`, shared through
  `security_windows` on Postgres), the per-sender invite count (`davbackend.InviteLimit`,
  `internal/davbackend/scheduling.go:36-43`, shared through `security_windows` on Postgres since
  the replica-limits PR), and caches keyed by user ID:
  suite apps (`internal/api/suite_apps.go:23`), suite people (`internal/api/suite_people.go:39-42`)
  and presence (`internal/api/presence.go:88-91`). Keys are user IDs, which are random and global
  (`usr_<24 hex>`, `internal/api/sso_handlers.go:79`), so no key can name two orgs.
- One KyPost link and one KyMessages link per install (`internal/kypost/link.go:29-41`,
  `internal/kymessages/kymessages.go:118-129`). They are P, and D10 carries the org.

## Isolation

### `org_id` on every row

One migration (37, the next free version) on both backends:

1. Create `orgs` and `org_usage`. The migration text is fixed and reads no environment. It inserts
   the default org (`active`, `enabled`) only when any org-owned table already holds rows, so
   PostgreSQL's foreign key finds the org for every existing row. That is an existing
   install, which is always single-tenant, since converting one to multi-tenant is out of scope
   (as in T). A fresh database gets no `orgs` row from the migration.

   `store.Open` then runs `ensureOrgs` (`internal/store/orgs.go`), right after the migrations and
   so before `cmd/server` creates the first admin (`AGENTS.md:475`). Its inserts are
   `ON CONFLICT DO NOTHING`, so it is idempotent and replicas starting together need no lock: it inserts the default org
   (single-tenant) or the staff org from `KYCALENDAR_STAFF_ORG_ID` (multi-tenant, `active`,
   `enabled`) if it is missing. So the staff org exists before bootstrap and `init-admin` insert the
   `admin` account into it (D8), and no poll is needed first. The staff org row comes from
   configuration: the mirror poll never changes it and the purge never touches it.

   The copy paths stay correct, because they run only the migrations on an empty target, which
   then holds no `orgs` row:
   - `SnapshotToSQLite` (the PostgreSQL backup member);
   - `migrate-postgres`, whose emptiness check allows only the rows migrations write themselves
     (`seeded`, `internal/store/migrate_postgres.go:16-17`).

   `orgs` and `org_usage` join `migrationTables` (`internal/store/snapshot.go:23-37`). The list is
   the copy order, and two places in it matter:
   - `orgs` goes **first**, before every O table, because the existence trigger refuses any row
     whose org is not yet in `orgs`. Today's list starts with `users` (`:24`), so `orgs` must be
     added ahead of it.
   - `org_usage` goes after `calendar_objects`, as `calendar_usage` does (`:20-22`): the target's
     usage rows are deleted before the copy, and the copied rows land last.

   **Who creates an `org_usage` row.** The usage triggers only `UPDATE`, as `calendar_usage`'s do
   (`mig.go:410-428`). They key on the object's own `org_id`, so a cascaded calendar delete
   decrements correctly. A test deletes a calendar holding objects, and a user with calendars, then
   proves `org_usage` equals the sum of the org's remaining objects. An org's row is inserted, with `bytes = 0`, by the application code in the
   same transaction that inserts its `orgs` row: `ensureOrgs`, and the mirror poll when it first sees
   an org. The migration backfill inserts one for the default org. A copy inserts `orgs` rows raw, so
   no `org_usage` row exists in the target while objects are copied. The triggers then match
   nothing, and the copied `org_usage` rows land last with exact totals, as for `calendar_usage`.
   The `max_bytes` check treats a missing `org_usage` row as an error and refuses the write (fail
   closed), so a bug can never turn into an unmetered org. A test inserts a new org through the poll,
   writes an object, and proves its `org_usage` grew by the object's size.

   PR 1 extends `TestMigrationTablesCoverTheSchema` (`internal/store/roundtrip_test.go:128`) to
   fail when an O table precedes `orgs` in the list.
2. Add `org_id`, defaulting to the default org, to every O table. Backfill `org_usage` from
   `calendar_objects`.
3. Add triggers on both backends, with the same names. One requires the org to exist in `orgs`.
   One refuses any change to `org_id`. For a personal calendar (`owner_kind = 'user'`), one requires
   the calendar's `org_id` to equal the owning user's.

   A group calendar has no owner row to compare. Its `owner_id` is its own ID, so it outlives the
   group (`AGENTS.md:334`). Its org is set once, at creation, from the suite group's org in the
   `/api/suite/groups?org_id=` answer that creates it (Suite answers). The composite FKs on
   `suite_group_calendars` and `calendar_grants` then tie it to groups of that same org.
4. Add the composite uniques `users(org_id, id)`, `groups(org_id, id)` and
   `calendars(org_id, id)`. Then add the composite FKs on `group_members`, `calendar_grants` and
   `suite_group_calendars`. On SQLite these are trigger checks, since `ALTER TABLE` cannot add
   constraints there.
5. `tenancy_mode` is recorded by `ensureOrgs`, not the migration. No migration writes a setting,
   and `server_settings.updated_at` has a different type on each backend. When no mode row exists,
   `ensureOrgs` records `single` if the default org exists: an upgraded install, whose migration
   made it. Otherwise it records the configured mode, with `KYCALENDAR_STAFF_ORG_ID` in
   multi-tenant mode. D1's mismatch check runs right after. Until PR 6 only `single` exists, and
   `KYCALENDAR_TENANCY` refuses any other value at startup. A multi-tenant install therefore starts
   on an empty database (T "Migration"), and its first start records `multi`. The copy paths stay as
   step 1 describes: a snapshot target's own rows are cleared before the copy, and the row is copied
   with `server_settings`.

The `org_id` default (the default org) stays on both backends. A multi-tenant install has no
default org row, so an insert that forgets `org_id` names a missing org and fails the existence
check instead of landing in an org. That is the protection T gets by dropping its default, and
keeping the default leaves single-tenant inserts that name no org unchanged.

`orgs.status` takes KyIdentity's values (`active`, `suspended`, `deletion_scheduled`, `deleted`)
plus one local value, `stale`: KyCalendar has no current answer for this org. Only `active`
serves. A customer org's row changes in exactly two ways:

- **A successful poll** writes KyIdentity's status, including back to `active` from `stale`.
- **`ResetAfterRestore`** sets every non-tombstone customer org to `stale` (Lifecycle,
  Restore). This is the only source of `stale`.

A listing is written in portions of about 200 orgs (`orgPortion`), each in one transaction with the
cursor behind it, and never split inside a revision. A poll that fails or is cut off keeps the
portions it wrote, every other row keeps its last answer, and the next poll goes on from the
cursor. **That answer serves for at most
24 hours** (`store.OrgFresh`, one limit for every suite app; owner decision 2026-12-22, it was 15
minutes; the pool allowance is spent as long, counted from its own last answered report, D14):
an org serves only while its `seen_at`, stamped and read by the database's clock, is that recent and
at most 5 minutes ahead (`orgMaxAhead`, for a clock that stepped back). Only a poll
that reaches the end of the listing (an empty answer, or a cursor at its last revision) stamps
every org's `seen_at`, with its last portion, so an incremental poll with nothing new keeps every
org fresh. Before that no org counts as confirmed, not even one already listed: it keeps the age it
had, and a new one is unknown. After a listing cut short at suitedir's page bound the poll keeps
listing until it reaches the end. The default and staff orgs come from configuration and never
age. A KyIdentity outage shorter than the bound leaves serving orgs serving; past it, every
customer org stops serving, as for a restore, until the next complete poll. Sessions are not
ended for staleness, so access returns with the poll. A change that stops an org serving refuses
its sessions when it is read (`403 org_not_active`), even if the org was stale already, and keeps
them for the resume. Only a deleted org's sessions end.

### `OrgStore`

`store.Org(id OrgID)` returns a handle that binds `org_id` in its queries. It holds the methods that
take a request-chosen ID of an O table (users, groups, memberships, grants, suite groups). Their
unscoped versions are removed, not kept beside them. Methods on D tables keyed by the caller's own
user ID stay on the store: another org's row cannot match the caller's user ID, so it answers as a
missing one, which `TestCrossOrgMatrix` proves route by route (as built in PRs 2a–2d). Requests get
their handle from middleware:

- `OrgID` is built only from an authenticated principal: a session's user, an app password's owner
  (DAV and MCP, `internal/api/dav_auth.go:302-325`), a KyPost-signed request's resolved account
  (`internal/api/itip_handlers.go:180-194`), a booking slug's host, or a staff selection on a
  staff route (Admin surface).
- Single-tenant binds the default org, so handlers have one path.
- **Pre-org lookups** stay on the unscoped store, because they find the principal that decides the
  org. They are an allowlist in code: session by token hash, app password by ID, user by SSO
  subject (`sqlstore.go:377-386`), user by username at local sign-in, booking type by slug, booking
  by confirm-token hash.
- **Platform workers** (outbox delivery, subscription refresh, meetings and presence outboxes, suite
  groups, pruning, backup) read across orgs through a `PlatformStore`, built in PR 4, where
  suspension first needs a worker to know a row's org. Every row it returns carries `org_id`, and
  each unit of work runs under that row's `OrgStore`. Until then a worker acts only on its row's own
  account: delivery is external in multi-tenant mode (the 2026-11-21 D5, as built in step 2(c)),
  and reaches accounts in the sender's org only from step 4f; a feed refresh writes into its
  subscriber's calendar, whose objects take that calendar's org.

  > **Built in PR 4b (2026-11-22), without a `PlatformStore`.** Each worker's due-row query
  > (`DueOutbox`, `DueSubscriptions`, `DueMeetings`, `DuePresence`) carries `orgServes`, the same
  > `EXISTS` on `orgs` the account reads, so a stopped org's rows are never picked, never fill a
  > batch, and stay pending until a resume. Every row a worker picks already belongs to one
  > account of a serving org, and its work acts only on that account, so no separate handle was
  > needed. Suite groups poll per org since build step 4g (2026-11-23): `SyncSuiteGroups` lists
  > each serving org's groups with `?org_id=` (`suitedir.OrgGroups`, ky-primitives #73) and
  > reconciles them into that org's `OrgStore` only.

### The install-wide lookups this changes

Each is a lookup today that is scoped by the install. In multi-tenant mode each is scoped by the
caller's org.

| # | Where | Today | Multi-tenant |
|---|---|---|---|
| L1 | `CalendarUser`, `internal/store/scheduling.go` | One active everyday account with that email anywhere | That account only when it is in the org passed in (D5) |
| L2 | `Address`, `internal/davbackend/scheduling.go:155-169` | The shared-email rule across the install | Unchanged, through `EmailOwner`. KyIdentity's global emails (T D5) make a cross-org twin impossible. `organizerEdits` uses it too: it only recognises an organizer's own object in a calendar both can edit, and another org's account holds no grant there (L10). |
| L3 | Internal delivery, `scheduling.go:283`, `:339-341` | A local recipient gets the message written into their calendar (`deliverToAttendee`, `:477`) | Only a recipient in the outbox row's org (the sender's, `scheduling_outbox.org_id`). Everyone else goes out through KyPost (`sendExternal`, `internal/davbackend/external.go:36-79`). |
| L4 | `Plan`, `scheduling.go:149`, `:204` | Marks attendees internal for the invite budget | Attendees in the organizer's org |
| L5 | CalDAV outbox free/busy, `internal/davbackend/surface.go:96-114` | Busy times of any account on the install (`2.0`), else `3.7` | Busy times of an account in the caller's org; `3.7` for everyone else, as for a stranger |
| L6 | `GET /api/freebusy`, `internal/api/freebusy.go:56-75` | Busy times of any account, else `unknown: true` | Busy times of an account in the caller's org; `unknown` for everyone else |
| L7 | Out-of-office comment, `internal/davbackend/out_of_office.go:104-107` | The local comment for any organizer on the install | The local comment for an organizer in the absent member's org, the remote one otherwise |
| L8 | Meeting membership, `internal/api/events.go:264-270` | The video link stays clickable for any organizer on the install | Clickable for an organizer in the caller's org, plain text otherwise |
| L9 | Group-calendar cancellation, `internal/api/calendars.go:320-345` | Cancels as any organizer on the install | Cancels as an organizer in the calendar's org; sends nothing otherwise |
| L10 | `SetGrant`, `internal/store/calendars.go:178-198` | Checks only that the group exists | `(org_id, id)`, plus the composite FK. A group ID from another org is `404`. |
| L11 | Suite group members, `internal/store/suite_groups.go:161-167` | Subjects in the issuer scope | Subjects in the scope **and** the suite group's org |
| L12 | Admin lists: `ListUsers`, `ListAuditRecords` (`sqlstore.go:1766`) | Whole install | Staff routes only, bound to the selected org (Admin surface) |

Paths that are already safe across orgs, because they key on the caller and never on a name:

- A CalDAV home other than the caller's is `403` before any lookup (`internal/api/dav.go:37-42`,
  `AGENTS.md:297`). A path naming a missing user and one naming another org's user give the same
  answer.
- A calendar the caller cannot read is `404` on every API and CalDAV route (`AGENTS.md:335`,
  `internal/access/role.go:43-62`). Personal calendars are owner-only, and group calendars need a
  grant through the caller's own groups.
- MCP tools see personal calendars only (`internal/api/mcp.go:203-230`).
- Booking types, task views, goals, areas and preferences are read by the caller's user ID.

### Tests

- `TestEveryTableIsClassified`: extends `TestMigrationTablesCoverTheSchema`
  (`internal/store/roundtrip_test.go:128`), which already fails on a table missing from
  `migrationTables` (`internal/store/snapshot.go:23-37`). Every table must be in exactly one of
  `orgOwned`, `derived` (with its parent FK), `platform` or `off`.
- `TestOrgOwnedTablesHaveOrgID`: a non-null `org_id`, the existence and immutability triggers and,
  on Postgres, the FK to `orgs`. The only nullable exception is `audit_records`.
- `TestEveryRouteIsInTheCrossOrgMatrix`: every registered route has a `TestCrossOrgMatrix` row or
  a stated reason no other org's ID reaches it (own rows only, addresses under D5, KyIdentity as the
  caller, a signed peer, public by slug or token, pre-auth, DAV, platform, staff admin, or off under
  D9). A new route fails until it has one of the two. It replaces a planned go/ast scan of store
  SQL for `org_id`: 239 store queries name no `org_id`, almost all keyed by the caller's own user
  ID, so that scan would have been a 239-entry allowlist (owner decision, 2026-11-21).
- **`TestCrossOrgMatrix`**, built on `internal/api/authz_matrix_test.go`. That file already fails
  when a registered route has no row (`TestEveryRouteIsInTheMatrix`, `:382-408`), and its world has
  one persona per role (`:28-39`, `newWorld` at `:90-207`). The cross-org version:
  - Builds orgs A and B, each with an owner, a group calendar with reader, editor and manager
    grants, a non-member, a deactivated member, DAV and MCP tokens and a booking type. It also
    builds the staff org with a staff admin.
  - Calls every row as each A persona with B's object IDs (calendar, event, task, group, booking
    type, view, goal), and every DAV operation on B's paths. Each answer must equal the answer
    for a random ID that exists nowhere: same status, same body code, same headers apart from
    `Date`. B's rows must be unchanged.
  - Writes an A event inviting B's member, then runs delivery. Expects nothing written in B, and
    one KyPost send.
  - Asks free/busy (API and outbox) as A for B's member and for a never-used address. Expects
    byte-identical answers.
  - Sends each KyPost and KyMessages inbound route with B's member and A's `org_id`, and with no
    `org_id`. Expects `404 no_user`, as for an unknown subject.
  - Runs on Postgres in the `postgres-tests` leg.

## Identity binding

### Sign-in (ID token)

Today a login looks up the account by `(sso_provider, sso_subject)`, then refuses a row bound to
another issuer (`internal/api/sso_handlers.go:69-110`). New accounts are created on first login
when `KY_SSO_AUTO_PROVISION` is on (default on, `internal/config/config.go:377`). Claims come from
`claimsFromIDToken` (`internal/sso/oauth.go:179-202`), which reads no `org_id` today.

In multi-tenant mode:

1. `claimsFromIDToken` also reads `org_id`. A token without it is refused: `403`, audited
   `auth.sso_refused reason=no_org`, and no row is created or changed.
2. The org must be in the `orgs` mirror, `active` and `enabled`. An org not yet mirrored triggers an
   immediate poll, and the callback waits up to 5 s for it. Polls are single-flight: a sign-in joins
   one already running instead of being refused for it. Each unknown org ID can trigger a poll at
   most once every 10 s. The ID comes from a verified token or signed webhook, so only KyIdentity
   can name one. Only if the org is still unknown or not active
   after that poll is the login refused `403 org_not_active`. A new customer's first sign-in right
   after signup therefore succeeds. KyIdentity would already have refused a
   suspended org (T "Suspension"). This check covers the poll window and a disabled app.
3. **New account:** created with `org_id` from the token, in the same transaction that inserts the
   user. `users.org_id` is immutable (trigger).
4. **Known `sub`, different `org_id`:** refused `403`, audited `auth.sso_refused reason=org_mismatch`
   with both org IDs, and nothing changes. T makes `users.org_id` immutable in KyIdentity, so this
   means a KyIdentity bug or a forged token. It never moves an account.
5. `kycalendar.admin` grants the admin role only under D7.

The org comes only from the verified ID token here. The session then carries the user, and the
user carries the org. No request header, path or form field ever names an org for a member.

### Directory webhook

> **Gap found while building PR 3 (2026-11-21).** KyIdentity no longer sends the payload below.
> Its lifecycle transport is the signed suite connector: `syncauth`-signed SCIM User bodies, which
> carry `org_id` in multi-tenant mode (KyIdentity `internal/sync/sync.go`, `SCIMUserResource`).
> KyCalendar receives them at `POST /api/installer/directory`, and a managed
> `/api/sso/kysignon/sync` delegates there. That receiver only updates accounts the installer
> assigned (`internal/store/installer_directory.go`). A self-signed-up customer's account is not
> assigned, so it would be refused and KyIdentity would retry it. Multi-tenant mode needs a
> receiver for any account of a mirrored org, with the rules below applied to the SCIM body.
> That is open question 10 and its own PR (3c).
>
> **Built in PR 3c.** In multi-tenant mode `/api/sso/kysignon/sync` goes to
> `handleTenantDirectory` (`internal/api/tenant_directory.go`): `syncauth` under the connector
> secret (`KY_KYSIGNON_HMAC_SECRET`) with a replay guard shared across replicas, the account
> resolved by `sub` on the bound issuer. What it does, where it differs from the rules below:
> - It never creates an account. Sign-in auto-provisions (D2), so a skipped create loses nothing,
>   and the mirror poll the create rule waits on comes with PR 4.
> - `user.deleted` keeps the data whatever the org: KyIdentity now sends `user.erased` for
>   Delete everything. Only `user.erased` naming the account's own org deletes the account; any other
>   one still removes the person's name, address, inbox and queued messages.
> - `user.mfa_reset` ends sessions and keeps the account active.
> - An update with `active: false` and `ky_reason: org_not_active` pauses the person: refused as in a
>   suspended org, nothing revoked, lifted by the next `active: true`. Any other reason, or none,
>   ends access. Their waiting mail, meeting rooms, presence and outside calendars stay as they are
>   until then. An activation lifts a pause only if it is not numbered below it and was signed in a
>   later second. One that is later by only one of the two answers 503: KyIdentity signs a current one
>   anew when it sends it again.
> - An `active: true` ends an administrator's sessions (`session_revoked`), also when it lifts a
>   pause: the body doesn't show app roles, so the role is proved again at the next sign-in.
> - An `active: true` also gives back an account that a removal here ended, under the same rule as for a
>   pause (since migration 62; at first no activation did, because events had no order yet). Calendars,
>   shares, groups, keys and booking pages were never deleted; old sign-ins, pairings and app passwords
>   stay ended. A removal older than the activation in force changes nothing. An erasure, whatever org it
>   names, and an end by anything else than this directory are never undone, and the org's own state
>   still decides whether anybody gets in.
> - An account of another binding counts as unknown. A removal or a pause of an unknown person is kept
>   (`sso_ended_subjects`, since migration 66), so that a first sign-in under way makes no account. A later
>   `active: true` that names the same org takes it back, by the rule for a pause; nothing takes back a
>   deletion or an erasure, for an account neither, and no order makes one late.
>   Every other event about an unknown person answers `204` and keeps nothing.

`/api/sso/kysignon/sync` (`internal/api/server.go:312`) verifies an HMAC-SHA256 of the raw body
(`internal/sso/kysignon.go:39-56`, `internal/crypto/crypto.go:87-97`), so a field T adds to the
body is authenticated. Today's payload has no org (`kysignon.go:28-36`).

In multi-tenant mode the payload must carry `org_id`. The rule for a missing or mismatched one depends on what the event would do (below).

`user.created` for an unknown `sub` follows the same org rule as sign-in:

- If the org is not mirrored yet, KyCalendar runs the same single-flight poll as sign-in, limited
  per org ID, and waits for it. A new customer's first members usually arrive inside the 60 s gap.
- If the org is mirrored, `active` and `enabled`, the account is created in that org.
- If it is still unknown, or not `active` or `enabled`, nothing is created, and the event is
  audited `sso.webhook_refused reason=org_unknown` or `reason=org_not_active`.

A skipped create loses nothing. Auto-provisioning is required in multi-tenant mode (D2), so the
person's first sign-in creates the account once the org serves (Sign-in, step 2). So the insert never reaches the existence trigger
with an unmirrored org.

For a known `sub` whose event has a missing or mismatched `org_id`, the rule follows back-channel
logout (below): **removal is always applied, additions never are.**

- `user.deactivated`, and a `user.updated` whose status is not active, end access exactly as today
  (`RevokeSSOUser`, `internal/store/sqlstore.go:1109-1142`). That covers sessions, app passwords
  (DAV and MCP), MFA challenges and pairings.
- `user.deleted` ends access in the same way but **does not delete the account**. Today it deletes
  the row and its calendars (`internal/sso/kysignon.go:117-130`), and a deletion on an
  unconfirmed org would be a destructive guess. The account stays deactivated with its data, and
  the org's purge or a correct `user.deleted` removes it later. Its username becomes `removed:` and
  its ID, which no person can have as a name, since the directory gives the name to the next person at once.
- Profile changes (name, email) are not applied.
- Each is audited `sso.webhook_org_mismatch` with both org IDs, or `reason=no_org`.

So a KyIdentity bug that drops the field can never leave a removed person signed in. The webhook
gives an existing account nothing but what it took from it itself (see "Built in PR 3c"). Every event answers `200`,
as an event for another binding's account does today (`internal/sso/kysignon.go:75-79`), so
KyIdentity does not retry it.

### Back-channel logout

`POST /api/sso/kysignon/backchannel-logout` (`server.go:313`, `internal/sso/backchannel.go:24-50`)
ends sessions by `sid` or by `sub` (`sso_handlers.go:387-392`). Before anything changes:

- In multi-tenant mode the token must carry `org_id`, and it must be the org of every local
  account the token names, by `sub` or by a live session's `sid`. Otherwise it is refused
  (`400`) and audited `auth.sso_org_mismatch`, and nothing changes. KyIdentity always sends the
  account's own org, so a refusal means a token from the wrong place, not a logout lost.
- The token must carry a `jti` and an `iat` neither in the future nor older than five minutes,
  both with a minute's leeway (as ky-primitives `oidcverify.VerifyLogout` requires).
- Its `jti` is spent once in `spent_challenges` (keyed by issuer and `jti`, hashed) until the
  token can no longer be accepted. A replay is refused and audited `auth.sso_logout_replayed`.
  KyIdentity sends a fresh token for each delivery attempt.
- `ky_reason` in the token says why. For `org_not_active` KyCalendar reads the org's status first, if it
  doesn't already know it as stopped, and answers `503` when it can't, before the `jti` is spent. If the
  org or the person is off here, it ends nothing. If both still look active, the person's own update is
  late or lost, and it expires the sessions. `sign_in_again` expires them too, instead of revoking them.
  With `ky_restored: true` beside it, the browsers signed in there keep their calendar key, until the
  login ends for any other reason.
  No reason, `access_revoked` or an unknown one ends them as above; the first two also tell the phone that
  somebody ended its sign-in on purpose.

### Suite answers

- `/api/suite/orgs` (D6) is the only source of org status, enablement and quotas.
  A customer org's answer serves for `store.OrgFresh` (24 hours) after the last complete
  poll. Past that, or after a restore until the first poll answers, its state is unknown:
  requests and sign-ins get `503 unavailable` and keep their sessions, and workers wait. An
  answer that stops the org refuses its sessions however old it is; one that says it is deleted ends
  them.
- `/api/suite/groups` requires `org_id` in multi-tenant mode (T "Suite directory").
  `SyncSuiteGroups` (`internal/api/suite_groups.go:23-64`) polls once per active, enabled org.
  Each group's calendar and local group take that org, and members must be accounts of that org
  (L11).
- `/api/suite/people?sub=` lists only the `sub` user's org (T). KyCalendar sends the caller's own
  subject (`internal/api/suite_people.go:27-34`, `internal/api/video_meetings.go:386-398`), so the
  people picker, meeting members, presence lookup and chat targets stay in the caller's org. A
  returned subject that maps to a local account of another org is dropped.

### SCIM and local accounts

- SCIM (`/scim/v2`, one static install token, `internal/scim/handler.go:56-84`) is off in
  multi-tenant mode (D9). The signed webhook carries lifecycle.
- Hosted web sign-in starts at KyIdentity. `/api/auth/login` and `/api/auth/change-password`
  are refused in multi-tenant mode, including for staff (D8, 30 November update).
  `create-user` refuses. `init-admin` and bootstrap
  create the account in the staff org.

## Calendar specifics

### CalDAV and other protocol endpoints

| Endpoint | Authenticates by | Org binding |
|---|---|---|
| `/dav/`, `/.well-known/caldav` (`server.go:459-460`) | HTTP Basic: username plus a `dav` app password `kc_<id>_<secret>`. Token ID first, then owner, then a username match (`dav_auth.go:193-249`, `:284-325`). | The token's owner, so the owner's org. A token never names an org. The home rule (`dav.go:37-42`) keeps the path to the caller's own tree. |
| `/mcp` (`server.go:345`) | Bearer MCP app password (`mcp.go:73-140`) | The token's owner's org |
| Web API | `ky_session` cookie, or the raw session token as a Bearer (`internal/auth/session.go:204-254`) | The session user's org |
| KyPost inbound (`/api/itip/*`, `/api/kypost/out-of-office`, `/api/tasks/flag`) | syncauth v1 under the pair secret (`itip_handlers.go:48-89`) | The resolved account's org, which must equal the body's `org_id` (D10) |
| Public booking (`/api/book/*`, `server.go:439-445`) | Slug, or a mailed confirm or manage token | The host's org (Public links) |

Every authenticated path also requires the account's org to be `active` and `enabled` in the
mirror, read in the same query as the account. That query is in `AuthenticateRequest`
(`session.go:230-241`) for sessions and in `appPasswordOwner` (`dav_auth.go:302-325`) for DAV and
MCP. A session in a stopped org answers `403 org_not_active` and is kept, so it works again after a
resume; one in a deleted org is deleted, as an inactive account's is.
DAV and MCP answer `403 org_not_active`. That answer needs a valid app password, so it reveals the
state only to the account's own holder, as T owner answer 4 does.

### Sharing, invitations and free/busy

- **Inside an org**, on every plan: group calendars through suite groups (D9) and grants (L10).
  Invitations between members are delivered directly into each other's calendars, and free/busy,
  the local out-of-office comment and meeting links work between them, as on a single-tenant
  install today (D5, L3–L9).
- **Across orgs**: only by email, deliberately. An attendee in another org is never a calendar
  user for the sender (D5), so `deliver` hands the message to KyPost (`scheduling.go:339-341`).
  KyPost mails it. If the address is a hosted KyPost mailbox, KyPost forwards it to
  `/api/itip/inbound` for the recipient's own account. A new invitation there is never written: it
  waits as `pending` until the recipient answers through `/api/itip/respond`
  (`internal/davbackend/external.go:103-163`, `AGENTS.md:310-311`). The answer goes back the same
  way. Nothing crosses the boundary without the recipient's own action.
  - Inbound needs `dkim_aligned` (`itip_handlers.go:203-207`). Whether KyPost marks mail between two
    hosted mailboxes as aligned is unverified (open question 6).
- **Free/busy** answers every address outside the caller's org like a stranger's (L5, L6), so
  it reveals nothing about another org's accounts, or whether an address is a customer.
- **Scheduling switch**: the device gate (real calendar apps over CalDAV) does not apply to hosted,
  which offers no CalDAV, so it is no reason to keep `KYCALENDAR_SCHEDULING=false` there (decided
  30 Dec 2026). It stays for self-hosted. With scheduling off, nothing is delivered internally or
  by mail, so nothing crosses orgs at all.

### Public and subscription links

- **Booking pages** (`/book/<32 hex>`). The slug is a 128-bit random value, globally unique
  (`mig.go:700`), so one public namespace is safe. In multi-tenant mode a page answers only while:
  - the platform switch `booking_pages_allowed` (`internal/api/booking.go:26`) is on;
  - the host's org is `active` and `enabled`, as on every other path, and its `booking_pages`
    quota is true (D11);
  - the existing conditions hold: scheduling on, KyPost linked, and an address of the host's own
    (`booking.go:43-74`).

  Otherwise the page is `404`, like an unknown slug. A confirmed booking is written as the host
  (`booking.go:718-739`). No booker is a calendar user (D5), so a booker gets mail, never an
  internal write.
- **ICS subscriptions** are fetches out to the internet, not published links
  (`internal/feed/feed.go`, SSRF guard `feed.RefusePrivate`, `internal/api/server.go:228`). The
  calendar is the subscriber's own. Nothing changes.
- **Outbound publishing**: KyCalendar serves no ICS feed of a calendar today. No route serves one
  (`server.go:294-464`). This spec adds none.
- `/agent/skills/kycalendar/SKILL.md` and `/healthz` carry no user or org data.

### Peer integrations

Wire formats: `internal/kypost/kypost.go:21-107` and `internal/kymessages/kymessages.go:63-107`,
`internal/kymessages/presence.go`. Contract: `docs/SUITE-INTEGRATIONS.md`. Every body names the user
by `sub` and `issuer` (`docs/SUITE-INTEGRATIONS.md:25-27`). None carries an org today.

| Message | Direction | Change in multi-tenant mode |
|---|---|---|
| `kycalendar.itip.send` (`SendRequest`, `kypost.go:45-51`): invitations and booking holds | out to KyPost | Adds `org_id`. KyPost must check it against its account for `(sub, issuer)`. |
| `kycalendar.task.state` (`kypost.go:103-107`) | out to KyPost | Adds `org_id` |
| `kypost.itip.inbound`, `kypost.itip.respond`, `kypost.ooo.set`, `kypost.task.flag` (`kypost.go:55-100`) | in from KyPost | Requires `org_id` equal to the resolved account's (D10). Otherwise `404 no_user`, the unknown-user answer (`itip_handlers.go:48-89`). |
| `kycalendar.meeting.put`, `.close` (`kymessages.go:66-73`, `:186-189`) | out to KyMessages | Adds `org_id`. `member_subs` come from `/api/suite/people` for the organizer's subject, so they are the organizer's org. KyMessages must refuse a member sub outside the body's org. |
| `kycalendar.chat.open` (`kymessages.go:104-107`) | out to KyMessages | Adds `org_id`. The target is resolved in the caller's org. |
| `kycalendar.presence.busy`, `.me`, `.lookup` (`internal/kymessages/presence.go:12-14`) | out to KyMessages | Adds `org_id`. KyMessages must answer a lookup only for subjects in that org. |
| KyDrive picker (`docs/SUITE-INTEGRATIONS.md:270-300`) | browser only | No server payload. KyDrive's org link decides who can open the file. |

The pair secret stays per pair (T `/api/suite/peer`). A peer that holds it can speak for any
account of any org. That is accepted because every peer is platform-run (Residual risks). The
replay ledger (`kypost_replay`, keyed by event ID) stays global: event IDs are unique per sender,
not per org.

## Admin surface (multi-tenant)

Administrators are staff (D7, D8). `access.Resolve` already gives administrators `None` on every
calendar (`internal/access/role.go:44-46`), and DAV, MCP and app passwords refuse them
(`AGENTS.md:301`). **Staff never read calendar content**, which matches T ("staff … cannot read app
content").
Content encryption at rest (`2026-11-22-content-encryption-design.md`) makes this cryptographic for
every calendar that has a key: the server holds no key to its content between requests. The
exceptions, which the database and the deployment key still open:
- accounts that have never run setup, and every calendar they share (its E12);
- a group calendar until its last member runs setup (its E12);
- from a database or backup copy made during an account's 14-day transition, the content that
  account and the calendars it shares held before the transition ended. The rotation that ends
  the transition keeps everything written later out of reach (its E11);
- an outgoing scheduling message waiting up to 24 hours (its E14);
- a booking hold's name and note, for up to 15 minutes.

| Route (`internal/api/server.go`) | Multi-tenant |
|---|---|
| `GET /api/admin/users` (`:360`) | Read-only, and needs `?org=<id>` (`400 org_required` without it). It lists that org's accounts: status, role, last sign-in and usage. The org is the one request-chosen org, reachable only after `requireAdmin` (`:520-532`) and D7 have passed. It writes a `staff.read` audit row (see below). |
| `POST`/`PATCH /api/admin/users…`, `role`, `disable`, `enable`, `reset-password`, `reattach` (`:361-367`) | `404` for every account (D8). Customer lifecycle is KyIdentity's (T member endpoints). Legacy staff local records are managed on the host, but cannot sign in by password. |
| `/api/admin/groups*`, `/api/admin/calendars*` (`:350-359`) | `404` (D9) |
| `/api/admin/resources*` (`:425-427`) | `404` (D9) |
| `GET /api/admin/scim` (`:369`) | Shows SCIM off |
| `GET /api/admin/signin` (`:370`) | Read-only. `PUT` and `POST /test` (`:371-372`) are refused (D2). |
| `GET /api/admin/audit` (`:368`) | Platform rows by default. `?org=<id>` reads one org's rows and writes a `staff.read` row. |
| `GET /api/admin/kypost`, `/kymessages` (`:373-374`), `/api/admin/booking` (`:432-433`), backups (`:319-326`), theme and rate-limit networks (`:330-332`) | Platform settings, unchanged, admin and step-up as today |
| New `GET /api/admin/orgs` | Read-only: the mirror (status, revision, enabled, quotas, usage, last poll). Staff need it to answer a customer about a quota. |

`staff.read` rows are **platform** rows (`org_id` NULL), with the target org's ID and the route in
`details`. So they survive the org's purge, which deletes only the org's own audit rows. The record
of which staff read a deleted customer's directory then outlives the customer, and ages out with the
rest of the audit log (365 days, `AGENTS.md:303`). The org ID is opaque, so the row holds no
customer data.

Single-tenant keeps every route as it is today.

> **Built in PR 5 (2026-11-23).** `internal/api/admin_tenancy.go`:
> - **Off routes:** `singleTenantOnly` answers a plain `404`, the same for every caller and before
>   any sign-in check. It covers the D9 routes (including the member `/api/resources*` and
>   `/scim/v2`) and the D8 account writes.
> - **Sign-in:** `signInFixedInMulti` answers `403 sign_in_fixed`.
> - **Staff reads:** `staffOrg` checks `?org=` and writes the `staff.read` platform row
>   (`AuditStore.LogPlatformAudit`) before anything is read, then `GET /api/admin/users` filters
>   by it (`UserFilter.Org`) and adds each account's stored bytes (`Users().StoredBytes`).
>   `GET /api/admin/audit` reads `ListOrgAuditRecords`: platform rows by default, or one org's
>   rows.
> - **Org mirror:** `GET /api/admin/orgs` (multi-tenant only) lists the mirror with each org's
>   stored bytes.
> - **Not changed here:** the web admin pages, which in multi-tenant mode still link to the off
>   routes. They are step 6's.

## Plans and org size

Owner decision 2026-11-23 puts Personal (1 member), Couple (2), Family (up to 6) and Business (N
seats) on this one install. Every rule above was first written with people and households in mind.
Checked against a Business org of N seats:

| Rule | Holds for N seats? | Why |
|---|---|---|
| No administrators inside customer orgs (owner decision 4, D7, D8) | Yes, unchanged | A Business org's members are everyday members in KyCalendar. Membership, seats and suite groups are managed in KyIdentity. If KyIdentity's 2026-11-23 amendment gives a Business org its own administrators, they act in KyIdentity; KyCalendar grants them no admin power until a later spec says so. Staff keep the per-org admin surface (Admin surface). |
| Group calendars only from suite groups (D9) | Yes, but now needed | A team shares calendars through KyIdentity suite groups. Today the suite-group poll is single-tenant (Isolation, 4b note), so a Business org has no group calendars until it polls per org (build step 4g, open question 2). |
| Rooms, equipment, local groups, SCIM off (D9) | Yes, by decision | Off for every plan in v1 (owner decision 2026-11-23). |
| Scheduling between members (D5) | Yes | Internal within the org on every plan. A Business org of N members works like a single-tenant install of N users today. |
| Invite limits (1,000 new invitees per sender per hour, `invitation_budget.go:11`) | Yes | Per sender, not per org, so a bigger org gets no smaller share. Internal attendees in the org do not count as new invitees (L4). |
| Storage pool (D14) | Yes | One pool per org across apps, sized by KyIdentity from the plan (Business: 30 GB per seat). KyCalendar counts and reports the org's bytes and checks the allowance, whatever the org's size. |
| Quotas (D11) | Yes | Set per org by KyIdentity from `org_apps.quotas_json`; a Business plan scales `max_bytes` with seats there, not here. |
| Seats (D13) | Yes | KyIdentity's. KyCalendar never counts them. |
| Purge (D12) | Yes | Batched and resumable whatever the org's size. |
| `export-org` (Lifecycle) | Yes | One `.ics` per calendar, grouped by member, for any number of members. |
| Peer bodies (D10) | Yes | One `org_id` per body, whatever the org's size. |
| One writer for every org's writes (Residual risks) | Worse | Business orgs write more; capacity is open question 4. |

## Lifecycle

The mirror poll (D6) drives every transition. It runs on the elected worker beside the other
60-second jobs (`AGENTS.md:476`). Status is read with the account on every request, so a change
reaches every replica at the next request.

**Suspended or `deletion_scheduled`** (stop serving, keep data):

- The org's sessions are refused `403 org_not_active` and kept, so a resume brings them back. Only a
  tombstone deletes them.
- Queued outbox messages are not changed. They stay `pending`, and delivery skips any row whose
  org is not `active`. So their bytes keep counting toward `max_bytes` (Quotas), and a resume adds
  nothing that was not already admitted.
- Sign-in, web, DAV and MCP refuse (Calendar specifics). App passwords are kept, so a resume brings
  back DAV clients without new setup.
- KyPost inbound for the org's accounts answers `404 no_user`. KyPost keeps the mail.
- Booking pages of the org's hosts are `404`.
- Workers skip the org: subscription refresh, meeting and presence outboxes, suite groups and
  outbox delivery. A skipped message is still abandoned 24 hours after it was built
  (`internal/davbackend/scheduling.go:131,266`), so a long suspension drops pending invitations.
  This is accepted: a sender in a suspended org cannot follow up anyway.
- Nothing is deleted.

**Resumed:** delivery picks the org's pending messages up again. Sessions do not come back, as in T.

**Deleted** (purge). Every object write in every org takes the `calendar-total` lock
(`internal/store/calendars.go:322,483`), so one transaction for a large org would block writes in
all the others, past the 14 s request deadline (`AGENTS.md:356`). The purge therefore runs in short
batches, on the elected worker:

1. Write the platform audit row `platform.org_purge_started` (org ID, no content). If it cannot be
   written, nothing is deleted (fail closed), as in T. The org is already refused everywhere, since
   its status is `deleted`, so nothing new is written into it while the purge runs.
2. Delete objects in batches under `calendar-total`: at most 500 objects or 4 MiB per transaction,
   whichever comes first. Each object's cascades go with it (changes, reservations, MCP and
   meeting rows), and the usage triggers adjust `calendar_usage` and `org_usage` in the same
   transaction. The batch bounds rows and bytes, not owners. A group calendar's objects are
   charged to many writers (`internal/store/invitation_charges.go:20-26`), so one calendar can hold
   far more than one user's quota. When a calendar is empty, a small transaction deletes it with
   its grants and subscription. Other orgs' writes wait for at most one batch. The 500 and 4 MiB
   are starting values, measured in PR 4.
3. One final transaction:
   - delete the org's `sso_ended_subjects` rows, and those of its people under any org;
   - delete `sso_subject_logouts` rows whose `subject` is one of the org's users'
     `sso_subject`, before the users (the table is P with no `org_id`, so the users rows are its only
     map to the org);
   - delete the org's groups and users (sessions, app passwords, bookings, tasks, meetings,
     out-of-office and presence cascade);
   - delete its rows in the O tables without FKs: `scheduling_outbox`, `invitation_byte_budget`,
     `device_pairings` and the org's own `audit_records`;
   - delete `org_usage`;
   - set `orgs.purged_at`, and write `platform.org_deleted` with the row count per table and no
     content.

The purge is idempotent. A crash between batches leaves `purged_at` unset, and the next worker run
continues from the calendars that are left. The batch size and the purge's total time are measured
in PR 4 (open question 4).

> **Built in PR 4c (2026-11-22).** `internal/store/org_purge.go`, run by the `org-purge` worker job
> every 60 s and by `kycalendar purge-org`. The final transaction deletes `groups`, `users`,
> `scheduling_outbox`, `invitation_byte_budget`, `device_pairings` and `audit_records`; every other
> org row cascades from them or from the calendars deleted before, which
> `TestPurgeLeavesNothingOfTheOrg` proves against a row in every table. Logout fences are matched
> on `(issuer, subject)`, not the subject alone, so another binding's fence for the same subject
> stays. The phones of an org KyIdentity itself reported `deleted` hear 401 `account_revoked` once
> the purge has committed its `platform.org_purge_started` row, and for 100 days after the purge;
> between that report and the row 503, so that an app keeps its token and asks again; after a purge by
> an operator `session_revoked`, on which an app keeps its copy. The job begins a purge only after
> KyIdentity has said `deleted` once more; if it doesn't (restored to before the deletion, or away),
> nothing is deleted and the job asks again on its next run. `purge-org` asks the same for an org
> KyIdentity has reported deleted, and refuses without that answer; an org it has not reported is
> staff's own decision and is purged without asking. A report that arrives while such a purge runs
> counts up to the final transaction, which raises the org's mark under its row lock; after it, no row
> says whose phones they were, so they stay signed out and keep their copy. **Measured** on PostgreSQL 17 (Major, `TestMeasurePurge`): 50,000 objects of 2,000 bytes
> took 100 batches of 500 rows, the slowest 109 ms, 8.8 s in all. So another org's write waits at
> most about 0.1 s, far inside the 14 s deadline, and 500 rows and 4 MiB stay.

A test proves the purge leaves no row with the org's ID, or naming one of its users, in any
O or D table, checked against the table classification. A second test kills the purge between
batches and proves the next run finishes it.

**Member erasure handover (4i, D16):** `internal/store/erasure.go` runs in `DeleteUser`'s
transaction under `calendar-total`, for both the signed webhook and restore reconciliation.
It selects an active everyday member in the calendar's org by strongest grant, account age and
ID, changes only `owner_id`, and writes `calendar.owner_transferred`. Calendar caps and byte
quotas do not admit this move: it adds no content. Private calendars are deleted, group calendars
and other members' objects stay. Single-tenant deletion remains unchanged.

Before attempting the deletion, both API paths durably deactivate the erased SSO account and
revoke its credentials. A failed transfer or audit rolls back all data deletion and handovers;
the webhook returns 503 for retry, and restore retains its pending mark. Access stays revoked.

The public grant writer currently accepts only group calendars (`orgStore.SetGrant`), and the
access resolver treats personal calendars as owner-only. The handover fixtures seed restored
shared personal rows directly; this phase adds no personal-sharing route. A per-owner slug
collision also refuses the erasure rather than renaming or dropping a calendar. Resolving that
case while retaining D16's "only owner_id changes" needs question 12 answered before hosted
acceptance; this implementation does not waive that gate.

**Restore:** a multi-tenant server makes no capsule (D15); this is for one made before 2026-12-29, and
the reset is the same after PostgreSQL's own backup (below). A capsule is the whole install (`internal/backup/payload.go:45-143`), so a restore
can bring back an org deleted or suspended since the capsule was made. In multi-tenant mode
`ResetAfterRestore` (`internal/store/sqlstore.go:81-131`) also sets every customer org's mirror row
to `stale`, apart from tombstones, and its revision and `seen_at` to 0, in the same transaction as the rest of
the reset. A restored row therefore never serves on its capsule-time `active`.

Every access check (sessions, DAV, MCP, booking pages, KyPost inbound) refuses a `stale` org as it
refuses a suspended one. Only the next successful poll writes KyIdentity's current status back, and
that poll re-reads every org from revision 0; an org serves again once it reached the end. The purge then runs again for any org now `deleted`.

A capsule can also hold a person who used Delete everything after it was made, in an org that is
still active. So the reset also sets `tenancy_erased_pending`, and the next poll first reads
KyIdentity's `GET /api/suite/erased` from revision 0 (every page, refused whole if any entry is
malformed). It deletes each listed account as `user.erased` does (one of another org than the
entry's only loses its access, for good), and clears the mark. Only then does it apply any org's status. If the read fails,
the mark stays, every restored org stays `stale`, and the next poll tries again.

Outside a restore the worker reads the same list all the time (`SyncErased`), from the last entry that is
done, so a lost `user.erased` is made up for. If that entry is no longer where it was, as after a restore of
KyIdentity, and once a day in any case, it reads the list from its start. An erasure can be repeated.
After a failed read it waits, 2 minutes at first and 30 at most, whichever server does it next.

This relies on a KyIdentity contract that T implies but does not state: a full listing from
revision 0 includes every org ever created for the calling app, with tombstones as `deleted`. T
keeps every `orgs` row as a tombstone and never reuses an ID ("Data model"), so the data exists.
Open question 9 asks KyIdentity to state the listing rule.

Until it does, KyCalendar never purges on absence. A customer org missing from a complete full
listing stays `stale`. It is unserved, its data is kept, and it is flagged on `GET /api/admin/orgs`
for staff. Staff confirm the org's state in KyIdentity, then run `kycalendar purge-org -org <id>`,
which runs the same purge. It doesn't tell anyone's phone to erase: only KyIdentity's own `deleted`
does, so after this purge the phones are signed out and keep their copy, and the command says so.
Absence can also mean "KyCalendar not enabled" or a KyIdentity bug, so a
deletion on absence alone would be a destructive guess.
If the poll keeps failing after a restore, the restored orgs stay `stale` and unserved. That is the fail-closed choice: KyIdentity
is down then anyway, so nobody can sign in. The staff org is not touched, so staff can still reach
the admin screens. A test restores a capsule taken before a deletion and a suspension, then proves
every credential type is refused until the poll, and that the poll purges the deleted org.

PostgreSQL's own backup restores the same way, but nothing tells the server. So the database and the
bucket both keep a restore mark, a number that only goes up; a server refuses a database below the
bucket's, without one while the bucket has one, or with one that the bucket lacks. `fence-restored-database` does the reset above, passes all storage
sequences and writes a new mark, in one transaction with no server connected. The mark is raised every
four minutes, so a shorter step back can stay unnoticed: the runbook always runs the command
([RESTORE.md](../../RESTORE.md), December 2026).

**Export:** KyIdentity's org export holds directory data only (T "Replicas, Postgres and backups").
Calendar content is KyCalendar's. While an org is active, every member can already copy their own
calendars with any CalDAV client. During `deletion_scheduled`, and during `suspended` while
KyIdentity allows it, only an export-only sign-in reaches KyCalendar (below). v1 also adds an operator command,
`kycalendar export-org -org <id> -out <dir>`: one `.ics` per calendar, grouped by member, and a
manifest of IDs. Staff run it on the account holder's request, like T open question 9 (c). See open
question 1. Once content encryption lands (its CE6), the export of an encrypted account holds
skeletons and sealed content, which each member opens offline with their recovery code
(`kycalendar open-export`). Until that archive exists, `export-org` refuses (non-zero exit, the
calendar named) any calendar holding sealed content, rather than write its skeletons as the
export (H9, `TestExportOrgRefusesSealedContent`).

**Export-only sign-in.** While an org is `deletion_scheduled`, or `suspended` for
non-payment (never for abuse), KyIdentity signs in the people allowed to export with tokens that carry `"export_only": true`. KyCalendar enforces the claim from
the token, whatever the mirror says:

- A token with the claim is admitted only in multi-tenant mode, only while the mirror says the
  org is enabled and either `deletion_scheduled`, or `suspended` with `"export": true` in KyIdentity's
  listing (`orgs.export_revision`, migration 68: the revision of that answer; missing or anything but `true`
  is no, and a later answer without it takes it back). One poll is
  awaited if the mirror does not say so yet. It needs an existing account of that org. It never creates an account or grants a role. A mirror still
  saying `active` refuses it, so such a token never opens an ordinary session.
- It opens an export-only session (`sessions.export_only`, migration 39) for at most an hour. That
  session reaches only the routes in `auth.exportOnlyRoutes`: who am I, sign out, taking over the
  key the sign-in brought, and the E2EE reads a browser needs to open the member's calendars. Every
  other route answers `403 export_only`, and the store refuses any transaction for it. The org is
  checked again at every request: the session is refused and kept while the org is suspended without
  that permission, and ends when the org serves again, also if it stops once more before the session
  is used. A logout that says the org stopped (`ky_reason: org_not_active`) ends the export-only sessions
  it names at once, whatever the mirror says.
- KyIdentity hands the account's existing Calendar key to this sign-in as to any other, but never a
  new one: `delivered` is never true, so nothing is set up (`export_only` in the keyring binding).
  A browser that held no key of the account before keeps none, and its session cookie ends with the
  browser: it may be a borrowed one.
- The sign-in lands on the page, which shows the export and nothing else: the browser opens the
  member's own calendars and task lists and writes the zip itself (web/AGENTS.md, "Hosted export").
  Calendars somebody else shares are named there, not included: they are their owner's to export.
  Somebody who never set up an encrypted calendar, or has no account here, is told that there is
  nothing to export.
- A token without the claim, for an org that is not `active`, is refused as before.

> **Built in PR 4e (2026-11-23).** `kycalendar export-org -org <id> -out <dir>`
> (`cmd/server/exportorg.go`) refuses an org with no mirror row and an output directory that
> already exists. Nothing stored is left out: an object that does not parse, or that go-ical
> cannot write back, is copied as stored into `<calendar>.unmerged/` and listed under
> `unmerged` in the manifest with its stored name, so no single object can stop an export or
> shorten it. Every path is unique: one whose safe name is already taken gets a `~2`, `~3`
> suffix, so nothing is written over. It writes `members/<user ID>/<calendar ID>.ics` and `groups/<calendar ID>.ics`,
> one VCALENDAR per calendar with each time zone once, and `manifest.json` (org, time, and per
> calendar its ID, name, owner, the owner's username and email, components, file and item count,
> plus any stored object that does not parse). Files are `0600` and folders `0700`. It reads
> through `OrgStore.ListCalendars`, which selects by `org_id` alone, so another org's calendar
> cannot appear. It works in any status, `deletion_scheduled` included, and in single-tenant mode
> on the default org.

**Quotas** (D11):

- `max_bytes` is checked beside the per-owner and instance checks
  (`internal/store/calendars.go:396-445`), under the same `calendar-total` lock. It counts the same
  bytes as the owner check, `ownerUsage` (`internal/store/invitation_charges.go:20-45`):
  - stored objects: `org_usage`;
  - queued outbox bytes: `SUM(LENGTH(body))` of `scheduling_outbox` rows with `status = 'pending'`
    and the org's `org_id`, which is O for this reason;
  - cancellation reservations: `cancellation_reservations` joined to `calendars` on
    `calendar_id`, for the org's calendars (`mig.go:851-858`), plus the pending cancellation growth
    `ownerUsage` already adds.

  The last two are summed in the check, as `ownerUsage` does for one sender, rather than kept by
  triggers. So `org_usage` holds object bytes only, and the backfill from `calendar_objects` is
  complete. Every row counted belongs to the org: delivery never crosses orgs (D5), so a sender's
  outbox rows and reservations are on the sender's own org's calendars.
- `max_bytes_per_user` replaces `KY_CALENDAR_MAX_BYTES_PER_USER` for the org's owners.
- A lower quota never deletes data. Writes that grow the org are refused (`507` on CalDAV, the
  existing quota answer on the web) until usage is under the limit.
- The other caps stay install constants: calendars, objects, subscriptions, booking types, app
  passwords and the invite limits (`internal/config/config.go:263-264`, `internal/feed/feed.go:32`,
  `internal/booking/booking.go:23`).

> **Built in PR 4d (2026-11-22).** `internal/store/org_quotas.go`. Rather than repeat each
> site's arithmetic, the store measures the org's usage (the bytes above) under `calendar-total`
> before and after an object write, a delete or a feed refresh, and refuses the write when it
> leaves the org over `max_bytes` and larger than before. `max_bytes_per_user` replaces the
> per-owner byte cap for any write that has one. A key that is not a positive integer (or a
> boolean for `booking_pages`) counts as absent. `booking_pages` false gives the member reason
> `org_off`; the org's booking types are kept and its pages answer `404`.

### Storage pool as built: database admission (4h.1)

Migration 40 adds the report sequence, frozen usage/want/send-time, applied sequence, ceiling,
expiry, initial-grace date, in-flight flag and stale-sequence fence to `orgs`. No new table or
startup mode is added. `storage_pool.go` owns local types; transport types are not re-exported.

`BeginStorageReport` holds `calendar-total` only while counting `orgUsed` and persisting the
snapshot. Every replica retries an ambiguous report with identical bytes, sequence and send time.
While it is outstanding, the local usable ceiling is narrowed to at most the reported usage:
a write cannot spend the old reservation after the report might have released it remotely.
The reported usage is `orgUsed` plus a flight reservation inside the old grant (at
most 16 MiB), so growth during the round trip fits both the old ceiling and any new one, which
KyIdentity sets at or above `used_bytes`; renewal no longer refuses ordinary writes (KyNotes saw
about 0.6% of saves refused this way in Run 6a). A stale fence or a withdrawn grant still refuses
growth. Shrinking stays available, and no SQL lock is held during network I/O.

**Outage (owner decision 2026-12-22).** While KyIdentity answers no report, the last ceiling it gave
is spent until 24 hours after that report was sent (`storageGrantOutage`, the same `OrgFresh` as the
directory answer), by the database's clock; a report dated more than 5 minutes ahead admits no
growth, and an open one dated ahead still narrows it. A report still waiting after 30 seconds
(`storageAnswerWait`, longer than the request can take) counts as unanswered and no longer narrows
the ceiling. KyIdentity may have received it and released the rest of the old grant, or let the
grant expire, so an org can then pass its shared pool, by at most the old grant's unused part in
each app. That is accepted. Any answer replaces the ceiling at once, lower ones included; an answer
to a report older than those 30 seconds also makes a fresh report due. Past the 24 hours growth
gets `ErrStorageGrantUnanswered`, answered `503 unavailable` with `Retry-After`, and KyPost may send
the same event again. A ceiling that is reached, withdrawn or never given stays `507`.

Only the outstanding sequence can apply a grant; duplicate/old replies cannot renew it. A slow
reply can already be expired when it arrives. Stale answers retain the greatest observed remote
sequence and fence retries until the explicit operator recovery method advances past it. The
operator operation is audited and clears the old grant. Restore clears all customer grants and
pending snapshots without restarting grace; the next report takes a new local sequence and can
be fenced if KyIdentity has a newer one. Purge also clears the grant.

**Integration follow-up (4h.2):** shared `suitedir.ReportStorage` (ky-primitives #76) is the
transport. The elected org job reports after its successful mirror pass, including the first
restore reconciliation, in batches of 200. It requests 64MiB of initial headroom (zero for a
stopped/disabled org); KyIdentity's reservation cap remains authoritative. `unknown_org` revokes
its matching local grant, and a stale org is fenced without starving the remaining batch.
`advance-storage-sequence -org <id> -past <latest-remote-sequence>` is the audited operator path,
and `-all` the one for every org after a database restore;
`docs/RESTORE.md` explains it. Single mode does no report I/O.

**Early renewal (4h.3):** migration 41 adds `pool_refresh`. Successful guarded writes mark an
org when half its granted headroom is consumed or when usage shrinks; member erasure marks its
org in the same transaction as the data deletion. The same elected application worker checks marked or ambiguous
reports every five seconds, using the same validated batches and frozen retries. It does no
reporting while restore erasures are still pending. Requests grow to at least twice the positive
usage change since the preceding snapshot, bounded by the published report limit. Stale and
unknown-org outcomes stop early retry; operator sequence recovery marks a fresh report due.
This phase preserves the existing first-report grace rule and the in-flight admission limit. Extending grace through an attempted/failed first report is not selected here.

**Due reports (4h.4):** the minute mirror pass still reports customer orgs with missing,
expiring (within two minutes), or partial grants and changed demand, but skips recently
reconciled orgs whose demand was met. A newer org revision marks a refresh. The five-second
path for marked and ambiguous reports is unchanged. A stable, unmarked org is reconciled at
ten minutes of snapshot age, so changes not marked on the write path (such as releasing a
completed scheduling message's bytes) reach the next snapshot within eleven minutes under normal
operation. This may delay releasing unneeded storage to other apps; it does not extend a grant,
change charge calculation, or relax admission. The reporter selects only customers in the
configured cells and defers reports while restore erasures are pending.

**Demand after a refused save.** The refusal itself records nothing. An org whose grant is used up
was marked by the save that passed half of it, so the five-second pass asks for more than the
64 MiB at rest. An org that got only part of what it asked for is due in every minute pass until
KyIdentity grants the whole amount. Either way the same save passes once there is room
(`TestARefusedSaveAsksForMoreRoom`). Two full orgs saving at the same moment ask in one pass, and
each gets the room of its own pool (`TestTwoOrgsAskingAtOnceGetTheirOwnRoom`). A refresh of a
subscribed calendar is the one save that could be larger than that room, so it is limited to 48 MiB
as stored (`store.MaxSealedSubscription`).

**Measured (29 Dec 2026).** Apple M5, PostgreSQL 18 on the same machine with `fsync` on, a
KyIdentity double that answers at once. `TestStorageBacklogMeasure` and `TestStorageRefusalMeasure`
(`internal/api/storage_measure_internal_test.go`) repeat it; both are skipped unless asked for.

- *Backlog.* KyIdentity was away for two hours and every org is due. One full pass, in batches of
  200, renews them all while one person keeps saving:

  | Round trip to the database | 2,000 orgs | 10,000 orgs | Slowest save meanwhile |
  |---|---|---|---|
  | local | 0.2 s | 0.9 s | 38 ms |
  | 0.4 ms more | 0.8 s | 3.5 s | 42 ms |
  | 2.7 ms more | 3.3 s | 17 s | 205 ms |

  Up to a minute passes before the pass starts, and KyIdentity's own time for each batch comes on
  top. No save was refused.
- *Renewal refused.* KyIdentity answers with no room. The answer applies at once. What the org can
  still store is the flight reservation, at most 16 MiB: ten orgs writing as fast as they could used
  it up within 0.35 s, and every further save got `507`. A quiet org is asked for its renewal within
  eleven minutes (`storageReconcileAge` and one pass), so a decision at KyIdentity takes that long
  to arrive, unless it comes with a new revision of the org.
- *No answer at all.* Saves go on for 24 hours after the last answered report and then get `503`, to
  the second.
- Reading went on in both cases: all of about 5,800 reads were answered.

Not covered here: KyIdentity's own time under such a backlog, and a recovery of the whole suite.
`TestStorage*` covers the local contract on both databases and two independent PostgreSQL replicas.
Snapshot/copy preserve the new columns through existing catalog-driven code.

## Downstream contract (T "Tokens and suite contracts"), KyCalendar's half

| # | T requires | KyCalendar today | KyCalendar in multi-tenant mode |
|---|---|---|---|
| 1 | Refuse a token without `org_id` | Reads no org claim (`internal/sso/oauth.go:179-202`) | ID token without `org_id`: `403`, nothing written (Identity binding). Webhook without it, or with another org: removals applied (deactivation, and a delete downgraded to deactivation), additions and profile changes ignored (Directory webhook). A logout token without it, or naming another org than its account's, is refused and changes nothing (Back-channel logout). A webhook removal only takes access away, so it still applies. |
| 2 | Key every row by `org_id` | No org anywhere | `org_id` on every O table, D tables through their parents, composite FKs where a table joins two org rows, and triggers for existence, immutability and owner agreement (Isolation) |
| 3 | Bind a local account to `(sub, org_id)`, and refuse a known `sub` with a different `org_id` | Bound to `(sso_provider, sso_subject)` plus `sso_issuer` (`sso_handlers.go:69-110`) | `users.org_id` set at creation from the token or webhook and immutable. A mismatch is refused and audited, and never moves the account. |
| 4 | Take the org only from a verified token, a signed webhook or a suite answer | n/a | Org sources: ID token, the signed webhook body, `/api/suite/orgs` and `/api/suite/groups` answers. Peer `org_id` is a check only (D10). The only request-chosen org is a staff selection on a staff read route, after the admin check (Admin surface). |
| 5 | Stop serving an org that is not `active`, and keep its data unless `deleted` | n/a | The mirror poll, the status read with every account, and the suspension and purge rules (Lifecycle) |
| 6 | Enforce its own quotas from `/api/suite/orgs` | Install and per-owner caps (`config.go:296-307`) | `max_bytes`, `max_bytes_per_user` and `booking_pages` (D11) |

## Cells

KyIdentity's tenancy spec, "Cells (amendment, 2026-11-24)" (owner decision 2026-11-24, KyIdentity
`21f0eff`), scales the shared install by cells, never a database or schema per org. A cell is a
home region with a finer slug; every org lives in one. KyCalendar's part of C1–C5:

- **C1, the slug.** `KY_CELLS` is the comma-separated list of cells a deployment serves, each a
  KyIdentity home region slug (`^[a-z][a-z0-9-]{1,31}$`, `<geography>-<n>` such as `us-east-2`),
  at most 32 and no duplicates. It is required in multi-tenant mode, checked at startup, refused in
  single-tenant mode, and a shared replica setting. The poll mirrors each org's `home_region`
  (`orgs.home_region`, migration 42).
- **C2, databases.** One KyCalendar deployment (its replicas and one PostgreSQL database) may
  serve several cells; KyIdentity's region map points them at its origin.
- **C3, placement** is billing's; KyCalendar places no org.
- **C4, no moves.** There is no move path. If KyIdentity's record of an org's cell ever changes,
  the next poll writes it and the org stops serving here as in a suspension, its sessions refused.
- **C5, refusal.** `orgServes`, the one SQL condition every way in reads with the account (session,
  password sign-in, DAV, MCP, booking page, KyPost inbound, export-only sign-in) and every worker
  reads to pick work, also requires the org's `home_region` to be one of the deployment's cells
  (`store.ServeCells`). Only the staff org, which comes from configuration, is exempt. An org of
  another cell is answered exactly as an org that does not serve. `TestAnOrgOfAnotherCellIsRefusedEverywhere`
  checks each credential type; `TestCellsDecideWhichOrgsServe` checks the mirror and the move.
- **Object storage prefix.** The first multi-tenant start records the first of `KY_CELLS` as the
  install's storage cell (`tenancy_storage_cell`); later starts refuse a `KY_CELLS` without it.
  Every object key is under `<KYCALENDAR_S3_PREFIX>/cells/<storage cell>/` (prefix default `kycalendar`; restore marks: `kycalendar/cells/<cell>/platform/restore/`),
  so deployments sharing a bucket never list or prune each other's keys, and adding or reordering
  cells never moves them.
- **Not built:** the check of `KY_CELLS` against KyIdentity's region map for KyCalendar. KyCalendar
  reads no region map of its own (`suitedir.Peer.Regions` is a peer's). Recommend that the first
  mirror poll compares them once KyIdentity exposes the app's own map.

## Threat model

| Attacker | Goal | Defence |
|---|---|---|
| Member of org A | Read or change org B's calendars, events, tasks or bookings by putting B's IDs in API, CalDAV or MCP calls | The DAV home rule (`dav.go:37-42`) and `access.Resolve` (`role.go:43-62`) key on the caller. Every O and D query goes through an `OrgStore` bound to the caller's org. A cross-org ID answers exactly like a missing one, as `TestCrossOrgMatrix` proves. |
| Member of org A | Write into org B's calendar by inviting a B member | A B member is never a calendar user for an A sender (D5, L3): `CalendarUser` matches only A's org, and delivery reads the org from the outbox row, never from the message. The invitation goes out as mail and waits `pending` until the B member answers it themselves. A cross-org pair in `TestCrossOrgMatrix` proves an A sender's invitation to a B address writes nothing into B. |
| Member of org A | Read a B member's busy times, or learn whether an address is a customer | Free/busy is per org (L5, L6): an A colleague's busy times show, a B member answers like a stranger, byte for byte (matrix test). |
| Calendar manager in org A | Grant an A calendar to an org B group by its ID | `SetGrant` resolves `(org_id, id)` (L10), and the composite FK refuses the write at the database |
| Customer given `kycalendar.admin` by a staff mistake | Gain administrator access | D7: admin only in the staff org. A customer account is always an everyday member. |
| Forged or replayed directory webhook | Create an account in another org, or move one | HMAC over the body, which carries `org_id`. The timestamp window is ±5 minutes (`kysignon.go:52`). A known `sub` with another or no org gets removals only, and never a deletion, profile change or create. `users.org_id` is immutable. |
| Buggy or compromised KyPost or KyMessages | Act on an account in another org | D10: the body's `org_id` must equal the account's, else `404 no_user`. Residual: a peer holding the pair secret can still send a correct `org_id` for any account (Residual risks). |
| User of a suspended org | Keep working through DAV, MCP, a cookie or a booking page | Org status is read with the account on every request (D6). Sessions, DAV and MCP all refuse; sessions are kept for the resume. T's token revocation ends KyIdentity's side. Window: one poll, at most about 60 s. |
| Former customer (deleted org) | Get data back, or have it linger | Batched, resumable purge behind a fail-closed audit row. The tombstone refuses later tokens and peer messages. A restore re-purges at the first poll. Residual: backups keep data until they age out. |
| Anonymous visitor to a booking page | Reach a host in another org, or a suspended host | The slug is a 128-bit random value. A non-active host org is `404`. The booker is looked up only in the host's org. |
| Staff, or a stolen staff account | Read customers' calendars | Administrators get `None` on every calendar and are refused on DAV, MCP and app passwords. Staff see the directory and usage only, and every org-bound read writes a platform audit row naming the org, which outlives a purge. T's staff controls (passkeys, audit) cover the KyIdentity side. |
| One org | Exhaust storage or the outbox for everyone | `max_bytes` and `max_bytes_per_user` (D11), the instance cap (`calendar_usage`) and the per-sender invite limits (`scheduling.go:43`, `invitation_budget.go:11`) |

## Phased build plan

Each PR ships on its own with single-tenant behaviour unchanged. `KYCALENDAR_TENANCY=multi` is
refused at startup until PR 6. Until then multi-tenant code runs only in tests.

0. **Prerequisites, elsewhere.** KyIdentity tenancy PR 3 (T "Phased build plan": the org claim,
   suite APIs and webhooks) and the `ky-primitives/suitedir` `Orgs` method. KyPost and KyMessages
   must check the `org_id` D10 adds before multi-tenant goes live (their own specs; open
   question 7).
1. **Org model and default-org migration.** Migration 37: `orgs`, `org_usage`, the `org_id` columns,
   the triggers, the composite keys, `tenancy_mode` for an existing install, and `ensureOrgs`.
   - Tests: an upgrade test from a version-36 database on both backends, with every row in the
     default org and every list and DAV answer unchanged. Also `TestEveryTableIsClassified`,
     `TestOrgOwnedTablesHaveOrgID`, and the full `make ci` and `make test-postgres`.
2. **Store scoping.** `OrgStore`, the pre-org allowlist, and L1–L11, split so each
   PR stays reviewable: (a) users, groups, grants and suite groups; (c) L1–L9 (every address
   external, the 2026-11-21 D5; step 4f scopes them to the org instead), `org_id` written from the parent row on calendar, object, outbox and
   invite-budget inserts, and cross-org rows for calendars, booking types, task views and goals;
   (d) `org_id` on audit and device-pairing inserts (an audit row joins its user's org, or is a
   platform row when it names none), and the route-coverage guard. There was no (b): the 2026-11-21 D5 replaced the per-org scheduler lookup. Step 4f brings it back for the 2026-11-23 D5. Bookings,
   tasks, meetings and presence are D tables read by the caller's user ID, so they need no store
   change, only the matrix rows.
   - Tests: `TestCrossOrgMatrix` and `TestEveryRouteIsInTheCrossOrgMatrix`, run on SQLite and
     Postgres. Existing tests pass unchanged on the
     default org.
3. **Identity binding and peer payloads.** `org_id` from the ID token, webhook and logout token,
   D7, D8, and `org_id` in every KyPost and KyMessages body, all gated on the mode. Split:
   (a) sign-in, back-channel logout, D7, and D8 for password sign-in and `create-user`. A sign-in
   is accepted only when its org is already mirrored and `active`. The poll that fills the
   mirror, and its wait, come with PR 4. The staff org is read from the `tenancy_staff_org`
   setting, which PR 6 records from `KYCALENDAR_STAFF_ORG_ID`. With none recorded, nobody is an
   administrator. `init-admin` and bootstrap in the staff org wait for PR 6. Refusing admin
   People writes waits for PR 5. (b) `org_id` in KyPost and KyMessages bodies (D10), filled by
   `store.PeerOrg` and checked in `kypostPeerRequest`, the one gate of all four KyPost routes.
   A mode read that fails answers 503 so KyPost retries.
   (c) the multi-tenant directory receiver (open question 10), built as Directory webhook says.
   - Tests: refusal without `org_id`, refusal of a known `sub` in another org, staff-org admin
     only, and peer bodies with a wrong or missing org answering `no_user`. Single-tenant golden
     peer bodies are byte-identical.
4. **Org lifecycle and quotas.** `PlatformStore`, the `/api/suite/orgs` poller and mirror, the status checks on
   every auth path, suspension and its holds, the purge, restore reconciliation, `export-org`, and
   D11.
   Split: (a) the mirror poll and its sign-in wait (`internal/api/org_mirror.go`,
   `store.ApplyOrgs`), the cursor kept in `tenancy_orgs_since`; (b) the status checks on every
   auth path, suspension and its holds, and the workers' skip of an org that does not serve;
   (c) the purge and restore reconciliation; then the replica-safe limits (owner decision
   2026-11-22: the per-sender invite window moves into `security_windows`, counted in the
   write's own transaction on both databases, the unknown-credential audit budget into
   `security_windows` on PostgreSQL, and the docs list what stays per process and why); (d) D11
   quotas; (e) `export-org`; (i) **Delete everything hands shared calendars over** (D16); (j) **the
   answer age bound** (`store.OrgFresh`, Org model).
   (f) **internal scheduling within an org** (D5, owner decision 2026-11-23):
   `CalendarUser(ctx, org, email)` with `AND org_id = ?` in multi-tenant mode, and every caller
   in L1–L9 passing the org of the account it acts for: delivery takes the outbox row's
   `org_id`, never anything in the message. (g) **suite groups per org**: the poll calls
   `/api/suite/groups?org_id=` for each serving org (Suite answers, open question 2), so a
   Business team's suite groups make group calendars.
   (h) **the storage pool** (D14): (h.1) shared-database snapshots, sequence/expiry and transactional
   admission; (h.2) shared transport and elected reporter; (h.3) operator restore-sequence CLI,
   prompt reporting after purge/restore and early renewal. KyIdentity has published the contract.
   - Tests for (f): two members of one org get direct delivery, free/busy, the local
     out-of-office comment, clickable meeting links and group-calendar cancellation. A member of
     another org gets the stranger's answer on each, byte for byte, and an invitation to them
     writes nothing into their calendar (`TestCrossOrgMatrix`). Single-tenant golden answers are
     unchanged. Tests for (g): a suite group in each of two orgs makes one group calendar in each,
     and neither org sees the other's.
   - Tests for (i): an erased account's calendar shared with a manager, an editor and a reader goes
     to the manager; with two managers, to the one created first; with no manager, to the editor.
     The new owner's clients sync it with the same ETags. A calendar shared with nobody is
     deleted, a group calendar is untouched, and a reply the erased person sent stays in the
     organizer's calendar. A new owner at the calendar cap still receives it.
   - Tests for (h): with an allowance of one slot and two writers on PostgreSQL, exactly one
     succeeds. An org with no allowance passes a growing write within 15 minutes of `pool_since`
     and is refused after it, and the worker's first pass gives every serving org an
     allowance. A write that shrinks the org passes at any allowance. An allowance whose
     report was answered 23 hours ago admits growth, also on a second replica; one of 25 hours
     refuses growth and passes shrinking. A lower one that came before the outage holds.
     A purge reports the lower figure at once. The reported figure equals `orgUsed` for an org with objects, outbox bodies and reservations.
   - Tests: a suspended org is refused on every credential type (session, DAV, MCP, booking page,
     KyPost inbound). A resume restores DAV with the same app password. The purge leaves no org
     row, checked against the classification. A restore of a capsule taken before a deletion
     purges again. `max_bytes` with two parallel writers on Postgres and one slot free (one
     succeeds).
5. **Admin surface.** The route changes in Admin surface, `GET /api/admin/orgs`, and staff audit
   rows.
   - Tests: the authorization matrix with staff personas in multi-tenant mode, every off route
     `404`, and the existing browser admin flows in single-tenant (`AGENTS.md:281`).
6. **Enable multi-tenant mode.** Startup accepts `multi` with its requirements (D1, D2, D15,
   `KYCALENDAR_STAFF_ORG_ID`). A multi-tenant
   server makes no backup of its own (D15). A test starts multi-tenant mode without `KY_ENCRYPTION_KEY`, without
   `KY_ADMIN_PASSWORD` on an empty database, and without object storage, and each refuses to start. `ensureOrgs` must insert the staff org `active` and `enabled` (Org
   model, step 1): since PR 4b every accepted staff credential reads
   that row, and no poll ever writes it. A test starts a fresh multi-tenant install, checks the
   bootstrap record and verifies that password sign-in is refused (30 November update). Startup
   in multi-tenant mode applies the replica configuration (D2). A two-replica test runs two
   servers on one PostgreSQL database behind no shared memory: an OIDC sign-in on one is a session
   on the other, a suspension polled by the elected worker refuses both at their next request,
   and neither replica admits a staff password. The shared rate limits admit their value
   once across both, not twice. An end-to-end run with KyIdentity in multi-tenant mode, KyPost and
   KyMessages: two orgs, an invitation within one delivered directly and one across them by mail, and
   suspension and deletion of one.
   - **As built (2026-11-24).** `config.LoadFromEnv` checks every requirement and names the setting
     (`TestMultiTenantStartupRequirements`): PostgreSQL, `KY_KYSIGNON_ISSUER`, no
     `KY_SSO_AUTO_PROVISION=false`, `KY_ENCRYPTION_KEY` (no key file is read or made), no
     `KYCALENDAR_BACKUP_DIR`, `KYCALENDAR_S3_*`, `KYCALENDAR_STAFF_ORG_ID` (not the default org) and
     `KY_CELLS` (Cells). The mode, staff org and cells join the replica fingerprint. A complete
     configuration then meets the last gate, `ErrMultiTenantGated`: lifting it is one line once the
     end-to-end run passes. At a start, under the bootstrap lock, `store.RecordTenancy` records the
     mode, the staff org and the storage cell, writes the staff org `active` and `enabled`, and
     refuses another mode, staff org or a `KY_CELLS` without the storage cell; a single-tenant
     database turns multi-tenant only while it has no account. On an empty database the
     bootstrap administrator is the staff org's, from `KY_ADMIN_PASSWORD` (required: no password
     file), and `init-admin` writes into the staff org too. Tests (PostgreSQL):
     `TestFreshMultiTenantInstallSignsTheBootstrapAdminIn`, `TestMultiTenantStartRefusals`,
     `TestTwoMultiTenantReplicasShareOneDatabase` (session shared, a polled suspension refuses
     both, the sign-in limit admitted once across both; the DAV-failure and invite windows are the
     replica-shared ones of `TestLimitsAreSharedAcrossReplicas` and
     `TestInviteLimitIsOneWindowAcrossReplicas`), and on both drivers `TestRecordTenancy`. The
     end-to-end run is not built. Its design, with the test-only build tag that lifts each app's
     startup refusal and what blocks running it, is
     [`2026-11-24-multi-tenant-e2e-design.md`](2026-11-24-multi-tenant-e2e-design.md).

## Residual risks

- **One writer for every org's calendar writes.** On Postgres every object write takes the
  `calendar-total` advisory lock (`internal/store/calendars.go:322,483`,
  `internal/store/sqlstore.go:170-176`). A busy org delays writes in every other org. A purge
  batch holds it for about 0.1 s (measured in PR 4c); ordinary write capacity is unmeasured (open
  question 4).
- **Business orgs make one org's mistakes bigger.** A Business org of N seats has internal
  delivery and free/busy among N members (D5), so a member misusing scheduling reaches N
  colleagues' calendars, as on a single-tenant install today. It never reaches another org.
- **Shared pair secrets.** A compromised KyPost or KyMessages can speak for any account in any org,
  since D10's `org_id` is only as honest as the peer. All peers are platform-run.
- **Backups hold deleted orgs** until the operator's database and object storage backups age out
  (single-tenant: capsules and local copies, `KYCALENDAR_BACKUP_KEEP`, plus KyRecovery's own retention). A restore rolls
  back every org, then re-purges deleted ones.
- **Mirror lag.** A suspension reaches KyCalendar's DAV and MCP tokens within one poll, about 60 s.
  T's back-channel logout makes KyCalendar read the status sooner.
- **Feed egress is shared.** Every org's ICS subscriptions fetch from the platform's addresses, so
  one org's subscriptions can get the platform rate-limited by a feed host.
- **Operator access.** Until content encryption lands, `export-org` and the database give the
  operator calendar content, and the operator is trusted with the database and keys, as in T.
  After it, they give times and attendees for every calendar that has a key. They still give full
  content for the exceptions listed under Admin surface: accounts that never ran setup, group
  calendars waiting on a member, content stored before a transition ended, read from a copy made
  during that transition, queued scheduling messages and booking holds (content encryption spec,
  Threat model).
- **Pending invitations drop** when a suspension outlasts the 24-hour outbox lifetime.

## Open questions, with recommendations

1. **Export during `deletion_scheduled`.** Settled: members export their own calendars through an
   export-only sign-in (Export), and staff run `export-org` for the rest. The options were:
   - (a) Staff run `export-org` on the account holder's request.
   - (b) KyIdentity's export page links an app-held export, which needs a new suite contract.
   - (c) KyCalendar serves read-only CalDAV to the org's existing app passwords during the grace
     period.
   - (a) and an app-held export (b, through KyIdentity's existing export_only sign-in) are both
     built. (c) contradicts Downstream contract 5.
2. **Suite group polling cost.** `/api/suite/groups` needs one call per org each minute in
   multi-tenant mode, and with every paid account an org (owner decision 2026-11-23), that is one
   call per customer. Recommend asking KyIdentity for `since=<revision>` on groups, or a
   platform-scoped listing that carries `org_id` per group, before org count passes a few hundred.
   Until then, poll only orgs that are `active` and `enabled`.
3. **How KyCalendar knows the staff org.** Recommend `KYCALENDAR_STAFF_ORG_ID` (D7) for v1. Revisit
   if `/api/suite/orgs` gains a `kind` field.
4. **Per-org write lock.** Recommend accepting the single `calendar-total` writer for v1 and
   measuring before launch (orgs, writes a minute), as T open question 8 does. If it fails, use a
   per-org lock and check the instance cap without the lock.
5. **Booking pages in v1.** Recommend on, behind the platform switch and the per-org
   `booking_pages` quota (D11), since they need nothing but KyPost.
6. **DKIM alignment between hosted mailboxes.** A cross-org invitation reaches KyCalendar only if
   KyPost marks hosted-to-hosted mail `dkim_aligned`. Unverified. Recommend that KyPost's tenancy
   spec state that its own hosted mail is aligned.
7. **Peer `org_id` checks on the other side.** KyPost has no tenancy spec yet (its masked-addresses
   note, `docs/superpowers/specs/2026-11-19-masked-addresses-hosted-design.md` D6). Unverified for
   KyMessages. Recommend that each peer's tenancy PR lists D10's messages as its own contract rows.
   KyCalendar's PR 3 ships behind the mode, so it can merge first.
8. **App passwords during suspension.** Recommend keeping them, refused while not active, so a
   resume needs no device setup. The alternative is to revoke them at suspension, which is simpler
   but makes every customer re-pair every device after a late payment.
9. **Tombstones in `/api/suite/orgs`.** Recommend that KyIdentity's step 3 states that a full
   listing (`since=0`) returns every org ever created for the app, tombstones included as
   `deleted`, and that `since=<revision>` returns each deletion once. KyCalendar's restore
   re-purge (Lifecycle) depends on it. Until then, an org absent from a full listing stays `stale`
   and is purged only by staff with `purge-org`.
10. **The multi-tenant directory receiver.** KyIdentity delivers account lifecycle as signed SCIM
    User bodies (Directory webhook). Recommend a receiver beside `/api/installer/directory` for
    multi-tenant mode. It would verify the suite connector signature, resolve the account by
    `(issuer, id)`, and apply the Directory webhook rules to the body's `active` and `org_id`.
    Removals are always applied, additions only within the mirrored org, and an unknown account
    is created only when its org serves. It answers `204` once applied, so KyIdentity stops
    retrying. **Resolved in PR 3c** (Directory webhook): the receiver is the managed
    `/api/sso/kysignon/sync` in multi-tenant mode, and it creates no account.
11. **Grant lifetime.** Resolved by KyIdentity's published storage contract: at most 900 seconds
    from the app's request time. Reserved grants replace the earlier heuristic allowance; no
    app may extend a grant on retry or automatically advance a stale restored sequence. In an
    outage an app spends the last grant for up to 24 hours (owner decision 2026-12-22, D14).

12. **Handover slug collisions and personal sharing.** `calendars` has a unique
    `(owner_kind, owner_id, slug)` key; an inheritor commonly already has `default`. Changing only
    `owner_id` cannot transfer another `default` calendar to that account. The public sharing
    surface currently grants group calendars only. Recommend retaining group-owned shared
    calendars in hosted v1, which already survive member erasure, and explicitly deciding the
    URL/slug rule before enabling personal sharing. If restored shared personal rows collide,
    this phase preserves their data, revokes the erased account and retries with 503. No automatic
    rename or schema change is authorized by D16; the hosted acceptance gate remains closed.
