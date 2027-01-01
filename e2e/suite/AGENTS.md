# Suite end-to-end harness

## Purpose
Drives the cross-app multi-tenant end-to-end run, the tenancy spec's last gate
(`docs/superpowers/specs/2026-11-24-multi-tenant-e2e-design.md`). Its own Go module (E1): it imports
no KyCalendar package and adds nothing to the product's `go.mod`, so it can move to its own
repository as a copy.

## Ownership
- `apps.lock`: `<app> <https://github.com/Busnes-app/<repo>.git> <full SHA>` per line. Pin only a
  commit whose `kye2e` gate has merged. A KyCalendar with `setMailbox` needs a KyIdentity that sends `mailbox_address`
  to it, or the scenarios have no addresses to invite. Pinned: KyCalendar, KyIdentity, KyMessages, KyPost, KyNotes, KyDrive.
- `images/<app>.Dockerfile`: builds the pinned commit with `-tags kye2e` into the local image
  `kye2e/<app>:<sha>`. No app's own Dockerfile changes; the release image is the app's own
  Dockerfile at the same commit (`kye2e-release/<app>:<sha>`). Nothing is pushed. KyPost's
  release image is built with `INSTALL_OLLAMA=false`, and its kye2e image is that release image
  with only `kypost-server` replaced by the tagged build. A docker-container builder uses the
  local OCI layout because it cannot read the daemon's images. The harness reads the layout's
  image digest from Buildx metadata and uses it in both `FROM release@sha256:${RELEASE_SHA256}`
  and the named context. Scorecard recognizes the digest in the `FROM` reference. KyNotes commits
  `internal/web/dist`, so its kye2e image is a plain tagged build on the app's distroless runtime.
- `compose/compose.yml`: the topology. `front` has a fixed address, which is KyIdentity's `TRUSTED_PROXY_CIDRS`; two runs on one machine need different `E2E_NET` prefixes. Every service sets `mem_limit` and an equal
  `memswap_limit`, together at most 5 GiB (dockerd's containers are outside any `kslot` scope);
  the driver refuses otherwise. Three random loopback ports are published for the driver and
  nothing else: `front` (Caddy), which serves `id`, `cal-x`, `cal-y`, `messages`, `post`, `notes` and
  `s3.e2e.test` over TLS from a CA the driver makes per run (apps trust it through
  `SSL_CERT_FILE`); KyIdentity's platform API; and the `mail` sink's API (Mailpit, STARTTLS,
  alias `smtp.e2e.test`). Compose mounts secrets root-owned and world-readable, so services that
  want private key files copy them at start. Caddy keeps a browser on one X replica for OIDC
  because the pinned KyCalendar signs nonces with a process-local key. PostgreSQL serves TLS
  from the run's CA with bounded keepalives, because KyPost's table mode requires
  `sslmode=verify-full`; the other apps connect without TLS as before. KyPost runs live in
  table-backed `multi` mode serving both cells (`e2e-1,e2e-2`) with `KYPOST_NATIVE_MAIL=true`,
  message bodies in the versioned `kypost` bucket, native receiving and SMTP off, `PAIRING_SECRET` bound to KyIdentity's
  `suite_webhook` secret, and `sso.json` stored in `kypost_volumes.documents`. `dns` (CoreDNS, a
  fixed address, no published port) answers one name, the TXT proof of `mail.e2e.test`, and only
  KyPost asks it: today's KyPost creates a hosted account only while that proof is in DNS. `s3` is SeaweedFS
  (the image KyCalendar CI pins) behind `https://s3.e2e.test`; the driver creates the versioned
  `kynotes`, `kypost` and `kycalendar` buckets before those apps start. KyNotes runs live in `multi` mode serving cell `e2e-1`
  (`KY_CELLS`) on PostgreSQL and that bucket, its SSO client and
  directory poll fixed by the environment, native archives off.
- `smoke_test.go`: `start` brings one install up (images, KyIdentity's
  fresh PostgreSQL initialization, the bootstrap administrator from `kyidentity bootstrap-admin`'s one-time link, the
  `kycalendar`, `kymessages`, `kypost` and `kynotes` OIDC clients, the buckets, `kycalendar`'s region map `e2e-1` → X,
  `e2e-2` → Y, and the `kypost` `suite_webhook` paired system linked to the `kypost` app
  registry record, and the mail domain claimed and verified over KyPost's administrator API, whose TXT value
  `dns` serves; `claimMailDomain`). `TestSmoke`, one row per app in `targets`: each pinned `kye2e` image starts
  in multi mode against the `.test` issuer (KyCalendar X as two replicas on one database in cell
  `e2e-1`, Y in `e2e-2`; KyIdentity; KyMessages serving both cells; KyPost serving both cells
  over HTTPS; KyNotes in `e2e-1`), the release image at the same commit refuses at the last gate, and the test image
  refuses a non-`.test` issuer (checked at startup for KyCalendar, KyIdentity, KyMessages, KyNotes, and
  at runtime via `kypost_volumes.documents` `sso.json` for KyPost).
- `kyidentity_test.go`: the driver's browser, one cookie jar per person over https through
  `front`, with each app's CSRF double submit, KyIdentity sign-in and step-up.
- `passkey_test.go`: a software passkey for each person. KyIdentity restricts administrators and
  every member of a hosted organization until they have a second factor, so `signIn` enrolls one on
  the first sign-in, and later sign-ins and step-ups use it. The driver makes P-256 keys; a passkey
  Chromium made for a newcomer can be ML-DSA-65, and the driver signs with either.
- `opaque_test.go`: the client half of KyIdentity's OPAQUE password registration, sign-in and
  step-up. KyIdentity takes no passwords. `github.com/bytemare/opaque` stays at the version the
  pinned KyIdentity uses; the key stretching setting is cheap because the server never checks it.
  `authPost` waits, bounded, while KyIdentity's rate limits answer 429.
- `kynotes_test.go`: KyNotes helpers. `notesWrite` makes a member's notebook, page, S3 attachment,
  sealed and page share links and a paired device through KyNotes' API. KyNotes encrypts in the
  client, so the driver stores the notebook's key envelope with SQL, as KyNotes' own tests do
  (`keyForTest`); a documented shortcut, like S7's. `notesOrgRows` reads every `org_id` column.
- `phone_test.go`: `phone`, the Android apps' native sign-in (PKCE, a KyIdentity login of its own, the
  App Link's code: `phoneCode`, which Drive's phone shares), and `answers`, what each of a person's credentials gets. `credentials` fails at once when the step
  that makes the KyNotes data failed, so no scenario asks with empty IDs. The clients are registered
  with the back-channel logout and App Link addresses the hosted cell uses (ky-kubernetes `cell/apps/idp.py`).
- `mail_test.go`: KyPost requests that need a fresh confirmation (`confirmed`): claiming and verifying the
  mail domain as the staff administrator, as the hosted service does (`kypost-server apply-setup` refuses
  installs that keep their settings in PostgreSQL), and making an API token.
  `staffAtKyPost` first gives the staff administrator KyPost and its `kypost.admin` role.
- `browser_test.go`: `visit`, one person's visit to the hosted Calendar. The kye2e server can't carry the
  hosted web app (KyCalendar refuses kye2e with kyhosted), so `calendar-web` serves the pinned commit's
  own beside it and `front` sends it every page. `calendar-web` and `browser` are in the `browser` profile:
  started in S3 only, 48 MiB and 1 GiB on top of the 5 GiB `checkMemory` allows, and no two visits at once.
  The script finds controls by role and name; a failed visit prints what the page showed and leaves
  a screenshot in `artifacts/`, without keys, typed text or tokens. It uses each person's passkey, whose
  counter rises from then on. The driver's own sign-ins use the key stretching KyIdentity asks for (`ksf`), so both sign
  in with the same password, and the kye2e KyIdentity image builds the WebAssembly its keyring pages load.
- `drive_test.go`: S5, and `startDrive`, which adds KyDrive (cell `e2e-1`) and the witness its encrypted workspaces need
  while the suite runs (profile `drive`, 560 MiB on top of `checkMemory`'s 5 GiB). It makes the keys with the witness
  program itself, registers the client and the directory connection as a second staff administrator (`secondAdmin`:
  KyIdentity limits one account's password confirmations) through `lateApp`, which `startVault` shares, and turns the app on for orgs A and B. A hosted KyIdentity gives an app
  that comes later to nobody who exists already, and refuses `access-policy`, so the driver gives it to each of
  their people (`assign`). It then waits for KyDrive's first storage grant for each org (KyDrive, like KyNotes, refuses writes until the pool answers), so S5's upload doesn't race the cold pool, and for their public links (`awaitPublicLinks`). S7's first KyNotes write after S6's resume doesn't wait: one 503 with
  `Retry-After` is retried once, and a 413 fails (`afterResume`). S6 saves a page from the moment of the resume (`savesFromResume`): 200 or that 503, never 413. KyDrive and the witness run as the user who runs
  the suite: they accept only key files and folders that are that user's alone.
- `public_links_test.go`: KyNotes and KyDrive allow public links from a week after an org's first payment. The driver
  reports one, eight days old, for A and B through KyIdentity's platform API, as billing does; C and D never pay.
  `awaitPublicLinks` waits until an app itself says that an org may make links, before the first one, and names the app
  that never does; `noPublicLink` expects both to refuse org D with exactly 403 `public_links_off`.
- `staff_role_test.go`: `staffByRole`, KyDrive's and KyNotes' administrators: only somebody of the staff organization
  with the role `kydrive.admin` or `kynotes.admin` in KyIdentity, each change behind a confirmation, and refused once
  the role or their sessions are gone; password routes answer 404. `delivered`, deferred by every scenario, fails when a message from
  KyIdentity to an app is still open; `newOrgWhileRunning` turns KyDrive on for an organization it never heard of and gives it to its people;
  `factorsReset` resets a person's second factors and expects every app to take the message and to let them in after a
  disable and enable, and after a suspension. `linkDrive` (`drive_test.go`) signs a
  person in to Drive's Android app, whose link only reads and which S8 expects to be wiped; `noDriveCode` expects exactly
  403 `program_not_supported` for the code that would link a program that can write.
- `newcomer.sh`, `NEWCOMER.md`, `images/browser/newcomer.mjs`, `newcomer_test.go`: the run as two brand-new people,
  from the first page to a second sign-in in a fresh browser. The script does only what a page tells the person, writes
  PASS, FAIL, NOT RUN or SKIPPED per step with a screenshot, and notes every place where nothing on the page helped (`stuck`).
  A step that was not run is never a pass: exit 1 on a failure, 2 when something was not run, else 0. SKIPPED (`Expected`)
  is only for what the service is known not to offer; the step must check that reason itself, or fail.
  Addresses and accounts come from `NEWCOMER_*`, never from the repository; passwords, passkeys and recovery codes stay in the
  state volume and out of the report. The apps hear of the org before the run (`appsKnow`), and of each person only
  once they have signed up, from KyIdentity's own message (`peopleArrived`). `newcomer.sh` runs it against a real install, `newcomer.sh rehearse` against this
  suite's (`TestNewcomer`, only with `E2E_NEWCOMER`; not part of `run.sh`). `E2E_HOLD=<file>` keeps the install
  while that file exists, and touching `<file>.go` runs the script again with two new people. `E2E_BILLING_COMPOSE` names a
  compose file from outside this public repository that adds a billing service (profile `billing`, `startBilling`); without
  it the trial and members pages are NOT RUN. `E2E_VAULT_COMPOSE` does the same for KyVault (profile `vault`, `startVault`);
  without it the Vault steps are NOT RUN. `E2E_AGREEMENT=required` fails the run when the trial page has no box for the
  agreement (`agree` in the script, which takes either page). `E2E_BROWSER_MEMORY` sets the browser's memory.
- `tree_test.go`: unit test (no Docker) of `orgPrefixes`, the `fs.tree` parser behind
  `s3OrgFiles`, on a listing captured from the pinned SeaweedFS (`testdata/`).
- `scenarios_test.go`: `TestScenarios`, covering S1–S3, S6, and S7 of the design across all
  five apps. Runs today: platform mail set by the deployment (`KYIDENTITY_HOSTED_SMTP_FILE`), the suite mail domain over the admin API, two
  platform tokens from KyIdentity's CLI (billing `orgs:*`, portal `members:*`; a member write also
  carries the holder's access token for the `portal` client, `portalToken`), orgs A, B
  (`e2e-1`) and C (`e2e-2`) with holders a1, b1, c1 and member a2, each with a mailbox address
  on `mail.e2e.test`; activation from the mailed link and password sign-in (E8), with one cookie
  jar per person reused for their app sign-ins. The staff administrator is refused at X with `access_denied`: their org doesn't have it.
  The orgs are created with their apps (`appsOn`), so KyIdentity itself gives them to the holder and to each new
  member; only KyDrive, which comes later, is given by the driver. The scenario resyncs the `kypost` paired system so KyIdentity delivers directory webhooks to KyPost, and
  exercises:
  - **S1–S3**: two orgs and cell routing across KyCalendar X/Y, KyMessages, and KyPost.
  - **S3**: a1 makes, sees and deletes an event in the hosted Calendar with Chromium
    (`browser_test.go`, `images/browser/visit.mjs`): the shipped web apps and their WebAssembly, KyIdentity's
    keyring page included. a2 sees a1 busy in that hour, b1 (another org) learns nothing, a2's own
    calendar doesn't show it, and a dump of KyCalendar's database doesn't hold the title. Step `again`: a1 signs
    out at KyIdentity and signs in to the Calendar with the ended session's cookie still there. Inviting
    people and meeting rooms are `NOT RUN`: the pinned hosted web app refuses them.
  - **S4**: mail between two members in Chromium, encrypted: a1 writes to a2, a2 finds it with the lock, reads it and
    reads it again after a reload; so does a1 with the Sent copy, and a draft survives a reload. b1 sees nothing. KyPost
    stores all three as OpenPGP: the Sent copy and the draft in its database, a2's copy, which a1's browser encrypted,
    as an object under the org's key. Neither the database nor the files hold a readable word. KyPost delivers between
    members itself, so receiving and SMTP stay off. A message to somebody who has not set up encryption
    must be refused.
  - **S5**: encrypted files in Drive with Chromium: a1 uploads a file and gets the same bytes back after a reload; a
    browser without an account opens a1's public link, and no longer once a1 revokes it. a2 and b1 don't see the file.
    Folders for KyIdentity groups are `NOT RUN`.
    No name or content is readable in KyDrive's database or objects. S8 then covers a2's Drive session too.
  - **KyNotes** (S1, S2, isolation, S6, S7): a1, a2 and b1 sign in at KyNotes and c1 (cell `e2e-2`)
    is refused `org_not_active`; KyNotes' storage reports for A and B reach KyIdentity's
    `org_storage` and grow with B's writes, and none is made for C. a1 and b1 each make data;
    neither's session, nor b1's device, reads the other org's page, and b1's notebook list does
    not hold A's. The readable link to one page is gone (KyNotes 3db4f3de): its route answers 405 to
    the owner and to another org. S7: KyNotes purges B: after its purge fence is moved past the late-PUT
    window, no `org_id` column names B but `erased_subjects` (b1's subject, kept so a restore
    re-erases), no object key holds `orgs/<B>/` (bare or after `cells/<cell>/`), KyIdentity holds no usage for B from KyNotes,
    b1's account, notebook, page, attachment, sealed link, linked device and phone, each counted
    before the deletion, are gone, b1's phones are told to erase on both endpoints their app asks
    (`erased`; never while the deletion is only scheduled or the org suspended, `kept`) and a wrong
    secret gets a plain 401, B's credentials are refused, and A's notebook and objects are intact.
  - **S8 (a member disabled and enabled)**, before S6: the account holder disables a2 over the platform API.
    Within seconds every app refuses a2's browser, phone and KyPost API token, the phones hear their
    erasing answer on both endpoints (Drive's on its one: exactly 401 `device_revoked` with `wipe`), and a1 works on. Enabled again, a2 signs in everywhere, the old
    sign-ins stay ended, and a phone that was off meanwhile must not be told to erase
    (a known limit in all but KyNotes). A phone a2 had signed out themselves before must still be told to erase.
  - **S6 (org suspension & resume)**: each of a1 and b1 holds a browser session at all four apps, a
    phone (`phone_test.go`) at each, a KyPost API token, and KyNotes' linked device and sealed
    link. While org B is suspended every app answers b1's exactly 403 `org_not_active` and the sealed
    link is 404; after the resume all work again (`paused`). An app that hears of KyIdentity's logout
    before the suspension may say the sign-in expired; "revoked" always fails, since phones erase on it.
    B is suspended for payment, so its holder b1 can still sign in at KyIdentity, for export only
    (`exportOnly`, `paymentPaused`), and a1's all work.
  - **S7 (org deletion & purge)**: b1 starts account-holder deletion via `POST /api/user/erase`
    (`deletion_scheduled`), checks `export_only` sign-in on KyCalendar X and KyPost (export
    routes allowed, normal mutations refused), advances `orgs.delete_after` in KyIdentity's DB
    to trigger the scheduled erasure tick (documented shortcut — E5), and waits for KyIdentity
    to mark org B `deleted` and KyCalendar X, KyMessages, and KyPost to purge org B's rows
    (verifying KyPost removes `user_orgs` while retaining its opaque `subject_orgs` tombstone
    and orgs A and C stay intact).
  Checks the run cannot make without a database backup, or with receiving and SMTP off, are logged `NOT RUN:`.

## Local Contracts
- Nothing here creates, suspends or deletes an org, or enables an app, by any path but
  KyIdentity's platform API (E5), except KyPost for the staff organization, which only KyIdentity's
  `PUT /api/admin/app-registry/{id}/staff-org` turns on (`staffAtKyPost`), and S7's `orgs.delete_after` timestamp fast-forward to avoid
  waiting out the real deletion grace window. The driver's other SQL writes are two KyNotes time
  and client shortcuts, both named in `kynotes_test.go` or S7: the notebook key envelope a client
  would make, and moving KyNotes' purge fence back past its 20-minute late-PUT window.
- Staff administrators' user names start with `adm_`: a hosted KyIdentity refuses others.
- The driver generates secrets per run. Compose sets `PUSH_RELAY_URL` and `APNS_RELAY_URL` to empty for each test app.
- Keep test files discoverable by default so CodeQL finds the Go package. `enable_test.go`
  opts in with `kye2e`. Every Docker-backed test calls `start`, which skips before setup by default.
- Runs only from `run.sh` and `newcomer.sh rehearse`: on Major `E2E_BUILDER=<memory-capped buildx builder> kslot e2e/suite/run.sh`,
  and in `.github/workflows/suite-e2e.yml` (manual and nightly, never a required check).

## Verification
- `e2e/suite/run.sh` (Docker with compose and buildx, Go, jq; fetches the pinned commits from GitHub). It stops after 75 minutes,
  the workflow's job after 90. Each scenario's result and each image's build time are printed as they finish.
- `scripts/check-test-build-tag.sh` checks untagged package discovery and vets the tagged module and runs its untagged unit tests on every pull request.

## Child DOX Index
None.
