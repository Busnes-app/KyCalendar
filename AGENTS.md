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

## KyRecovery integration

Every product in the suite backs up to `kyrecovery-server`, a blind store: it keeps sealed
`kycap/3` containers it cannot open, pins the suite recovery public key, and hands that key
to each product at pairing. The wire contract lives in
`kyrecovery-server/zero_code_pairing_handoff_spec.md` (v2.0.0). Older copies of that file in
product repos describe a retired plaintext push; delete them, do not implement against them.
The product-side implementation is moving into `ky-primitives/recoveryclient` (decision 14,
2026-09-04): client, key pin, sealed pairing record, local copies, schedule, unified run,
drill runner, decrypt-guard test helper. It landed as ky-primitives v0.5.0; `kysignon-server/internal/backup` is the reference
adapter (payload, drill checks, store/key/config glue over the lib). Do not copy lib code. Products keep config wiring, what to seal,
handlers, UI and docs.

### Sequence

1. **Ceremony, once per suite.** A kyrecovery admin opens `/admin/ceremony`, picks k of n,
   prints the n custodian cards, and the page posts only the public key. Until this has run,
   every pairing claim is refused with 409 and the code is not consumed.
2. **Pairing code.** A kyrecovery admin runs `POST /api/pairing/generate` (dashboard) or
   `kyrecovery pair generate --service <name>` and passes the six-digit code to the product
   admin out of band. TTL 15 minutes, 60 at most, single use.
3. **Claim.** The product posts `{pairing_code, service_name, app_name}` to
   `POST /api/pairing/claim` and receives `api_token`, `recovery_public_key` (standard
   base64, 1216 bytes), `threshold` and `total_shares`. Send `service_name` explicitly. The
   value sent is what kyrecovery pins for that token and checks every deposit against;
   omitting it pins `generic` and every later deposit is refused with 403.
4. **Pin.** Persist the token, the public key and the topology write-once. A second pairing
   to a different key must fail, not overwrite. `recoverykey.ParsePublicKey` on the decoded
   key gives the value `capsule.Seal` takes. A claim response without a key is a failed
   pairing.
5. **Seal.** `capsule.Seal(serviceName, appVersion, files, deps, recipe, threshold,
   totalShares, publicKey)` from `ky-primitives/capsule`. `serviceName` must equal the
   claimed `service_name` byte for byte and match `[A-Za-z0-9][A-Za-z0-9_.-]{0,63}`. Files
   must be non-empty; per-file, expanded and container caps are the library's exported
   constants. Include every secret a restore needs, such as the database encryption key:
   only k custodians together can open the container, which is what the key is for.
6. **Deposit.** `POST /api/backup/deposit` with `Authorization: Bearer <api_token>` and
   `Content-Type: application/octet-stream`, body the container. 201 returns
   `{capsule_id, digest, size_bytes, deposited_at}`; 200 is an idempotent re-send of the same
   bytes and also success. Compare `digest` with your own SHA-256 of the container before
   treating the deposit as durable, and keep the receipt: a restore compares `capsule_id`
   and `created_at` against kyrecovery's record, which is where freshness comes from. Budget:
   60 deposits per token per 15 minutes, 4 in flight server-wide, 384 MiB per container.
   Retry 429 and 503 with backoff.
7. **Schedule it, and let the admin set it.** Backups run on a timer, not only when an
   operator clicks. The interval is an admin setting in the product's own UI (off, or at
   least 15 minutes), with the product's env var as the default; the loop polls the setting
   so a change needs no restart. Count the next run from the last attempt, successful or
   not, so a dead destination is retried once per interval, not every tick. Show the next
   run time and the last result on the screen.
7b. **Somewhere to go without kyrecovery.** A product must also accept the suite public key
   pasted by hand (the ceremony page shows it; k-of-n typed beside it), write-once like
   pairing, and must offer a local backup directory (`<PRODUCT>_BACKUP_DIR`, keep newest N)
   so an instance with no kyrecovery still has backups. One `RunBackup` seals once and
   delivers to every configured destination. A pinned key with no destination is a
   precondition failure the screen explains, not a silent no-op. `kysignon-server`
   `internal/backup` (`schedule.go`, `local.go`, `RunBackup`) is the reference.
8. **Restore is the product's.** Download the `.kycap` with a kyrecovery operator session,
   run the product's `restore` command, and type k custodian shares from their cards on
   stdin. Never accept shares in argv. Check the unverified manifest's service name before
   combining shares. `capsule.Open` proves integrity and binding to the pinned key.

### Invariants

- Unpairing is two steps by two admins. The product offers an Unpair action (step-up,
  audited) that deletes its URL and sealed token and nothing else: the key pin stays, so a
  later pairing is accepted only to the same key; receipts and the local directory stay.
  The kyrecovery admin revokes the product's token in the dashboard (`POST
  /api/pairing/revoke`); the product token cannot reach that route. Each side's UI names
  the other step.

- The product token reaches exactly one route, `/api/backup/deposit`. It cannot list,
  download or verify capsules.
- No product ever holds the recovery private key, a seed or a share. Restore drills seal to
  a throwaway key generated and discarded inside the drill.
- kyrecovery URLs must be HTTPS; the client refuses redirects and, by default, private,
  loopback and link-local targets. TLS is not for the capsule: it protects the public key
  that arrives at pairing (trust on first use), the token and the receipts. A product must
  offer an explicit opt-in (`<PRODUCT>_BACKUP_ALLOW_PRIVATE_RECOVERY`, off by default,
  recorded on the pairing audit row) for a kyrecovery on the operator's own network behind
  a TLS proxy; loopback stays refused and HTTP is never accepted. Docs must tell the
  operator to pin the key by hand or compare fingerprints, which defeats a swapped key
  regardless of the wire. Compose files expose a `<PRODUCT>_DNS` so a container can resolve
  names that exist only on the LAN.
- Audit every pairing and deposit locally, success and failure, with the key ID or capsule
  ID and digest. Never log the token.

### Per-product status

`kysignon-server` is the reference. `ky_server_base` #22 includes the recoveryclient
adapter, pin by hand, sealed local copies, UI schedule, unpair, DNS override and restore
runbook. Check each product's current code and shared handoff before porting; older status
snapshots are not implementation blockers. Products wire `ky-primitives/recoveryclient`
and retain their own identity, sealer label and collection adapters.

## User Preferences

- Deployment goal: an end-user stack installer guides requirements and connections to every target server, installs the selected suite software, and builds its initial configuration. Support the existing-Kubernetes goal plus external server connections required by the selected deployment. Script language remains unselected. When designing suite installation, read `SINGLE_PROMPT_STACK_RESEARCH.md` for the assessed gaps and proposed sequence; recommendations there are not selected implementation contracts.

- Installer product selection: list available products with a short purpose and an explicit install/skip choice for each. Explain required dependencies and validate the selected combination before deployment; show every required component in the installation plan. Save selections for resume and configure and verify the selected products. Skipping an already installed product does not authorize uninstalling it or deleting its data.

- Installer ownership and handover: let the installation owner choose a dedicated KyIdentity administrator login and give that identity verified administrator access across every installed product. Provision a separate everyday identity for ordinary suite use. Fix inconsistent acceptance of KyIdentity administrators across products; successful SSO alone is insufficient. Provide a printable record of installed product URLs and administrator logins/credentials for the owner to save securely. Administrator access does not change product-specific content confidentiality or recovery-custody contracts. The grant mechanism remains unselected.

- Administrator separation: application administrator identities are dedicated to administration and recovery; everyday identities have no application administrator grants. Enforce this separation in identity assignments and product authorization, including API access, rather than relying on labels or operator discipline. Dedicated administrator identities cannot use ordinary mail, calendar, chat, personal drive, notes or vault workflows. Administrative management of those services remains available within the product's confidentiality contract. Existing mixed-use accounts require a migration that preserves their content and verified owner access.

- Suite components must be open source, including required editor and collaboration features; proprietary editions and required proprietary extensions are excluded.

- Document management must integrate with centralized suite user management through a single administrative interface. Evaluate account lifecycle, groups, document access and offboarding; SSO alone does not satisfy this requirement. SCIM is a possible integration mechanism, not a selected implementation contract.

- Document architecture placement: Euro-Office runs in Kubernetes; the NAS hosts the document-management/storage container and persistent document data. Connect them through authenticated HTTPS file-transfer and save endpoints.

- The installation owner must administer KyDrive through their KyIdentity account. Explicit application administrator grants are separate from directory provisioning; an undisclosed local recovery login is not sufficient owner access.

- KyDrive provides both a private personal workspace per account and group-owned shared workspaces. Put workspace destinations directly in the main sidebar. Users can create blank documents, spreadsheets and presentations in the selected workspace and open them in Euro-Office.

- The NAS service is a general drive backend for suite applications, with Euro-Office as its first integration. Shared files belong to organization workspaces and survive employee offboarding. Applications use authenticated service APIs for file access. Initial scope: upload/download, folders, group-owned workspaces, permissions, versions, trash and quotas. Support the same API/data model on NAS storage or a Kubernetes persistent volume; desktop sync, WebDAV, SMB access and advanced search are deferred.

- Internal infrastructure, including NAS and Kubernetes hosts, is x86-64. Target `linux/amd64` for the initial document-stack containers.

- For drive implementation or deployment work, read `DRIVE_IMPLEMENTATION_PLAN.md` for the agreed scope, proposed phases and acceptance gates; unresolved implementation choices remain proposals.

- KyDrive people and groups are managed in KyIdentity; group permissions belong to KyDrive. Initial development is build-and-test local: NAS target: the pilot's Unraid host / KyYard `hluswcdata01`; recovery target: the pilot's KyRecovery instance (pilot hostnames are kept out of the repositories). The user authorized the live deployment pilot on 2026-10-04. Internal HTTPS origins are the pilot's `kydrive` and `office` hosts; `office` replaces the proposed euro-office hostname. Independent bulk backups are deferred by the user; NAS-local backup copies must not be described as independent. Preserve existing suite services and credentials; verify each pilot gate before declaring readiness.

- Nextcloud is excluded from document management and file storage. ONLYOFFICE products are excluded for geopolitical reasons. Evaluate Euro-Office's independent governance, build and release chain rather than rejecting it solely for inherited code; it is selected for the KyDrive local integration; production release requires source/build provenance verification. CryptPad's ONLYOFFICE-derived browser editors must remain explicit in comparisons.

- Product branding uses the Busnes.app-site Systems stamp icon masters and platform-sized local exports. Busnes Light/Dark reached web and `kypost-android`, whose default is now Busnes Light; the remaining native clients keep their existing defaults until their own pass.

- Web themes default to the Busnes.app cream/light and charcoal/dark palettes with orange accents, following the OS until a browser-local choice is saved. Preserve existing named themes and saved choices.

- KyCalendar must be fully administrable standalone, without KyIdentity: admin screens for local people (create, reset, disable), local groups and membership (so group calendars work), and sign-in settings to connect KyIdentity or another OIDC provider without environment variables. Design: `docs/superpowers/specs/2026-10-07-kycalendar-standalone-admin-design.md`. Plan: `docs/superpowers/plans/2026-10-07-kycalendar-standalone-admin.md`.

When the user requests a durable behavior change, record it here or in the relevant child AGENTS.md

## CI merge gate

- Merge gate `Go build, vet & tests (SQLite)` requires every application CI job in `.github/workflows/ci.yml` to succeed on pull requests and merge-queue candidates.

## Child DOX Index

- `docs/AGENTS.md` — mdBook manual, chapter ownership and documentation checks.

- `e2e/suite/AGENTS.md` — the cross-app multi-tenant end-to-end harness: its own Go module, `apps.lock`, `kye2e` images, compose topology and driver.

- `KyDrive-server/` — general drive backend, NAS/container packaging, Euro-Office integration and local acceptance evidence.

- `ky-kubernetes/` — Ky stack migration from admin02 to K80/K81, isolated networking, persistent storage and HTTPS routing.

- `kypost-site/` — KyPost marketing site, theme behavior, and generated reference pages.

- `Busnes.app-site/` — public Busnes.app company and portfolio website.

- `ky-ui/` — shared browser theme tokens, navigation state styles, and visual verification for suite web products.

## KyCalendar

- Purpose: the suite calendar, a separate product serving personal and group calendars to the web UI and E2EE sync clients (Option 2: single strictly-E2EE binary everywhere; `v0.6.x` frozen as the legacy CalDAV line).
- Design contract: `docs/superpowers/specs/2026-10-06-kycalendar-v1a-design.md` (Go on the `ky_server_base` scaffold, FullCalendar standard). Invitations and meetings (v1b, draft: `docs/superpowers/specs/2026-10-17-kycalendar-v1b-invitations-design.md`; mail through KyPost, video rooms from KyMessages), KyPost RSVP, KyMessages call links and kypost-android sync are separate specs. Server-side CalDAV, vendored `go-webdav`, app passwords, and server-side MCP were removed in Option 2 Cleanup-2a.

### Server contracts

Inherited from the scaffold; these rules apply to the server code.

#### Operating rules

- On an empty database `cmd/server` (`bootstrap.go`) creates local admin `admin` with `KY_ADMIN_PASSWORD`, or writes a generated password to `<DataDir>/initial-admin-password` (0600, `O_EXCL`; a leftover file from a start that died before the account was written is reused) and logs only the path, never the password. A failed user count is fatal, never read as empty.
- Bootstrap passwords and passwords installed by `init-admin` must be replaced before privileged use. Operator resets and forced password changes atomically revoke sessions, MFA challenges and app passwords. Untouched existing accounts are not retroactively flagged.

- `init-admin [-username <name>]` makes the named local account a break-glass admin (created if absent, promoted and reactivated if present) and resets its password; password from stdin, never argv (a `-password` flag is refused). On a multi-tenant database it creates the record in the staff org, as does bootstrap (`KY_ADMIN_PASSWORD` only). Neither can sign in by password there (tenancy spec D8, 30 November update).
- `create-user` makes a local everyday account (password from stdin, forced change at first sign-in); it refuses an existing name.
- `advance-storage-sequence -org <id> -past <latest-remote-sequence>` is explicit multi-tenant restore recovery: audited, clears the frozen request and old grant, and requires a new successful report before growth. Pollers never jump to a remotely reported sequence themselves.
- `rename-user -username <name> -to <new>` renames a local account (exact name; SSO accounts, taken names and case twins refused), keeping password, role and sessions; audited `user.renamed`. Use it when an IdP username collides with a local one.
- `reset-password -username <name>` resets any local account (exact name; SSO accounts refused): temporary password from stdin, role and status kept, sessions, MFA challenges and app passwords revoked, forced change at next sign-in.

- Deployment defaults: the image runs as UID/GID 10001 and sets `KY_HOST=0.0.0.0`; `docker-compose.yml` runs it `read_only` (tmpfs `/tmp`), `cap_drop: [ALL]`, `no-new-privileges`, and publishes `${KY_BIND_ADDRESS:-127.0.0.1}:8080`. The image embeds the committed `web/dist` (no frontend build stage; only a `kyhosted` binary embeds `web/hosted/dist`) and pins base images by digest. The runtime image is distroless static (`gcr.io/distroless/static-debian12`: CA certificates, tzdata, no shell, `cat` or `wget`), so the server must run no external program and docs and scripts never run a shell in it; `scripts/check-postgres-cutover.sh` reads the data volume with the shipped PostgreSQL image instead. The volume directories are made in the builder and copied with `COPY --chown=10001:10001` at mode 700; the binary stays root-owned. The builder runs on `$BUILDPLATFORM` and cross-compiles for `$TARGETARCH`. `TestComposeAndImageAreHardenedByDefault` pins these. Host bind mounts `./data` and `./backups` must be owned by 10001 (README).
- Compose forwards `KY_ENV` (default `development`), `KY_SESSION_SECRET`, `KY_ADMIN_PASSWORD`, `KY_TRUSTED_PROXIES`, `KY_KYSIGNON_{ISSUER,CLIENT_ID,SECRET,HMAC_SECRET}`, `KY_DB_DRIVER` (default `sqlite`), `KY_DB_DSN`, `KY_ENCRYPTION_KEY`, `KY_DB_MAX_OPEN_CONNS` and `KY_CALENDAR_MAX_BYTES_{TOTAL,PER_USER}` from `.env` with empty defaults, which the server reads as unset (`TestComposeForwardsOperatorSettings`); insecure switches (`KY_ALLOW_INSECURE_HTTP`, `KY_COOKIE_SECURE`) stay unforwarded. Its healthcheck runs `/app/kycalendar healthcheck` (`cmd/server/healthcheck.go`: a loopback GET of `/healthz` on `KY_PORT`, then `PORT`, then 8080; non-200 exits 1), the image's `HEALTHCHECK` too, and the CI docker job runs the same command in the built image (`TestComposeHealthcheckProbesHealthz`).
- `GET /healthz` (`internal/api/health.go`) is public `ky.health/1` from `ky-primitives/health`: checks `database` and `backup` (degraded `last_run_failed` while the schedule is on and the last run failed); bodies carry fixed reason codes, never error text.
- `make run` uses `./.dev-data` and `make clean` removes build output only: never `data/`, `backups/` or tracked files.
- One version: `appversion.String()`. `internal/appversion/VERSION` holds the release line `X.Y.Z` and is the only file bumped by hand (`web/package.json` has no version). A build stamps the full version through `-ldflags -X …/internal/appversion.release` (the Dockerfile's `VERSION` build arg: the tag in `release-image.yml`, so images report `X.Y.Z` or `X.Y.Z.N`; `git describe` in `ci.yml`, `make` and `make docker-build`; `KYCALENDAR_VERSION` in `docker-compose.build.yml`); unstamped builds report the line. The version command, capsule manifests, backup status, `/api/settings` `version` (sessions only), the MCP server info and the served agent skill read it; `/healthz` (`ky.health/1`) has no version field. `TestEveryBuildStampsTheVersion` pins the stamps; CI and the release check that the built image reports them.
- Publishing a GitHub release `vX.Y.Z` or `vX.Y.Z.N` runs `release-image.yml` (a dispatch on a published release's tag runs it too). It refuses a malformed tag, a tag whose `X.Y.Z` disagrees with `internal/appversion/VERSION`, any commit on which a ci.yml job in its `REQUIRED` list did not pass, and an image that does not report the tag's version. It then builds `:X.Y.Z[.N]` with provenance and SBOM, attests and verifies it (identity `release-image.yml@refs/tags/<tag>`), and moves `:stable` to that digest only for the highest non-prerelease. It never moves `:latest`; `main` CI owns that. A job added to ci.yml must be added to `REQUIRED` too.
- `dependency-release.yml` runs daily at 22:57 UTC: if Dependabot commits landed on `main` since the newest release on the current line and the push CI run on `main`'s tip succeeded, it publishes the next `vX.Y.Z.N` (one per day however many PRs merged) and dispatches `release-image.yml` on it, since a `GITHUB_TOKEN` release raises no release event. Run by hand, it releases `main` without the Dependabot condition. It waits while the line in `VERSION` has no `vX.Y.Z` release: bump `VERSION` and publish `vX.Y.Z` by hand for a new line.
- Container network IP configuration belongs to Compose: the optional
  `docker-compose.static-ip.yml` overlay requires `KY_CONTAINER_IP` and `KY_NETWORK_SUBNET`.
  Preserve existing overlays when updating `COMPOSE_FILE`; the base keeps automatic addressing.

#### Verification

CI (`.github/workflows/ci.yml`) runs on every push and every non-draft pull request (drafts skip until marked ready):
- `make lint` equivalent: gofmt, `go vet`, `go mod tidy`/`verify`
- The release binary is repeatable: two `git archive` builds with the Dockerfile's flags (`-trimpath`) in different directories must be byte-identical
- `go test -race -timeout 20m` with coverage on SQLite and PostgreSQL 18 + disposable versioned S3 (`postgres` job, dynamically scoped to packages whose tests depend on `internal/testdb` or `KY_TEST_POSTGRES_DSN`/`KY_TEST_S3_*`). Both backends also run full `GODEBUG=fips140=on` suites without duplicating `-race` (`sqlite-fips` in parallel for SQLite; a second step in `postgres` for PostgreSQL).
- Frontend vitest suite, then typecheck/build plus a check that committed `web/dist` and `web/hosted/dist` match source (embedded in the public and `kyhosted` binary). Build the hosted Wasm module with `cd web && npm ci && npm run build` before any private hosted compilation. Only its URL and integrity pin ship in Git.
- `govulncheck` (pinned version in `ci.yml`, bumped by hand) and `npm audit --audit-level=high`
- The authorization matrix (`internal/api/authz_matrix_test.go`) runs inside `go test` and fails when a registered route has no row.
- `scripts/smoke-test.sh`: runs the built binary and asserts CLI, auth, session, and SPA behavior
- **Claims register (E2EE P8).** `docs/CLAIMS-REGISTER.md` is the published metadata contract, launch trust claims and owner-accepted limits, and says plainly that the hosted gate is closed and the hosted web client is in progress. Its readable-set block must equal `skeleton.readableV2` both ways (`TestClaimsRegisterListsTheWholeReadableSet`), and every test it cites must exist (`internal/claims`, `TestClaimsRegisterCitesOnlyTestsThatExist`); change the server's allowlist and the register together. Do not write a client capability into `docs/CLIENTS.md` or the register before it ships. `sealedModeComplete` stays `false` until the web client spec passes Daybreak and staging; P8's docs and export do not flip it.
- **Sealed export (E2EE P8).** `export-org` (`cmd/server/exportorg.go`, `exportorg_sealed.go`) reads calendars, objects, worker keys, chains, slots, wraps (including eligible EE6 former-handover wraps for holderless calendars whose group was deleted, plus tombstoned groups' chains) inside one read-only database snapshot (`Store.E2EEExport().Snapshot`, `REPEATABLE READ READ ONLY` on PostgreSQL / WAL read snapshot on SQLite; gated on the org existing so a leaving org exports) so concurrent rotations cannot split chains from objects. It writes a calendar with sealed objects or sealed metadata as stored ciphertext under `sealed/` (`internal/sealedexport`: data + `hybridsig` snapshot commitment only, no opener), never as a `.ics`, refuses mixed plaintext/sealed org exports (unsealed calendars, legacy plaintext objects, or unsealed plaintext calendar metadata) so sealed archives distributed to members carry ciphertext only, sets `format: kycalendar-sealed-export/1` with a ciphertext notice in `manifest.json`, and signs `commitment.json` with an authorized `hybridsig` export signing key (`-signing-key` / `KY_EXPORT_SIGNING_KEY_FILE`, 64-byte `0600` hex keyfile) covering org ID, export time, every archive file's size and SHA-256, exact calendar IDs, chunk files, and verified current chain heads. Operators generate and export signing keypairs offline with `kycalendar export-signing-key generate -out <keyfile> [-pub-out <pubkey-file>]` and `kycalendar export-signing-key public -in <keyfile> [-out <pubkey-file>]` (`cmd/server/export_signing_key.go`, in `hostedCommands`, `0600` exclusive private key storage, never logged; documented in `docs/RUNNING.md#sealed-export-signing-key`). `kycalendar-open-export -in <dir> -out <dir> -export-key <pubkey-file> -recovery-code - [-org <id>] [-not-before <RFC3339>]` (`cmd/kycalendar-open-export`, `internal/openexport`) opens and pins both the input archive and output parent via `os.Root` before checking containment by filesystem identity (`os.SameFile` via batched `ReadDir(256)` traversal enforcing file and directory caps incrementally, never reopening either by pathname), stream-decodes `commitment.json` with per-collection count caps and a commitment memory budget before verifying its signature against the authorized export public key, refuses uncommitted/missing/duplicate/non-regular/plaintext-manifest files (enumerated incrementally in bounded `ReadDir(256)` batches) and malformed chain or wrap records, authenticates committed JSON and object chunk files by copying and hashing through bounded trusted staging (in-memory up to 64 KiB, private `0600` temp file with 32 KiB buffer above) before decoding any JSON or processing objects, checks org/export time and chain heads, displays the verified org and export time, enforces shared `sealedexport.MaxObjectNameBytes` / `MaxObjectUIDBytes` (1,024 bytes) on server writes (`putObjectPlanned` / `replaceSubscription` -> `ErrObjectTooLarge`) and export compatibility checks while isolating any pre-existing oversized-identifier object as a bounded problem instead of aborting archive recovery, charges decoded archive structures (`commitment.json`, `manifest.json`, `directory.json`, calendar JSON, retained matched-member state), retained duplicate-detection identifiers, and bounded per-calendar/per-member diagnostics to `MaxMemoryBytes` (streaming and reducing member records, directory chains, and inline calendar objects immediately while releasing phase-scoped chains/wraps and per-calendar identifier/body accounting as each phase completes, and preserving calendar metadata and bounded problems in `OpenStream` results), streams object chunks and merges calendars one object at a time (`calexport.MergeICSStream`, `OpenStreamRoot`/`OpenStream`) under conservative archive-wide decoded-output (`MaxDecodedOutputBytes`), per-member decoded-output (`MaxMemberDecodedOutputBytes`), live decoded memory (`MaxMemoryBytes`, accounting simultaneously for retained bodies, active parser/VTIMEZONE working set, and output buffer before releasing bodies once merge references are dropped), and byte/count budgets (`DefaultLimits`, `sealedexport.MaxFileBytes` 64 MiB; `export-org` checks compatibility with those defaults before publishing unless `-allow-large` is set, and `kycalendar-open-export` accepts explicit non-negative `-max-*` overrides), opens recovery slot, account keys, group/calendar keys, and parts (`internal/contentkey`, `skeleton.ValidateV2`, with `calendar.LongParams` and panic recovery in `internal/skeleton`, `internal/openexport`, and `internal/calexport`), reports and excludes superseded calendar-key parts, worker-key parts/wraps, and metadata lacking client-authenticated pre-rotation ordering evidence, deduplicates `VTIMEZONE` variants per `TZID` in O(1) by SHA-256 digest with exact byte verification and caps total distinct timezone variants (`calexport.DefaultMaxTimezones` / `ErrLimitExceeded`), writes opened files through pinned `os.Root` directory handles (`O_EXCL`, `0700`/`0600`) with cleanup on mid-stream failure, and lists objects and metadata that do not open (including `RefInbox` and superseded-key entries) in `report.json` and stderr. It is a separate binary because no server build may link a slot opener, and `internal/openexport` is on `TestServerForbiddenImports`' list. The recovery code is read from standard input only, with terminal echo disabled and restored on normal return or `SIGINT`/`SIGTERM` on supported TTY platforms (and interactive character-device input refused on fallback targets). `TestExportSigningKeyGeneratePublicAndRoundTrip`, `TestExportOrgSealedArchiveOpensWithRecoveryCode`, `TestExportOrgDoesNotExposeOtherMembersPlaintextCalendars`, `TestExportOrgSignedCommitmentCatchesReplayAndPrefixRollback`, `TestExportOrgValidatesOpenerCompatibilityAndAllowsExplicitOverride`, `TestExportOrgSharedCalendarMultiMemberCompatibilityRoundTrip`, `TestExportOrgSkeletonOnlyLongLineCompatibilityRoundTrip`, `TestExportOrgSealedDeletedGroupHandover`, `TestExportOrgSealedSnapshotIgnoresConcurrentRotation`, `TestOpenExportRejectsForgedSkeletonOnlyObject`, `TestOpenExportContainsHostileICal`, `TestOpenExportBoundsTimezoneVariants`, `TestOpenRejectsSupersededCalendarKeyPart`, `TestOpenRejectsSupersededWorkerKeyPart`, `TestOpenRejectsSupersededCalendarMetadata`, `TestOpenStreamBoundsRetainedIdentifiersAndDiagnosticsInSubprocess`, `TestOpenBoundsDirectoryMemberAndCalendarMemoryInSubprocess`, `TestOpenCommitmentStreamRejectsOversizedEntryCountInMemoryLimitedSubprocess`, `TestOpenCommitmentReplaySubstitutionOmissionDuplicationAndMalformedRecords`, `TestOpenMultiFileArchiveBomb`, `TestOpenManyMembersExceedArchiveDecodedAndMemoryBudget`, `TestOpenStreamRejectsMergePeakOverMemoryLimit`, `TestMergeICSStreamMatchesMergeICSAndBalancesMemory`, `TestMergeICSStreamTimezoneVariantDedupAndCap`, `TestStreamOpenRejectsOutputInsideInputArchive`, `TestStreamOpenPinsOutputParentBeforeContainmentCheck`, `TestWriteResistsParentSymlinkSwap`, `TestReadRecoveryCodeHidesTerminalEcho`, `TestCommandRestoresTerminalEchoOnSIGINT`, `TestOpenExportCommand`.
- `scripts/check-test-build-tag.sh` (smoke job): the `kye2e` end-to-end and `kyhosted` private hosted build tags appear only in `internal/config/gate_*.go`, `cmd/server/gate_hosted_test.go`, `web/embed_{public,hosted}{,_test}.go` (the hosted binary embeds the Krotri web app), `e2e/`, Markdown and the two check scripts; no `-tags`, `--tags` or `GOFLAGS` in `Makefile`, Dockerfiles, `docker-compose*.yml`, `ci.yml`, `release-image.yml` or `dependency-release.yml` (`git describe --tags` excepted); the tagged build opens multi-tenant startup only under a `.test` issuer (`TestE2EBuild…`); the hosted build runs only multi, only its own issuers and commands, serves the Krotri web app, and not together with `kye2e` (`TestHostedBuild…`); until calendar E2EE phase P8 sets the const `sealedModeComplete`, the hosted binary refuses to start at all, the server and every command (owner decision D2), and the script proves on the built binary that `-ldflags -X` cannot open it and that the `kye2e` binary still starts. `scripts/check-release-image.sh <image>` (the docker job on `kycalendar:ci`; `release-image.yml` before the push and on the pushed digest): `go version -m` of `/app/kycalendar` shows build info and no `kye2e` or `kyhosted` tag, and the image started with a complete multi-tenant configuration exits with `ErrMultiTenantGated`'s message
- `scripts/check-pqc-tls.sh` (smoke job): refuses `CurvePreferences` in non-test Go code and `tlsmlkem` outside tests, Markdown, the script itself and the generated hosted Calendar Wasm module, and runs `TestGuardedClientNegotiatesHybridPQTLS` (`internal/sso/pqtls_test.go`, asserting `X25519MLKEM768` via `ky-primitives/pqtls.RequireHybrid`) under both default and `GODEBUG=fips140=on`.
- Docker image build, container HTTP check, the image's reported version, and `scripts/check-postgres-cutover.sh` (the documented SQLite to PostgreSQL cutover through `docker-compose.yml` with that image, the shipped digest-pinned PostgreSQL 18 on an internal network and `accept-replica-config`; shellcheck-clean, removes everything it made), and `scripts/test-postgres-17-to-18.sh` (17 data from the previous postgres service moves to 18 on the next `up`: rollback, the refusal once 17 ran again and the documented move-again and keep-18 commands, the documented dump clean-up and a rollback after it, rerun, bad dump, fresh install; asserts the pinned images and that `scripts/postgres-17-to-18.sh` is the kit byte for byte)
- Chromium regressions against the built server: production CSP/worker, themes, responsive layout and keyboard navigation and the admin flows (a local group's calendar reaching its member, a new person signing in); the browser job gates publishing. Match the digest-pinned Playwright CI image to `@playwright/test` in `web/package-lock.json`; its preinstalled Chromium and system dependencies keep runner package mirrors off the test path.
- On a push to `main` that passes every job, `publish` pushes the exact image the Docker check ran against (handed over as an artifact, no rebuild) to `ghcr.io/busnes-app/kycalendar:<commit sha>`, attests it and verifies the attestation pinned to this workflow on `main`; `promote` then moves `:latest` to that digest, only at the tip of `main`, and asserts the tag resolves to the attested digest. `docker-compose.yml` names the published image and never builds; source installs add `docker-compose.build.yml` to the `COMPOSE_FILE` chain in `.env` (overlay tags `kycalendar:local`) so every compose command, recovery docs included, uses the local build.

Run the same checks locally with `make ci` (`tidy-check lint test-race test-web smoke`); add `make test-postgres` when a Postgres instance is available.
The PostgreSQL legs also run the replica tests: two `api.Server`s on one database, the
coordination and copy tests in `internal/store`, and `cmd/server`'s real-binary process tests
(`TestReplicaProcessesSurviveFreezeAndStop`, `TestConcurrentFirstStart`) through an in-test
freezable relay (`internal/testdb.Relay`). Every throwaway process sets `PUSH_RELAY_URL=` and
`APNS_RELAY_URL=` to empty strings.
Repeat the full suite with `GODEBUG=fips140=on` (without `-race`, since default legs already run `-race`) against both backends.
CI runs them as `sqlite-fips` and the strong-key step in `postgres`, gated by the required Go checks. The synthetic checker
`python3 docs/check-strong-crypto-compose.py` proves the optional overlay changes
only the process setting across base/build/LAN-DNS/static-IP combinations.

Code scanning is CodeQL from GitHub's default setup (extended suite, no checked-in workflow):
pushes to `main`, pull requests opened against `main`, and weekly. It does not analyse a pull
request whose base is another branch, and the automatic retarget to `main` when that base merges
starts no analysis, so a stacked pull request can merge with a head nothing scanned — the gap
Scorecard's SAST check counts. Give a retargeted pull request a `main` catch-up so default setup
analyses its final head, and confirm with `scripts/check-sast-coverage.sh <pull request>` before
merging; with no argument it audits the window Scorecard samples. Keep default setup and
`scorecard.yml` enabled: neither is replaceable by a checked-in CodeQL workflow, which default
setup refuses to let upload.

#### Calendar, scheduling & removed legacy surface contracts

- Server-side CalDAV (`/dav/`, `/.well-known/caldav`, bare-root redirects, `internal/davbackend`, vendored `third_party/go-webdav`), app passwords (`/api/app-passwords*`, `internal/apppass`), and server-side MCP (`/mcp`, `/agent/skills/kycalendar/SKILL.md`, `internal/agentskill`) are removed across all modes (Option 2 Cleanup-2a, pinned by `TestServerForbiddenImports` and `TestRemovedCalDAVAppPasswordsAndMCPSurfaces`). Historical migrations 1–49 and `app_passwords`/`mcp_events` tables remain intact for schema continuity and `grantTables` cleanup.
- Inherited QR device pairing (`/api/devices/pair/*`, `internal/devices`, header Pair Device) is removed (R27): it minted full sessions and no KyCalendar client uses it. The `device_pairings` table and migrations stay; never edit existing migrations.
- Administrators (`kycalendar.admin`, see Plan 2) are refused (403) on everyday calendar routes: admin identities are not everyday identities.
- VEVENT and VTODO, per calendar: each calendar's component set (VEVENT, VTODO or both, fixed at creation; see `internal/calendar` and `internal/scheduling`).
- Audit records older than 365 days are pruned daily by `cmd/server`, beside the change rows.
- Scheduling is `KYCALENDAR_SCHEDULING`: `true`/`false` force it (PostgreSQL requires one: automatic mode decides per process); unset or empty (Compose's default) is automatic, on exactly when a KyPost link is up when `cmd/server` starts (`StartKyPost` waits up to 5 s for the first KyIdentity lookup and, in automatic mode, asks an unreachable KyIdentity again for up to a minute, since both often start together); anything else fails startup. It is decided once, before serving, and fixed until restart: a link that appears later carries mail but turns scheduling on only at the next start. Owner choice 2026-10-31: auto-pair, scheduling on; the device gate below still decides launch. Off, nothing is planned, queued, or delivered. On, `scheduling.Scheduler` plans iTIP inside every scheduled write and delivers internally (`internal/scheduling/AGENTS.md`). Queued messages count against the writer's storage and the instance cap (507 when they do not fit); finished ones lose their body at once and are pruned after 30 days.
- **External invitations go through KyPost** (`KYCALENDAR_KYPOST_URL`, `_SECRET_FILE`, `_ALLOW_PRIVATE`; `internal/kypost/AGENTS.md`).
  - **The link:** the environment's URL and secret file, which win entirely; with both unset and a live KyIdentity sign-in provider (any source; not when `KY_SSO_ENABLED=false`), KyIdentity's suite directory (`GET /api/suite/peer?client=kypost`, KyIdentity-server `docs/SUITE-DIRECTORY.md`) under KyCalendar's own sign-in client credentials (`internal/api/kypost_link.go`). Looked up hourly, at once when the sign-in provider changes, and no sooner than a minute after KyPost refuses the signature (outbound 401 `bad_signature`, or a bad inbound signature); failures retry from 1 minute doubling to 1 hour. `no_peer`, `unauthorized` or an address breaking `config.KyPostURL` unlink; an unreachable KyIdentity keeps a link it issued to the same issuer and client ID. The secret lives only in memory, never logged, shown or stored. `GET /api/admin/kypost` shows the state on the Sign-in screen.
  - **Outbound:** the outbox hands an external recipient's message to KyPost, signed, as the sender's `{sub, issuer}`.
  - **Out of office:** `POST /api/kypost/out-of-office` (`kypost.ooo.set`, own 60/hour budget) stores KyPost's whole out-of-office state, newest `revision` wins, and keeps one integration-owned `TRANSP:OPAQUE` event; KyCalendar never turns it on itself. Contract: `docs/SUITE-INTEGRATIONS.md` §O.
  - **Inbound:** `POST /api/itip/inbound` and `/api/itip/respond` take only KyPost's signature: 404 while scheduling is off or KyPost unlinked, 401 when the signature is bad, 60 per user per hour.
    - **Inbound needs `dkim_aligned`.** A REPLY changes only that attendee's answer on an event the user organizes. A REQUEST or CANCEL changes only a copy whose organizer is the sender. A new invitation is not written (`pending`), except as the user's standing answer: TENTATIVE while their KyPost out-of-office period asks for it (`applied`).
    - **`respond`** needs the invitation as mailed and is bound to its organizer: it changes only the user's copy of that organizer's event (another organizer's UID is 422). It writes an unseen invitation only with the user's own answer, as a copy that user pays for (so a later CANCEL keeps it cancelled even after a reschedule asked them again), then answers through the scheduled write path, so the organizer gets a REPLY.
  - **Network:** the client is HTTPS only with no redirects. Public addresses only, unless `_ALLOW_PRIVATE`; loopback is always refused. A KyIdentity-provided address obeys the same rule.
- **Video meetings come from KyMessages** (`KYCALENDAR_KYMESSAGES_URL`, `_SECRET_FILE`, `_ALLOW_PRIVATE`, else KyIdentity's `kymessage` peer; contract `docs/SUITE-INTEGRATIONS.md` B; `internal/kymessages/AGENTS.md`, `internal/api/AGENTS.md`). Members only. The organizer's event switch opens a room through a durable per-meeting outbox (`video_meetings`, marked in each object write's transaction); its link lives in the event as `CONFERENCE` plus a final `Join:` description line. Independent of `KYCALENDAR_SCHEDULING`.
- `GET /api/freebusy?users=<emails>&start&end` (`internal/api/freebusy.go`; everyday users, scheduling on, 120 per minute) answers each email's busy times, in start order, from `scheduling.PersonalBusy` (at most 50 people and 62 days). It returns times only; anyone not on this instance is `unknown`.
- Web meetings (`internal/api/meetings.go`): `GET /api/settings` carries `scheduling`. Event views carry `organizer`, `attendees` (email, PARTSTAT), `my_status` for an invited viewer and `cancelled: true` for `STATUS:CANCELLED`. Event create and update take `attendees` (emails; absent keeps, `[]` ends the meeting), written by `itip.SetAttendees` with the caller as organizer (403 `not_organizer` otherwise). `POST /api/events/{cal}/{uid}/rsvp` (`If-Match`, `{partstat, recurrence_id?}`) sets the caller's answer (`itip.SetPartstat`; one occurrence gets an override first) and the scheduler tells the organizer. Both need scheduling on and an email of the user's own (422 `scheduling_off`, `no_address`): `scheduling.Address` gives no calendar user address to an email two active everyday users share. A sender may newly invite `scheduling.InviteLimit` (1000) people an hour (one `security_windows` row per sender, counted in the write's transaction and shared by replicas); re-sending to people already invited is not counted; over it the write is refused with 429 `invite_limit` (the message says when, in UTC).
- Sync tokens name their calendar's ID, so a token from a deleted calendar recreated at the same path is invalid and the client resyncs. RRULE/RDATE are accepted on VEVENT and VTODO only, never on a nested component.
- Change rows older than 90 days are pruned daily by `cmd/server`; a sync token older than the prune horizon gets `ErrSyncTokenExpired` and the client resyncs.
- Launch deployments that pair through KyIdentity can pin `KYCALENDAR_SCHEDULING=false` if they want scheduling kept off while automatic mode would enable it.

- Internal delivered invitations spend the sender's object/byte quota until an authenticated attendee changes their own answer, then that responding attendee's (including a copy in a group calendar). The store atomically exchanges the pending queue reservation for the copy and enforces the charge on every rewrite. Hourly invitation controls retain 1000 new invitees and add 64 MiB of internal REQUEST recipient bodies per sender, including updates; both commit with enqueue (the invite count in `security_windows`, on database time, shared by replicas) and survive restart; 429 says when sending can resume. Existing untracked copies acquire charge metadata on their next REQUEST delivery; no retrospective attribution is inferred from client-editable ICS.

- Owner Q12 A: admitted organizer meetings reserve sender and instance capacity for their full cancellation notices, reducing ordinary usable space. Updates replace the reservation; cancellation converts it to unchanged queued CANCEL work, and ended/deleted liability is reclaimed. No minimal-CANCEL wire variant or immediate internal delivery is introduced. Untracked historical attribution remains Q11.

#### Plan 2 access contracts

- Administrator = the KyIdentity app role `kycalendar.admin`, exact match, read from the ID token's `roles` at every login through the `kyidentity` provider (an `oidc` provider's logins are never administrators) and from SCIM `roles`. The global `role` claim and the webhook's `role` never grant it. A change revokes the user's sessions, MFA challenges, device pairings and app passwords in the same transaction as the write, row first, on every path (login `SetSSORole`, SCIM `UpdateSCIMUser`, webhook `RevokeSSOUser`), so a failure never leaves access the IdP removed and never grants access that was not written (SCIM writes only the access it changes; a removal always lands; a grant lands only if nothing changed the account since SCIM read it, otherwise SCIM is asked to retry: a deactivation or demotion commits with its revocation in its own transaction even when the rest of the request then fails, an activation or promotion commits only together with the profile write and only while the stored role and status both still equal what SCIM read, else 412, and a request that does not change role or status never writes them, so it cannot undo a concurrent deactivation or demotion), no session ever runs under the new role, and an app-password issuance in flight (which holds the same row) either commits first and is purged or finds its session gone. The webhook cannot see app roles, so it revokes a stored admin's sessions on every directory update and the role is re-proven at the next sign-in. The webhook only takes access away: it never sets an existing account active, whatever status the payload carries. Every SSO account records the sign-in binding it was provisioned under (`users.sso_issuer`, `<kind> <issuer>`); a login through any other binding, or onto a row with none, is refused 403 and never restamps it (only the audited admin reattach does, below), so re-activation (SCIM) after an issuer change cannot hand the row to a colliding `sub`. The directory webhook ignores, and SCIM create never adopts (409), a row of another binding. Local accounts get their role from `init-admin` or the People screen and keep it.
- Signing out of the sign-in provider ends the matching sessions here: `POST /api/sso/kysignon/backchannel-logout` takes the provider's OpenID Connect Back-Channel Logout token and ends that login's sessions (`sid`, fenced against an in-flight callback) or the subject's logins whose ID token predates the logout (`sub` only, fenced by provider and subject so an in-flight callback, even a first login, cannot complete). SSO sessions are dated by the ID token's `iat`. App passwords and MCP tokens are not sessions and stay. Upgrading signs every SSO user out once (migration 20): their older sessions carry no sid, so no logout could reach them. Contract: `internal/api/AGENTS.md`.
- Roles are decided only by `internal/access.Resolve`: owner on personal calendars; the highest of `reader`/`editor`/`manager` across the user's groups on group calendars; `None` for administrators everywhere.
- A group calendar is `owner_kind = 'group'` with `owner_id` = its own ID, so it survives the deletion of any KyIdentity group. Its grants cascade with the group. Its CalDAV segment in each member's home is `_<calendar-id>`.
- A caller who cannot read a calendar gets 404 on every API and CalDAV route; one who can read but lacks the role gets 403.
- Deleting a group calendar requires a sign-in younger than 10 minutes (403 `reauth_required` otherwise). The delete runs on a detached context and is tracked for shutdown.
- Suite groups (contract `docs/SUITE-INTEGRATIONS.md` S; KyIdentity-server `docs/SUITE-DIRECTORY.md`): `Server.SyncSuiteGroups` polls KyIdentity's `GET /api/suite/groups` at start and every 60 s while the live provider is KyIdentity and gives each suite group one group calendar keyed on its KyIdentity ID only (`suite_group_calendars`), members in a `suite`-source local group granted `editor` (reconcile puts any other role back). A failed list changes nothing; absence never archives. Archived: members removed, calendar read-only (`Calendar.Archived`, `ErrReadOnly` on every write path), kept. Reconcile never deletes; logs carry IDs and counts only.
- `internal/api/authz_matrix_test.go` covers every registered route and every CalDAV operation for anonymous, owner, reader, editor, manager, non-member, admin and deactivated callers, and fails when a route has no row.

#### Plan 3 recurrence and event API contracts

- Recurrence is `internal/calendar.Expand` over `rrule-go`; go-ical decodes and encodes only (its `RecurrenceSet` drops RDATE and fails on EXDATE lists and non-IANA TZIDs). TZIDs resolve through `calendar.ResolveZone`: IANA, CLDR Windows names (release-48-2, generated and hash-pinned), Mozilla paths; unresolved zones show in UTC and are flagged.
- Expansion is bounded: one iteration budget shared per object, at most 10 masters, UNTIL clamped, wall-time skip-ahead (less the event's length) guarded against DST gaps. A master that exhausts the budget, and BYSETPOS/BYWEEKNO/ordinal rules that never match (a two-year-template day check plus an `rrule-go` probe), show only DTSTART, flagged partial; one object never fails the view. A date or floating UNTIL is read in DTSTART's zone; a UTC UNTIL on an all-day series by its UTC date.
- One write path: every JSON event write calls `scheduling.Write`, which refuses objects over `calendar.MaxObjectSize` (`ErrTooLarge`). Web edits are `calendar.NewEvent`/`EditAll`/`EditOne`/`DeleteOne`, which mutate the stored object in place so unknown properties survive. Event text with control characters other than newline and tab, and years outside 1900..9000, are refused.
- `GET /api/events` lists instances in chronological order: the viewer's local day, all-day events first, then start, with UID, occurrence and calendar breaking ties. `GET /api/events` returns at most 5000 instances over at most 400 days within a 2-second expansion budget (422 `too_many_instances`, 400 for a bad range); event `PUT`/`DELETE` require exactly one strong quoted `If-Match` (428 absent, 400 malformed, 412 on conflict).
- Plan 3b builds the FullCalendar UI on this API; Plan 4's interop gate records real client exports.

#### Plan 3b web calendar contracts

- The calendar is the landing page for everyday users and is never shown to administrators. FullCalendar is 6.1.21 across every package.
- Event text renders as text through `linkify`; "all occurrences" edits send `series_start`/`series_end`; dragging a recurring event asks for the scope first. Detail and the CSP `font-src data:` ruling are in `web/AGENTS.md`.
- The browser suite (`web/browser/calendar.spec.mjs`) covers the calendar under the production CSP.

#### Plan 4 backup and restore contracts

- **PostgreSQL replicas** (`docs/RUNNING.md` "PostgreSQL and replicas"; design from ky_server_base PR #121, merged 2026-11-18): replicas share the database and nothing else. Startup guards (`internal/config`), the keyed shared-configuration fingerprint and `accept-replica-config` (`cmd/server/replica.go`), shared rate windows, CAPTCHA spend and KyPost replay (`internal/store/coordination.go`, `internal/api/windows.go`), sign-in and office networks that follow the database (`internal/api/signin_replica.go`, `exempt_networks.go`), `/livez`, `/readyz`, the readiness drain and the 14 s request deadline (`internal/api/lifecycle.go`), and the elected worker (`internal/worker`). Replicas are not database HA; no capacity claim is made. Owner choice O1 (2026-11-18): `KY_CALENDAR_MAX_BYTES_TOTAL` defaults to 40 MiB on PostgreSQL as on SQLite.
- Capsules are made on both drivers. PostgreSQL's database member is `Store.SnapshotToSQLite`: a SQLite file at this build's schema from one `REPEATABLE READ READ ONLY` transaction, every table compared by count and normalized digest, `integrity_check` and `foreign_key_check` passed. Same member, parts and drill. Every run (scheduled, Back up now, CLI `deposit` and `export-capsule`) holds the `backup-run` lock (409 `busy`, CLI exit 1); lock loss cancels the snapshot and the upload. The library's seal and local-copy write are not cancellable mid-call: a documented upstream follow-up, not fenced.
- `kycalendar migrate-postgres [--check] [--source <path>]` copies a stopped SQLite install into an empty PostgreSQL (`KY_MIGRATE_POSTGRES_DSN` or `_FILE`, never argv; `cmd/server/migrate_postgres.go`, `internal/store/migrate_postgres.go`). A PostgreSQL restore is `restore` then `migrate-postgres` (`docs/RESTORE.md` "PostgreSQL"). `scripts/check-postgres-cutover.sh` proves the Compose cutover with the built image.
- Installer-managed deployments are single-server SQLite: `apply-setup` (not `--check`) is refused on PostgreSQL before any write.

- The service name, claimed and sealed, is `kycalendar` (`backup.ServiceName`); `KY_APP_NAME` is display only. The capsule database member `data/kycalendar.db` (`backup.DatabaseMember`) equals the file the default DSN opens, so a restored tree starts on restored data; on SQLite `Collect` refuses a `KY_DB_DSN` that opens any other file.
- Backup variables are `KYCALENDAR_BACKUP_DIR`, `_KEEP`, `_DEPOSIT_INTERVAL`, `_ALLOW_PRIVATE_RECOVERY` and `KYCALENDAR_DNS`; the server refuses the retired `KY_BACKUP_*` names at startup when non-empty, compose included; the retired `KY_DNS` is compose-only and is simply no longer read.
- The drill compares the snapshot's calendar and object counts with the restored database and parses up to 50 objects; messages carry IDs only.
- CLI `deposit`, `export-capsule` and `backup-drill` open through `openForBackup`, which loads the stored installer setup as `runServer` does, so managed capsules carry the installer credentials; `backup-drill` exits 1 when the drill fails (`TestBackupDrillCLIOnManagedInstall`).
- Unpair, pairing, pinning a key and exporting a capsule require a sign-in younger than the step-up window (403 `reauth_required`).
- `restore` runs `ResetAfterRestore` after extraction in one transaction: it deletes sessions, MFA challenges, device pairings and app passwords, the scheduling outbox, the replicas' configuration record and the rate windows, deletes only expired spent CAPTCHA salts and KyPost event IDs (unexpired ones only refuse, so they stay), turns scheduled backups off, writes a new `sync_epoch` (carried in the CalDAV CTag so clients resync), in multi-tenant mode turns every customer org but a tombstone `stale` and drops the org poll cursor so the next poll re-reads from revision 0, and audits `system.restore_reset`. If the reset fails, restore says not to start the server; `kycalendar restore-reset -to <dir>` is idempotent and finishes it. Both refuse a target containing `?` or `#`, which the SQLite DSN would cut.
- Password hashes come back as of the backup and are not forced to change; `docs/RESTORE.md` has the operator reset them with the stack down, before `docker compose up -d`: the accounts the old audit log shows rotated after the capsule, or every local account (administrators first) when the old log is gone.
- The interop gate (spec Testing 6, real-device clients) remains open: an operator step with real devices.

#### Standalone administration contracts

Spec `docs/superpowers/specs/2026-10-07-kycalendar-standalone-admin-design.md`.

- Groups have an owner, `groups.source` (migration 10): `local` (the Groups screen) or `scim`; rows older than migration 10 are `scim`. Admin writes reach local groups only (409 `managed_externally`); SCIM sees, reads and writes only `scim` groups, so a reconciling IdP never renames, empties or deletes a local group. Names are unique ignoring case across both owners; a SCIM create that collides with a local name is a SCIM 409 and sets `scim.ConflictKey(name)`, which the Groups screen flags until the local group is renamed or deleted.
- Group members are active everyday users (409 `admin_member`, `inactive_member`). Membership changes revoke nothing: `access.Resolve` reads membership on every request, so CalDAV clients see the change at their next sync. Deleting a group (step-up) cascades memberships and grants; group calendars stay.
- `requireStepUp` (10 minutes, 403 `reauth_required`) guards every step-up route.
- Audit: `admin.group_create`, `admin.group_rename`, `admin.group_delete` (details `calendars=N`), `admin.group_member_add`, `admin.group_member_remove`; a repeated, idempotent call writes no row. SCIM refusals audit `scim.group.refused` (`reason=name_taken|invalid_member`) and `scim.user.refused` (`reason=other_binding|name_taken|access_changed`), IDs only.
- People: SCIM reaches only `kysignon` and `scim` rows bound to the stored sign-in binding; it never lists, counts, reads or writes a `local`, `oidc` or other-binding account (404, like a local group), a SCIM create never takes a local name in any case (409), and a SCIM group never gains a local member (400). Admin writes reach `local` accounts only (409 `managed_externally`), except Reattach (below) and step-up Enable for a `kysignon` person on the live KyIdentity binding (SCIM stays managed); there is no delete (it would delete the person's calendars) and admins never type passwords. Create and reset return a server-generated temporary password once (`Cache-Control: no-store`), stored only as a hash, with a forced change at first sign-in. Role and status changes revoke sessions, MFA challenges, device pairings and app passwords in the same transaction under the `local-admins` lock: nobody can change their own role or status, promotion included (409 `self`); create, password reset, role, disable and enable recheck the acting admin (active `admin` row, live session) inside the locked transaction, so a write authorised before the actor was demoted or signed out fails 403 `actor_revoked`, and the last active local administrator cannot be demoted or disabled by anyone (409 `last_admin`). Step-up: creating an administrator, reset, role change, disable, enable, reattach. Audit: `admin.user_create`, `admin.user_update`, `admin.user_reset_password`, `admin.user_role`, `admin.user_disable`, `admin.user_enable`; a rename also writes `user.renamed` with the acting admin.
- Reattach (`POST /api/admin/users/{id}/reattach` `{binding}`, step-up) is an admin write on an SSO account: for a `kysignon`, `scim` or `oidc` row the live provider's kind reaches (`sso.AccountProviders`; else 409 `other_provider`) whose `sso_issuer` differs from the live binding, empty included (`needs_reattach` in the People list, with `bound_to` and the list's `signin_binding`). The body names the binding the admin confirmed (missing or empty 400); under the `signinMu` read lock a different live binding is 409 `binding_changed` with no write. Then under the `local-admins` lock it rechecks the acting admin (403 `actor_revoked`), sets `sso_issuer` to the live binding and `status` active and revokes sessions, MFA challenges, device pairings and app passwords; the role is untouched and re-proven at the next sign-in. Status alone stays the IdP's: a row inactive under the live binding was disabled by SCIM or the webhook and is 409 `managed_externally` (use Enable for a live-bound `kysignon` row; SCIM restores `scim` rows). A local account is 409 `local_account`, no live provider 409 `no_signin`; an active row already bound is 200 and audits nothing. Audit `admin.user_reattach` `from="<old>" to="<new>"`. The admin vouches the new provider's account with that subject is the same person.
- Sign-in: admins set the provider (`none`, `kyidentity`, `oidc`), label, issuer, client ID and secret on the Sign-in screen; `KY_KYSIGNON_ISSUER` fixes `kyidentity` and `KY_KYSIGNON_CLIENT_ID`/`_SECRET` apply and lock only beside it (otherwise ignored, so an environment secret never reaches an admin-entered issuer); `KY_KYSIGNON_HMAC_SECRET` alone changes nothing; `KY_SSO_ENABLED=false` stays the kill switch. Every provider configured here needs a client secret (confidential clients only). Saving (step-up) runs discovery, asks the admin to confirm how many previous-provider accounts a provider or issuer change disables, then rechecks the acting admin, disables those accounts and writes the settings in one transaction (issuers compare exactly: a trailing `/` is another issuer), and swaps the live provider with no restart; a failed transaction changes nothing and leaves sign-in closed. The secret is sealed under `crypto.DeriveKey(encryptionKey, "kycalendar:setting:signin_client_secret")`, never returned, and used, at startup or on a blank save, only for the registration it was entered for (kind, exact issuer and client ID, recorded beside it in `signin_client_secret_registration`): an environment change of issuer or client ID closes sign-in until a new secret is entered, and any other save without one is 400. Audit: `admin.signin_test`, `admin.signin_save`, `admin.signin_provider_change`.


#### ICS subscription contracts

Spec `docs/superpowers/specs/2026-10-15-kycalendar-ics-subscriptions-design.md`.

- A user subscribes a personal calendar to a published ICS link (`https://` or `webcal://`, such as an Outlook "Publish a calendar" link). The server refreshes it every 15 minutes (`cmd/server` loop, `internal/feed`) and serves it to the web, CalDAV and MCP.
- Subscribed calendars are read-only for everyone: the store refuses event writes there (`ErrReadOnly`), CalDAV advertises read-only privileges, events are never `editable` and MCP lists them `read_only`. The owner still renames, recolours and deletes the calendar.
- The link is a bearer secret: sealed under a derived key, never returned, logged or audited (only the calendar ID is logged or audited; the owner's own calendar view shows the host).
- The server fetches public addresses only (`feed.RefusePrivate`, checked at dial time on every redirect hop); 10 link tries per user per 15 minutes; 10 subscriptions per user, counted in the calendar cap and the storage quota.

#### Room and equipment contracts

Spec `docs/superpowers/specs/2026-11-15-resource-booking-design.md`. Code says resource; the UI says Room or Equipment.

- Administrators define resources on Rooms and equipment (`GET`/`POST /api/admin/resources`, `PUT /api/admin/resources/{id}`, audited `admin.resource_create`/`admin.resource_update` with kind, enabled, audience and approval only): kind, name (unique ignoring case), location, capacity, tags, who may book (everyone or groups), approval (auto or active everyday approvers), longest booking and days ahead (`internal/resource`). A resource is never deleted; disabling keeps its history. Its calendar user address is `mailto:resource-<id>@kycalendar.invalid`.
- Booking is part of every event write (CalDAV, web, MCP), not of scheduling, so it works with `KYCALENDAR_SCHEDULING` off: `store.settleResources` runs inside `putObjectPlanned` under `calendar-total` and answers each resource attendee of the organizer's object (no ORGANIZER, ORGANIZER the writer, or already booked; a delivered copy never books): ACCEPTED, NEEDS-ACTION (approvers) or DECLINED with a reason, written into the stored bytes (the client's own PARTSTAT is always replaced) and the queued REQUEST bodies. Answers stay while the timing fingerprint is unchanged. Every occurrence to the horizon is checked; any conflict declines the whole series; an accepted series reserves its later occurrences too (`open_after`). Deleting the event or removing the room releases it. The scheduler never queues a message to a resource address.
- Members: `GET /api/resources` (finder: bookable resources, `free` for a time), `GET /api/resources/{id}/busy` (times only, 404 unless bookable, at most 62 days; both 120 per user per minute); approvers: `GET /api/resources/requests` (organizer name and times, never the title) and `POST /api/resources/requests/{id}` (audited `resource.request_accept`/`_decline`). Event bodies take `resources` (IDs the caller may book, or already on the event; absent keeps); views list them as `resources`, never in `attendees`. `GET /api/settings` carries `resource_approver`.

#### CSV import contracts

Spec `docs/superpowers/specs/2026-10-29-kycalendar-csv-import-design.md`.

- A user imports an Outlook or Google Calendar CSV once, into a calendar they can edit events in, or into a new personal calendar created for it (the web deletes that calendar again if the import fails). Imported events are ordinary editable events. Nothing stays linked to the file.
- Rows are written one at a time through the normal event write path (`saveEvent`, so quota and the CalDAV checks apply). The same row imported again has the same UID and is counted as a duplicate, not added twice. A quota or server failure stops the import, and earlier rows stay.

#### Booking page contracts

- Owner direction (2026-11-23): after critical pool/tenancy/isolation/reliability/security and launch gates, qualify the existing booking pages as suite priority 4. The owned booking design's "Hosted booking priority and qualification" section records inventory, remaining tenant/privacy/admission/browser acceptance and distinct product choices; read it before booking work. Planning is not hosted readiness or authorization to enable scheduling, change URLs/sharing, or add polls/group booking. The suite excludes first-party password-manager work; compatibility is enough and new integration is optional. VPN/AI have no new work.

Spec `docs/superpowers/specs/2026-11-15-booking-page-design.md`.

- Off by default: the admin switch "Allow booking pages" (Server settings, setting `booking_pages_allowed`, step-up, audited `admin.booking_pages`) cannot be turned on while scheduling is off or KyPost is unpaired (409 `scheduling_off`, `kypost_unpaired`). Available only while all three hold; otherwise every `/api/book/*` route is 404, like an unknown slug. A member also needs an email of their own and a KyIdentity binding.
- A member's booking types (at most 20) live at `/book/<32 hex>`; rotating the slug or turning the type off kills the old link at once. The public page shows the member's display name, the type's title and length, and free slot instants only.
- A visitor's hold lasts 15 minutes and is mailed from the member's mailbox through KyPost (`Scheduler.KyPost`, the external-invitation sender) with no visitor-written text. The booking exists only after the visitor presses Confirm on the mailed link (a POST; tokens ride in the URL fragment, SHA-256 stored). It is then an ordinary event written as the member through the scheduled path, so the booker gets a normal invitation with a manage link (cancel, reschedule).
- Hold, confirm and reschedule recheck the member's events and open holds inside one transaction under `calendar-total`; holds and bookings never overlap. Limits: 5 holds per IP per 15 minutes, 20 per type per hour, 2 open holds per address. Expired holds and bookings ended 30 days ago are pruned every minute (`api.PruneBookings`).
- Public POSTs need the pre-session CSRF token from every client and refuse cross-site requests.
- A type may add a KyMessages meeting room (`meeting_room`, only while `meetingsFor` the member; an existing room survives edits): the confirmed booking's event is written with the meeting switch on (wave 1 PUT), the booker joins only through the wave 2 guest line in their own copy, and `davbackend.sendExternal` strips the member-only CONFERENCE and `Join:` line from a booking's mail to anyone outside, so with `guests_off`/`guests_unsupported` the invitation says nothing about joining.

#### Tasks contracts

Spec `docs/superpowers/specs/2026-11-15-tasks-design.md` (mapping table, routes, owner questions).

- Tasks are VTODO objects in calendars whose component set holds VTODO; lists are those calendars, group task lists follow the group roles. The web, CalDAV and MCP read the same rows; the event API and event tools ignore tasks.
- Every property maps to RFC 5545 (priority 1/5/9, STATUS with COMPLETED and PERCENT-COMPLETE, DUE, DTSTART, DESCRIPTION, CATEGORIES, `RELATED-TO;RELTYPE=PARENT`, RRULE, VALARM, DTSTART+DURATION when placed). KyCalendar's own markers are `X-KY-ESTIMATE`, `X-KY-REPEAT-FROM:COMPLETION`, `X-KY-HABIT:TRUE` and `X-KY-SOURCE`. A web edit keeps every content line it does not own (`TestInteropFixturesSurviveWebEdits`, fixtures cited in `internal/tasks/testdata/SOURCES.md`).
- Completing a repeating task moves the same VTODO to its next occurrence, as Tasks.org does, keeping the wall-clock time across DST.
- Areas, saved views, the completion log and the search index are KyCalendar-only (migration 32); CalDAV clients see ordinary lists. Free/busy never reads VTODO, so a placed task is never busy.
- Flagged mail (deliverable 2, `docs/superpowers/specs/2026-11-15-kypost-flag-to-task-design.md`): KyPost's signed `kypost.task.flag` makes, updates or completes a task in the user's Inbox list; KyCalendar's `kycalendar.task.state` tells KyPost when such a task is completed, reopened or deleted on the web or over MCP. Neither side echoes the other's change. The user's switch is KyCalendar's (`/api/tasks/prefs`, default on). It needs the KyPost link, so it is off where scheduling is pinned off.
- MCP task tools follow the event tools' scopes and personal-only rule (`internal/api/mcp_tasks.go`); no tool deletes tasks or lists.

#### Installer setup

- Container-local `kycalendar apply-setup` uses `ky.product-setup/1` and private `<DataDir>/installer/setup.sock`; `--check` inspects without migrations, key creation or writes. First setup atomically creates exact issuer/subject accounts, immutable ownership, sign-in binding and audit under the native `local-admins`, then `user-names` locks. Existing identities and sign-in settings are refused. Activation uses the normal graceful restart and drain.
- Installer-owned sign-in and identities remain immutable to standalone writers. Verified KyIdentity tokens must match the assigned subject and `kycalendar.admin` grant; dedicated administrators remain barred from ordinary calendars, app passwords and DAV. Signed directory revisions revoke sessions, MFA, pairings and app passwords without deleting calendar content.
- Read `docs/INSTALLER_SETUP.md` for target credential references, backup restoration and integration gates.

#### Server child DOX index

- [cmd/calendarwasm/AGENTS.md](cmd/calendarwasm/AGENTS.md) owns the client-only Go Wasm bindings for hosted Calendar.

- [internal/config/AGENTS.md](internal/config/AGENTS.md): Configuration management and environment loader.
- [internal/store/AGENTS.md](internal/store/AGENTS.md): Pluggable database abstraction layer (SQLite & PostgreSQL).
- [internal/crypto/AGENTS.md](internal/crypto/AGENTS.md): Cryptographic primitives (AES-256-GCM, HMAC, SHA-256, randomness, PKCE).
- [internal/auth/AGENTS.md](internal/auth/AGENTS.md): Authentication, password policy, sessions, and CAPTCHA (no local MFA: a second factor is KyIdentity's).
- [internal/sso/AGENTS.md](internal/sso/AGENTS.md): Single Sign-On federation (KySignOn, OIDC, SAML 2.0).
- [internal/scim/AGENTS.md](internal/scim/AGENTS.md): SCIM 2.0 user and group provisioning engine.
- [internal/backup/AGENTS.md](internal/backup/AGENTS.md): Product-side adapters over `ky-primitives/recoveryclient`: payload collection, drill checks, settings and sealer glue.
- [internal/testdb/AGENTS.md](internal/testdb/AGENTS.md): Test-only isolated database provisioning (SQLite or PostgreSQL).
- [internal/worker/AGENTS.md](internal/worker/AGENTS.md): The elected runner of scheduled background jobs.
- [internal/access/AGENTS.md](internal/access/AGENTS.md): Pure calendar authorization: the admin app role and the role resolver.
- [internal/api/AGENTS.md](internal/api/AGENTS.md): HTTP REST API endpoints, routing, and middleware.
- [internal/calendar/AGENTS.md](internal/calendar/AGENTS.md): Pure iCalendar validation, indexing bounds and sync tokens.
- [internal/scheduling/AGENTS.md](internal/scheduling/AGENTS.md): Server-side write orchestration, iTIP scheduling, free/busy, out-of-office and meeting presence (zero `go-webdav` imports).
- [internal/itip/AGENTS.md](internal/itip/AGENTS.md): Pure iTIP rules for server-side scheduling: messages, inbound checks, reply merging.
- [internal/kypost/AGENTS.md](internal/kypost/AGENTS.md): The signed KyCalendar and KyPost invitation messages, and KyCalendar's client.
- [internal/kymessages/AGENTS.md](internal/kymessages/AGENTS.md): The signed video meeting requests to KyMessages, and KyCalendar's client.
- [internal/feed/AGENTS.md](internal/feed/AGENTS.md): Published ICS links mirrored into read-only subscribed calendars.
- [internal/clientbooking/AGENTS.md](internal/clientbooking/AGENTS.md): Hosted booking pages' browser half (P6, EE14): seals the hold, event, booker copy and booker mail; the copy key and manage link stay in the browser (WASM-clean; never imported by server packages).
- [internal/clientitip/AGENTS.md](internal/clientitip/AGENTS.md): Client-side E2EE scheduling (P5): recipient classification, the planner, envelopes, completions, replies and fold targets (WASM-clean; never imported by server packages).
- [internal/contentkey/AGENTS.md](internal/contentkey/AGENTS.md): Client-side E2EE format v2 (`KCP2`) keys, signed records, chains, pin store, device lifecycle planners and part formats (WASM-clean; legacy v1 `KCP1` removed).
- [internal/skeleton/AGENTS.md](internal/skeleton/AGENTS.md): Client-side E2EE format v2 readable skeleton allowlist (`ValidateV2`), base container, merge, and `BoundV2` size bound (WASM-clean; legacy v1 removed).
- [internal/csvimport/AGENTS.md](internal/csvimport/AGENTS.md): Outlook and Google Calendar CSV files read into event rows for a one-time import.
- [internal/resource/AGENTS.md](internal/resource/AGENTS.md): Pure rules for rooms and equipment: the definition, its bounds and the resource address.
- [internal/tasks/AGENTS.md](internal/tasks/AGENTS.md): Pure VTODO reading and in-place editing for the Tasks screens and MCP task tools.
- [internal/booking/AGENTS.md](internal/booking/AGENTS.md): Booking pages' pure rules: slot grid, busy scans, visitor text, hold and booked objects.
- [web/AGENTS.md](web/AGENTS.md): React 19 + TypeScript + Vite PWA frontend and KySecurity design system.

`cmd/server` owns startup, shutdown and the scheduled jobs.

- **Start** (`runServer`, `prepareStart`): SQLite holds the `server-instance` flock beside its database for the server's life, so a second server or `migrate-postgres` on the same file is refused (CLI `deposit`, `export-capsule`, `backup-drill`, `restore-reset` and the user commands do not take it). Migrations, the first admin (`bootstrap.go`) and, on PostgreSQL, the replica configuration check run under one `bootstrap` session lock, so concurrent first starts apply each migration once and create one `admin`, and only the replica that created it writes `initial-admin-password`. Then unlocked `snapshot-*` scratch a killed process left is removed and, on PostgreSQL, `recovery.pub` is synchronized from the sealed pin.
- **Scheduled jobs** (`scheduledJobs`) run under `internal/worker`'s election, on one server at a time: daily pruning (changes, audit, outbox, tasks), every 10 minutes expired coordination rows, every minute subscriptions and booking cleanup (separate jobs in multi-tenant mode), the org mirror and then pooled-storage reports (multi-tenant only), suite groups and the backup schedule. Deliveries, meetings and presence (apart), and marked/ambiguous pool refreshes poll every 5 s while they find work, back off to `idlePoll` (1 minute) while they find none, and run at once (never sooner than 5 s after their last run) when a committed write wakes them (`store.Wake`, PostgreSQL `NOTIFY` across replicas through each process's `ListenWakes`; in process on SQLite). A lost wake only delays work by up to a minute. `TestIdleStatementBudget` pins an idle minute of two replicas (statements, pings, new sessions) and fails with the old 5 s intervals. `backupJob` takes the `backup-run` lock and only then reads whether a run is due; a `RunConfig` that cannot be built disables the backup job with `scheduler disabled: ...`, because a run that never stamps its attempt would log and audit the same failure every minute forever. `StartKyPost`, `StartKyMessages`, link lookups, `ListenWakes` and `FollowSignIn` stay per process.
- **Stop** (`gracefulStop`, one tested function): `/readyz` turns 503 and new deposits, drills and exports are refused; the elected work and the detached backup legs are cancelled (`backup.Run` aborts the snapshot or upload, hands the attempt stamp back and returns `backup.ErrInterrupted`, which is audited); PostgreSQL keeps serving for `readinessDrainDelay` (5 s) so a proxy probing every second routes elsewhere; then `httpServer.Shutdown` drains for `shutdownTimeout` (5 s) and `waitForBackupWork` waits, under one `backupWaitTimeout` context (10 s), for the worker and every detached handler at once, so the receipt, key pin and audit writes land before `srv.Close()` stops the rotating IP hasher and the store closes. PostgreSQL's budget is 20 s and SQLite's 15 s, inside Kubernetes' default 30 s grace and `docker-compose.yml`'s `stop_grace_period` (30 s); `TestShutdownBudgetFitsTheGracePeriods` keeps them in step and `TestGracefulStopDrainsBeforeClosing` pins the order on a real listener. Past the deadline the work is abandoned with a log line rather than killed silently.

The KyRecovery wire contract is `kyrecovery-server/zero_code_pairing_handoff_spec.md` (v2.0.0, sealed-capsule deposit); the product half is `ky-primitives/recoveryclient`, wired through `internal/backup` and `internal/api` so every server built on this base inherits it. Operator documents: `docs/RECOVERY.md` (disaster recovery and every `KYCALENDAR_BACKUP_*` variable) and `docs/RUNNING.md` (deployment and the LAN DNS override) and `docs/RESTORE.md` (the restore runbook, proven against a scratch 2-of-3 kit).

## Operator documentation

`INSTALL.md` is the root-owned standalone entry point. When installation prerequisites, bootstrap, persistence or verification change, update it together with `README.md` and the linked operator guides.


## README and topic guides

`CONTRIBUTING.md` holds the contribution process, test policy and coding standard; change it with the CI step it names. `docs/ASSURANCE-CASE.md` and `docs/VERIFYING-RELEASES.md` make claims about the code and the release workflow; a change that moves a trust boundary, a security requirement, the image build or its attestation identity updates them in the same change.

Keep `README.md` as the concise product overview and navigation. Detailed procedures live in `docs/RUNNING.md`, `docs/ACCOUNTS-AND-GROUPS.md`, `docs/CLIENTS.md`, `docs/RECOVERY.md`. Update the owning topic guide and preserve README links when a procedure changes. Commands in these guides run from the repository root.

## Key strength and TLS configuration

`docs/STRONG-CRYPTO.md` owns the supported process/edge configuration, per-boundary
key rules and migration. Preserve the database, encryption/recovery keys, sealed
credentials and all existing Compose overlays. Stored TOTP columns are kept
unused (local MFA was removed). SSO owns verifier-matched JWKS parsing and configured direct HTTPS
flows; retain signature/claim/replay and destination checks. Update the nearest
SSO/config/auth/crypto contracts when these boundaries change.

## Release notes

- `CHANGELOG.md` owns pending application release notes and upgrade impact. A version bump alone does not publish a release.
