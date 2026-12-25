# Changelog

## Unreleased

- Events and tasks without a time zone, as some .ics files have them, are read in the time zone of the browser.
  Changing the text of such an event no longer moves it or drops the changes made to single dates of a series.
  A single changed date that was imported without its series can be opened, moved, deleted and exported. A
  new repeating task keeps its time of day when the clocks change; one made before keeps the UTC time it has:
  give it a new due time to change that. The task list loads again when a task's form closes. No migration.

- Multi-tenant: while an organisation is due for deletion, its members can sign in and export their
  calendars and tasks. The sign-in opens a page with the export and nothing else; it reads and changes nothing.
  The page names what is not in the file. A browser that signed in before is told that the organisation isn’t active
  here and offers to sign in again. Needs a KyIdentity that brings the existing key to such a sign-in; with
  an older one the page asks to sign in again. No migration and no configuration change.

- Multi-tenant: an outside calendar whose content has not changed is no longer written again at every
  refresh, and the web page starts reading a calendar where it is now instead of from the beginning of its
  history. An outside calendar can be removed again: Unsubscribe in the calendar list, which also removes its events
  and their history. Each one is written once more after the upgrade. One additive migration (67).

- The outside calendars of a person who is disabled, removed or has lost access to KyCalendar are no longer fetched
  or written, nor are those of somebody who became an administrator. The copy stays as it was, also for people it is
  shared with, and the refresh goes on once the person is back.

- Multi-tenant: groups from KyIdentity no longer get a group calendar, because its name would be readable
  to the server. Self-hosted servers keep them. Those that exist stay unchanged until an operator runs
  `kycalendar remove-group-calendars`: it lists them, and with `-confirm` deletes the empty ones.

- Multi-tenant: while booking pages are not available, their settings are not stored either. The ID of a new
  calendar has to be a random UUID, as the web page makes it. Every wait for the database now has an end: at most 5 s
  for a lock and 60 s for a statement, also behind a connection pooler. The server sets these limits itself
  after connecting and needs session pooling, as before. No configuration change.

- Multi-tenant: key records, slots and previous keys have limits: 128 KiB for each, 64 MiB for one account with
  its calendars, and 300 such writes an hour. Taking access away and starting an identity again have
  300 of their own for each device, so a stolen one can't delay its own removal. Other people on a calendar can use
  at most half of its owner's room, and one person at most half of a group's. A calendar can be shared about 750 times, an account's calendars
  together about 2000 times. The page then says that the limit is reached. Changing a key stays possible for
  longer, and taking access away has 32 MiB of its own. The 128 KiB also hold on a self-hosted server. So does
  this: removing a device or a key slot that isn't there is refused.

- Multi-tenant: when KyIdentity deletes a person, their username is free at once, so somebody who comes
  back with a new account can sign in under the old name; until now that was refused. The new account
  starts empty. The deleted person's data and shown name stay as they were. Once KyIdentity says that
  everything of a person is to be deleted, their name, address, inbox and queued messages go first, also
  when the rest can't be deleted yet. A deletion is final: no later update enables that account again.
  Disabling somebody, or turning Calendar off for them, still keeps everything. Usernames that begin with
  `removed:` are reserved for deleted accounts, and neither SCIM nor an administrator can enable one: the
  answer is "The directory deleted this person". No configuration change. Stop every old server first, as
  the next entry says.

- Somebody removed in KyIdentity while they sign in for the first time gets no account any more. KyCalendar
  keeps the removal, with the person's ID there and nothing that names them, until they are enabled again;
  a deletion for good. This also covers the directory webhook of a server without tenants. Two first
  sign-ins at the same moment, or one beside the directory, now give one account, and nobody is told that
  their own username is taken. One additive migration (66). **Stop every old server before the first new one
  starts.** Beside an old one, a removal of somebody without an account can be lost, so that a sign-in under
  way still makes one; a deletion isn't final and leaves the username taken; the deletion of an organisation
  can leave rows of `sso_ended_subjects` behind; and a backup that the old server takes after migration 66
  fails.

- A phone learns that somebody signed it out on purpose: 401 `device_revoked` after a sign-out at
  KyIdentity that gives no other reason, or once the phone was removed in KyCalendar, also when its
  sign-in had already run out. `session_revoked` stays the answer for its own sign-out, a sign-out at any
  other sign-in provider, a changed role, a restore, a switch of the sign-in provider and sign-ins that
  ended before this version. The server keeps a hash of the sign-in's ID, the phone's device ID and when
  the sign-in began with the ended sign-in, and removes them with the account. Upgrade every replica: an
  older one still answers `session_revoked`. One additive migration (65).

- KyCalendar knows KyIdentity's new sign-out reason `access_revoked` and treats it like a sign-out without a
  reason. Each sign-out also keeps the record of the phone's ended sign-in for at least 100 more days, so that
  a phone that was off for long still gets its answer. Update every KyCalendar replica before a KyIdentity that
  sends the new reason. No configuration change and no migration.

- Multi-tenant: a phone learns later that its account was erased, also when its whole organisation was
  deleted: 401 `account_revoked`, from the start of the final deletion on and for 100 days, never while a
  deletion is only scheduled. Between the deletion and that moment it gets 503 and asks again later. The
  server asks KyIdentity once more right before it begins. For the later answer the server keeps the hash of the phone's sign-in and the day, and
  nothing that names a person or an organisation. After `kycalendar purge-org` for an organisation that
  KyIdentity has not reported deleted, phones are only signed out and keep their copy; the command says
  which of the two it was. For one it has reported, the command also asks KyIdentity once more and deletes
  nothing without its answer. Upgrade every replica before deleting an organisation. One additive migration (64).

- Multi-tenant: `GET /readyz` adds `"tenancy_sync":"failing"` once no server has finished reading
  KyIdentity's organisations for five minutes, or none has in the five minutes since this one started. The answer stays 200: everybody can
  still work until 24 hours have passed, so there is time to repair it. Watch for this field. No
  configuration change and no migration.

- Some browsers, such as LibreWolf, hide the time zone, and the calendar then showed and saved times in the
  wrong one without a word. The calendar, the event form and booking pages now say what time it is for the
  page and ask whether that is right. After a "No" they warn and say how to allow the time zone for this
  site. Nothing changes in a browser that names its zone. No migration and no configuration change.

- Multi-tenant: groundwork for inviting colleagues to an event, switched off. A new route stores an event
  with guests together with the messages that tell them, so a guest can't be forgotten: for each one the
  client says whether they are told, or that nothing changed for them. Up to 25 people of the same
  organization, one event at a time, no repeating events yet. The ordinary save and delete routes now
  refuse events that have guests (422 `event_has_guests`), also while invitations are off; an event with
  guests that already exists can't be changed in the browser until it uses the new route. Free/busy
  follows a person's own answer: an invitation they haven't answered shows as tentative, whatever its
  sender wrote into it (also when it says that it takes no time), a declined one as free. While
  invitations are off no invitation goes out by either route, a changed one for an earlier guest included
  (403 `invitations_unavailable`); such an event can still be changed without telling them, or called off. Booking pages
  can't be turned on. New setting `KYCALENDAR_INVITATIONS` (`off` by default, or `plan`), the same on
  every replica; leave it off for now, and never set it to `plan` before every server runs this version. A waiting message
  goes only to the account it was written for, also when its address belongs to someone else by then; for
  an account that is only paused it waits, for up to a day. An invitation is filed only as its organizer's event. Migration 63 adds two columns to the message queue; servers of the
  version before keep working beside it, except that a message without content which such a server queued is
  not delivered (no released app sends one). Single-tenant installs change nothing.

- Multi-tenant, in the browser: calendars and task lists other people share with you open under
  "Shared with you". The first one from a person stays closed until you accept them: you see their
  address and safety number, and nothing of the calendar before that. You are asked only while that
  person really shares it with you, and their address is checked again when you accept. From then on
  a change of their key closes their calendars until you confirm the new number. With view access
  you can only read; with edit access you can add, change and delete events and tasks, but not
  rename or share the calendar. A new event goes to your own calendar unless you pick a shared one;
  without one of your own you choose first. Your own calendars show as soon as they are open. A shared
  one that can't be read, is damaged or doesn't answer in time says so and hides no other; what was read
  of it before stays. One that is no longer shared with you leaves the page when you return to it, or
  within about five minutes. Up to 50
  shared calendars are opened, with a line that says how many are left. Lists to pick
  a calendar from show other people's under their address. Sharing a calendar of your own is
  switched off in the browser until it can also be stopped there, and on the server until the operator
  sets `KYCALENDAR_SHARING=true` (multi-tenant only; 403 `sharing_unavailable`). Until then a group that
  a personal calendar is shared with takes no new members through its signed roster either. Lowering or ending
  access and changing a calendar's key work either way. A new calendar's ID may hold only
  letters, digits, dots, dashes and underscores (422 `invalid_id`). No
  migration; single-tenant installs change nothing.

- Multi-tenant: somebody who is disabled in KyIdentity and enabled again can sign in to KyCalendar again.
  Until now KyCalendar kept the account closed. Calendars, shares, groups, keys and booking pages are as
  they were; every browser, phone and app password of before stays signed out. The newer of the two
  changes decides in whatever order they arrive, and an erased account never comes back,
  nor does one that SCIM ended. One additive migration (62). Somebody who was disabled before this update comes back once KyIdentity disables and
  enables them again. Upgrade every replica: an older one still leaves such an account closed. No
  configuration change.

- Hosted: Settings has an Export page. It makes one zip file with an .ics file for each calendar and
  task list the member owns, and a page to read in any browser. Their own browser opens and packs
  everything, because the server can't read it. The file is not encrypted, and the page says so.
  Anything that couldn't be opened is listed as missing, and calendars other people share are named
  with a note to ask the owner. Each calendar says as of when its contents are: one that changed
  while the export ran is read once more, and later changes are not in the file. Importing the file into an account that still has the same events
  adds them again. No configuration change and no migration.

- Multi-tenant: `kycalendar advance-storage-sequence -all` repairs the storage reports of every
  organization in one step after a database restore. KyIdentity ignores reports numbered lower than
  the last ones it saw, so a restored server could not save anything that needs more space until each
  organization had been repaired by hand. Stop every server on the old database first; nothing runs
  the step automatically. `-org` with `-past` works as before. No configuration or schema change.

- The log of a running server no longer repeats a database error's own text, which can quote the value
  the database refused or the address and user of the database server. It names the kind of failure
  instead, with PostgreSQL's SQLSTATE or SQLite's code. Answers to clients are unchanged.

- A removal or deactivation from KyIdentity applies whatever role the account has here. On an
  installer-managed server, one for an account whose role had been changed here waited until the role
  was repaired, and the account stayed active until then. It now applies at once: the account becomes
  inactive and its sign-ins end. Giving access back still needs the role that setup assigned. A
  removal for an account that is gone is recorded as applied. No configuration or schema change.

- Multi-tenant: a suspended organisation comes back as it was. While it is suspended, its deletion is
  scheduled, or KyCalendar is off for it, its people are refused with 403 `org_not_active` in the
  browser and in the apps, and their sign-ins are kept, so everyone goes on without signing in again
  once it is active. Until now those sign-ins were ended, and an app could not tell this from a
  disabled account. A deleted organisation still ends them, and so does disabling or removing a
  person, also while the organisation is suspended. Sign-out messages and directory updates from
  KyIdentity can now carry the reason (`ky_reason`): `org_not_active` keeps the sign-ins, or ends them as expired when neither the
  organisation nor the person is off here yet, `sign_in_again` ends a sign-in as expired
  instead of revoked, and no reason or an unknown one revokes as before. A person KyCalendar is turned
  off for shows as "Paused" in People; KyIdentity lifts the pause, not an administrator here. Their
  waiting mail, meeting rooms and presence go out afterwards, and their outside calendars keep the
  last copy and are fetched again only then. An administrator signs in again after a pause, as after
  every change KyIdentity reports for them. Upgrade every replica before turning
  KyCalendar off for an organisation, and don't go back to an older image while someone is paused: it
  takes them for disabled. No configuration change.

- `kycalendar-open-export` now also saves the events of a calendar that are sealed under a key it no
  longer uses, such as those from before somebody's access ended. Until now it only listed them as
  problems. They go to a file of their own, `<calendar>.older-key.ics`, and an older name to
  `older_key` in `report.json`, because an archive can't show whether somebody who had access then
  changed them later: check them before importing them. They no longer count as missing, so the
  command exits 0 when nothing else is. What the member holds no key for is listed with its key
  version. No configuration or database changes.

- An app whose sign-in has ended learns whether the account itself has: 401 `account_revoked` while the
  account is disabled or removed. `session_revoked` now means any other end, such as a changed role, and
  `session_expired` a sign-in that ran out. Enabling the account again changes the answer back. A
  switch of the sign-in provider and a restore only sign people out, and while the organisation's
  status is unknown the answer is 503. One additive migration (61); sign-ins that ended before it
  say `session_revoked` or `session_expired`.

- A database that cannot answer during a password sign-in no longer looks like a wrong password. When
  the counter of failed sign-ins could not be reached (PostgreSQL), an existing account was told
  "Invalid credentials", and other steps answered 429, 403 or 500. Each now answers 503
  `unavailable` with `Retry-After`, the same for every name, whether or not the account exists, and
  spends none of the account's ten attempts. Changing a password and the "sign in again" check for
  administrators follow the same rule; a failed session lookup there answered 401. So do single
  sign-on, in the browser (its sign-in page with Try again) and in the app, where preparing the
  account and writing the session answered 500, and KyIdentity's directory deliveries to a
  single-tenant server, which answered 401 or 422; a wrong signature is still 401. A
  delivery is not refused either when the cause is on this server: its own directory record is
  missing or unreadable, the assigned account is gone or was changed here, another account holds the
  name, its credential is unusable, or the delivery didn't arrive whole. That is 503 with
  `Retry-After` too, and the same delivery applies once it is repaired. A disabled account's right
  password now counts as a failed sign-in, like every other name's. A client credential file this
  server cannot read is 503 as well: it was 502 when a sign-in started and 401 when it finished; the
  same sign-in finishes once the file is readable again. The log no longer quotes what the
  sign-in provider answered: it names the HTTP status and the standard OAuth error code. No schema or
  configuration change.

- Multi-tenant: people who are signed in keep working for 24 hours when KyIdentity cannot be
  reached; it was 15 minutes. The limit is the age of KyIdentity's last complete organisation
  answer, on the database's clock, and is the same for web and app sessions, sign-ins, booking pages
  and invitations from KyPost. A suspension KyIdentity makes during such an outage therefore takes
  effect here when it is reachable again, or after 24 hours at the latest; one KyCalendar already
  knows of still applies at once. An answer dated more than 5 minutes ahead of the database's
  clock counts as none, and every poll now stamps with that clock. No schema or configuration
  change.

- Multi-tenant: writes that make an organisation's data grow also go on for 24 hours while
  KyIdentity cannot be reached, up to the last storage ceiling it gave; they stopped after 15
  minutes. The 24 hours count from the last storage report KyIdentity answered, on the database's
  clock, and one dated more than 5 minutes ahead counts as none. A lower or withdrawn ceiling
  applies at once, and a full one still answers 507. After the 24 hours such a write answers 503
  `unavailable` with `Retry-After`, while reading, shrinking and deleting go on. An organisation can
  pass its shared pool a little during an outage.

- Multi-tenant: when KyIdentity cannot be reached for longer than 24 hours, an organisation it
  last reported as active is now unknown rather than stopped. Its people keep their web and app
  sessions; requests, sign-ins, export-only sign-ins, booking pages and a guest's confirm and
  manage links answer 503 `unavailable` with `Retry-After`, and work again once a poll answers. A
  booking page or link that would not work anyway (turned off, an inactive host, a wrong token)
  stays 404. Before, the next request deleted the
  session and the app was told `session_revoked`. The same holds after a restore until the first
  poll answers. KyPost's inbound routes now answer 503 instead of `404 no_user` for such an
  organisation and when the account lookup fails, and KyPost's retry under the same event ID is
  applied rather than answered as a duplicate, so an invitation that arrives during an outage is
  no longer lost. An organisation KyIdentity last reported as suspended, deleted, disabled or
  in another cell still ends its sessions, however old that answer is. No schema or configuration
  change.

- Signing out no longer reports success while the session still works. If the database cannot
  delete the session, `POST /api/auth/logout` now answers 503 "Not signed out yet" and keeps the
  cookies, so trying again really ends it (it used to clear the cookie and answer
  `logged_out: true`, leaving the session valid on the server). A bearer token and a session cookie
  sent together are now both ended, in one statement; before, only the bearer's session ended. The
  web app still clears its keys first, then shows "Not signed out yet" with Try again instead of the
  sign-in page when the server cannot be reached. A CSRF refusal now carries `code: csrf_failed`, so a
  page that lost its `ky_csrf` cookie reads `/api/auth/me` once (which issues it again) and retries.
  A 401 to the sign-out counts as signed out only when `/api/auth/me` then says the browser is
  signed out, so an answer from something in front of the app is not taken for one.
  No schema or configuration change.

- `kycalendar-open-export` no longer loses recovered calendars because of one bad calendar. A
  calendar with more time zone definitions than its limit, or one whose file cannot be written,
  is skipped on its own and listed under `not_recovered` in that member's `report.json` and on
  standard error; the other calendars are still written and each recovered one is printed with its
  file. A calendar whose key chain does not verify is listed there too for a member who holds a key
  for it. A calendar in which some objects or its metadata did not open is kept and marked
  `partly_recovered` with an exact `missing` count. The command exits non-zero if any calendar is
  partly recovered or not recovered. Output names are bounded and portable: IDs longer than
  100 characters are cut and tagged with a hash (as `export-org` does), Windows device names such as
  `CON` or `NUL` get a `_` prefix, and a trailing dot gets a `_`. The recovery code line read from
  standard input is limited to 256 bytes. Object chunks of calendars the code does not open now get
  the same structure checks and object limits as opened ones (an `objects` array, objects with a
  name and UID, none repeated), so a malformed signed chunk is reported as such. Resolving
  older account keys takes linear work in the number of previous-key records. Upgrade impact:
  scripts that ran the opener should treat a non-zero exit as "some calendars not recovered" and
  read `report.json`; no archive format, server, configuration or database changes.

- Work week view: the web calendar's view switch has Work week beside Week, the week's
  time grid from Monday to Friday with the weekend hidden. The page now opens on the view last
  chosen in that browser (`localStorage` `kycalendar.calendarView`); with nothing chosen it keeps
  the week list on phones and Week elsewhere. The README and user manual no longer advertise
  server-side CalDAV or app passwords, which were removed. The release line is 0.6.2. No server,
  configuration or database changes.

- `export-org` reports an export only once it is durable: it syncs every file and folder of the
  finished archive, moves it into place with a rename that never replaces anything at `-out` (even
  an empty folder created meanwhile; `renameat2(RENAME_NOREPLACE)` on Linux, `renamex_np` on macOS),
  and syncs the folder above; elsewhere it first claims `-out` as an empty folder and moves the
  archive onto that claim, so two exports to one name never both succeed. A failed sync is a
  failed export that leaves nothing at `-out`, or says `-out` may still be there if it cannot be
  removed. The syncs run after the database snapshot closes. Time zone definitions per calendar are now a
  limit like the others: `kycalendar-open-export -max-timezones N` raises the default of 1,024, and
  a calendar over it is reported with the exact value that opens it (the definitions still count
  against `-max-memory-bytes`). `export-org` counts the definitions it can see in stored skeletons
  and, past 1,024, refuses unless `-allow-large`, naming the `-max-timezones` value; sealed zone
  names can make more definitions distinct than it sees, which the opener then reports. An event
  whose text has a parameter value over 1 KiB, which current clients never seal, is no longer only
  reported: `kycalendar-open-export` saves it byte for byte in a `.import-by-hand` folder beside its
  calendar file and names that file, to check and import by hand. Before purging an org, keep the
  opener, the public signing key and each member's recovery code apart from the archive, and
  have a member open it once as a test (`docs/CLIENTS.md`). No configuration or database changes.

- Capacity for shared office addresses: the sign-in screen's email step (`POST /api/auth/signin-route`, single-tenant) allowed 20 a minute per address, so an office behind one NAT address was refused on a sign-in wave. It now uses `KY_RATE_LIMIT_SSO_START_PER_MINUTE` (default 300 a minute per address, IPv6 grouped by /64; Compose passes it from `.env`), and office networks keep their shared budget on top. The step only picks between a password and KyIdentity sign-on; password sign-in keeps 20 a minute. The SSO start and callback have no per-address limit and store nothing on the server. The new setting is a shared replica setting (`MergeFingerprint` records it on first start).

- Background load with many organizations: storage reports to KyIdentity now cost a fixed
  number of database statements for each batch of 25 organizations (five to report: one lock, one
  state read, two usage reads, one update, and two more when sponsored cancellation copies exist;
  three to apply the answers), instead of that many for each organization, with the same
  per-organization checks and locks. A replica now keeps as many idle database connections as it
  may open (`KY_DB_MAX_IDLE_CONNS` defaults to `KY_DB_MAX_OPEN_CONNS` instead of 5), so a burst no
  longer reconnects each time, and closes a connection unused for five minutes. Each database
  connection attempt now gives up after 5 seconds unless the DSN sets `connect_timeout`, so one
  attempt the network accepts and never answers no longer holds up every request waiting for a
  connection for about two minutes, and each connection is replaced at its own time between 80%
  and 100% of the connection lifetime (`database.conn_max_lifetime`, 15 minutes by default), so
  connections opened together are not all reopened together. No configuration you set changes,
  and no database changes.

- Sign-in and password change answer 503 `Authentication temporarily unavailable` with
  `Retry-After: 1` when the server is already running its maximum number of password
  derivations, instead of 401. The password was not checked, so the attempt no longer counts
  toward the account's sign-in window (10 per 15 minutes) or the per-user password-change limit
  (5 a minute). Unknown names take the same path. Upgrade impact: clients may see 503 from
  `POST /api/auth/login` and `POST /api/auth/change-password` under load and should retry after
  the `Retry-After` delay. No configuration or database changes.

- Hosted Calendar starts: the hosted gate (`sealedModeComplete`, owner decision D2) is open now that
  the hosted web client has passed review. A hosted build still requires `KYCALENDAR_TENANCY=multi`
  and the hosted issuer. The claims register, clients page and assurance case describe what the
  browser covers today.
- Native Android sign-in (Calendar Android design C-1): hosted `POST /api/sso/kysignon/native/start`
  and `/native/exchange` mint 30-day bearer sessions (14-day idle) for the Calendar app, record a
  fresh-MFA sign-in, answer `session_revoked` or `session_expired` once a session ends, and serve
  the App Link fallback page and `KY_ANDROID_ASSETLINKS_JSON`. Migration 57.

- ky-ui 0.21.1 (`18235c80`): adds shared `account.js` (`accountName`, `storageMeter`, `formatBytes`), `.ky-storage` styles, even app-rail rows, legal-footer layout rules in `shell.css`, `keyring.js` (with lone-surrogate rejection and optional memory-only handoffs), puts each sentence of the update notice on its own line (`update.js` + `shell.css`), drops the redundant local legal-footer CSS shim, and rebuilds both `web/dist` and `web/hosted/dist`.

- End-to-end encryption P8 (export): `kycalendar export-org -org <id> -out <dir> -signing-key <keyfile>`
  (or `KY_EXPORT_SIGNING_KEY_FILE`) no longer refuses a calendar holding sealed content. It writes
  the ciphertext as stored (skeletons, sealed parts, wraps, signed chains and worker keys) under
  `sealed/`, writes no `.ics` for it, records in `manifest.json` that the calendar is sealed, and
  signs a snapshot commitment (`commitment.json`) with a hybrid ML-DSA-65 + Ed25519 export signing
  key. Operators generate and inspect export signing keypairs on their own machine with
  `kycalendar export-signing-key generate -out <keyfile> -pub-out <pubkey-file>` (mode `0600`,
  never logged) and `kycalendar export-signing-key public -in <keyfile> [-out <pubkey-file>]`. A
  member verifies the archive against the authorized export public key and opens their own
  calendars offline with `kycalendar-open-export -in <dir> -out <dir> -export-key <pubkey-file>
  -recovery-code -` (the code is read from standard input; optional `-org <id>`, `-not-before
  <RFC3339>`, and explicit `-max-*` overrides when opening a `-allow-large` export). It is a
  separate command because the server never links code that opens a key slot. It verifies every
  signed record and file digest against the archive's commitment and chains, streams opened
  calendars under archive-wide decoded-output/memory and per-member budgets, and lists any object
  that does not open instead of leaving it out. The hosted gate is unchanged: hosted Calendar still
  waits for the web client.

- End-to-end encryption P6c (hosted meetings): a sealed event can turn its KyMessages room on
  with the sealed write. The room is titled "Meeting", never the event's title, and its link comes
  back into the event as a sealed part marked as written by the meeting service, beside a
  readable room marker; the event's own sealed parts are left as they are.

- End-to-end encryption P6b (hosted booking pages): the visitor's browser seals the name, note,
  event, booker copy and booker mail before anything is sent. KyCalendar stores ciphertext, the
  visitor's email and the times, and never sees the copy key or the manage link. Confirmation
  files the hold's sealed parts unchanged under the hold's key version, even after a rotation.
  A reschedule moves only the readable times. Booker mail is queued sealed for KyPost; KyPost's
  booking-mail route is still to be agreed, so it isn't sent yet. Single-tenant booking pages are
  unchanged.

- End-to-end encryption P6a (hosted mode): a calendar's name and description reach the server
  only as a sealed calendar-level part, and a slug other than the calendar's ID is refused. A
  hosted subscription is created by the client (owner-signed, sealed name) and then subscribed
  with only its ID and link. Every feed refresh is sealed in memory to the calendar's newest key
  version under a fresh worker key and stored as one write; no feed text reaches the database or
  the logs. Object reads return the worker key wraps their parts need. Single-tenant
  subscriptions are unchanged.

- ky-ui 0.19.1: the Krotri operator line now reads "Krotri, built on Ky Technologies." (Krotri is a registered D/B/A), replacing "Krotri is operated by busnes.app LLC. Built on Ky Technologies." The Ky line, the `operator` field and the legal pages are unchanged.
- ky-ui 0.19.0: the brand profiles' slug is now `ky` / `krotri` (was `zentri`); no visible change. The browser legal check now also pins each build's name, brand line and default theme (Busnes for Ky, Heather for Krotri) to ky-launch#11.
- ky-ui 0.18.0: every page ends with the selected build's legal footer. Hosted Krotri
  shows EULA and Privacy Policy links above its operator line; public/self-hosted Ky
  keeps its operator-only text with no Krotri links. The footer shrinks to fit and
  wraps without clipping when text is enlarged, keeping the legal names together.
  No sign-in, payment, calendar data or stable identifier changes.

- The private hosted build (`-tags kyhosted`) now accepts only the Krotri identity provider,
  `https://id.krotri.app` and the qualification cell `https://id.staging.krotri.app`, matching
  KyIdentity. The old Zentri issuers are refused. Public and end-to-end test builds are unchanged.
- The private hosted build (`-tags kyhosted`) now serves **Krotri Calendar**. `npm run build`
  also writes the `KY_BRAND=krotri` build to the committed `web/hosted/dist`, and only a
  `kyhosted` binary embeds it. Public and self-hosted images still embed the Ky `web/dist`.

- Let AES-GCM grow the sealed content buffer instead of calculating its capacity from plaintext length. The content v1 format and existing keys remain unchanged.

- Calendar quota refusals still return HTTP 507. CalDAV adds `X-Ky-Quota-Reason` and the JSON API
  adds `reason` alongside `code: "quota"`. The server logs the limit, usage and added capacity
  without content or identities. The administrator-only (staff-only in hosted mode) `/metrics` endpoint exposes
  `kycalendar_quota_refusals_total` by reason. Quotas and retry behavior are unchanged.

- The brand is now **Krotri** (ky-ui 0.15.0). The web app shows as **Krotri Calendar**,
  and its copy names Krotri Mail, Drive, Chat and Account. The page title and the install
  manifest's `name` and `short_name` are now set at build time from ky-ui's generated
  `brand-build.json`, so a white-label brand config rebrands them too. The phone icon label
  stays "Calendar". Server-sent text, env vars, iCalendar PRODIDs and the image stay Ky.

- **The image is distroless** (`gcr.io/distroless/static-debian12`, 43 MB, from 53 MB). It has no
  shell, `apk`, `cat` or `wget`. `/app/kycalendar healthcheck` checks `/healthz` on loopback and
  is the image's `HEALTHCHECK`. **Upgrade:** a Compose file with the old `wget` health check
  marks the new container unhealthy: change it to `["CMD", "/app/kycalendar", "healthcheck"]`
  as in `docker-compose.yml`, together with the image and never before it (an older image does
  not know the subcommand). `docker exec … sh` and `docker compose exec app cat …` no longer
  work; read the bootstrap password with `sudo cat data/initial-admin-password`. The uid and gid
  (10001), paths, volumes, ports and environment are unchanged, and existing data opens as before.

- Multi-tenant mode: calendar writes no longer wait or fail with "quota exceeded" while an
  organisation's storage grant renews. Self-hosted installs are unaffected.
- Self-hosted sign-in uses KyIdentity's suite email domains. With no readable domain list, the
  password form and manual single sign-on are both available without new configuration. Hosted
  sign-in still goes straight to Krotri Account and uses the suite's shared redirect safeguards.
- Content encryption: the end of an account's transition window now waits for saves in flight
  in its organisation, so nothing saved after the rotation is sealed under the retired key, and
  one account whose rotation fails no longer holds back every account due after it.
- The web app shows as **Zentri Calendar** (ky-ui 0.13.0 brand config, branding spec batch 1):
  the page title, install name, sidebar, sign-in, About and the web copy use the Zentri names
  (Zentri Calendar, Mail, Drive, Chat, Account). The display name no longer follows
  `KY_APP_NAME`. Sign-in ends with the brand line and About's "Developed by Busnes.app" becomes
  it: "Built on Ky Technologies.", or "Operated by busnes.app LLC and built on Ky
  Technologies." when the new `KY_OPERATED_BY_BUSNES` (default false) is set; public
  `/api/settings` reports it as `operated_by_busnes`. Server-sent text, env vars, iCalendar
  PRODIDs and the image stay Ky. CI runs ky-ui's `check-brand.mjs` on `web/`.
- CalDAV: a burst of valid requests from one address (an office behind one NAT) is no longer
  refused or locked out: a request that finds the limit full of requests still in flight waits briefly
  for them, and a refused attempt no longer leaves a count behind. Request XML is
  capped (128 KiB, 32 levels, 4096 elements, 200 resources per multiget), and an answer too large
  to buffer is refused whole with 507 instead of being cut off.
- `export-org` refuses a calendar holding encrypted content instead of exporting unreadable
  skeletons. An export-only sign-in can unlock encrypted calendars for its download, and the
  download is no longer cut off at the 14-second request deadline.
- Group-calendar access lists and removals answer only within the caller's own organisation,
  administrators included.
- PostgreSQL: event writes in one organisation no longer wait on writes in another. Each
  organisation has its own write lock; a single-tenant install keeps its one lock, as before.
  Migration 46 turns `calendar_usage` into a view summing the organisations' usage, so
  `SELECT bytes FROM calendar_usage` still reports the instance total. Multi-tenant mode refuses
  `KY_CALENDAR_MAX_BYTES_TOTAL` (organisation quotas bound it). The encryption sweep now takes a
  calendar's lock before its events, in the same order as a save.
- Multi-tenant mode: an organisation's calendars are bounded by its storage pool (and its own
  per-person quota, if set), not by an install-wide per-person default, so a hosted organisation
  can save up to the storage it has. `KYCALENDAR_S3_PREFIX` (default `kycalendar`) puts backup
  copies under the app's own first key segment, so the suite's apps can share one bucket.
- The bundled `postgres` service is now PostgreSQL 18, pinned by digest. An install that ran 17
  moves its data on the next `docker compose up` by dump and restore, keeping the 17 volume for
  rollback; it needs about twice the data's size free ([PostgreSQL 17 to 18](docs/RUNNING.md#postgresql-17-to-18)).
- After a rollback to PostgreSQL 17, returning to 18 no longer silently starts the older 18: once 17
  has run again, `postgres-17-dump` refuses and names the two ways on (move 17 again, or keep 18).
  The documented clean-up of `upgrade-from-17/` keeps 18 starting and still catches a later rollback.
  `postgres` and the one-shot get two minutes to stop cleanly.
- Groundwork for a future multi-tenant (hosted) mode, with no change to how a self-hosted install
  behaves ([design](docs/superpowers/specs/2026-11-20-tenancy-design.md)).
  - Migration 37 places every existing account, group, calendar, event and audit row in one
    default organisation.
  - It adds database guards so a row can never name a missing organisation or change
    organisation.
  - `KYCALENDAR_TENANCY=multi` now checks everything multi-tenant mode needs and names each
    missing setting (PostgreSQL, `KY_KYSIGNON_ISSUER`, `KY_ENCRYPTION_KEY`, `KYCALENDAR_S3_*`,
    `KYCALENDAR_STAFF_ORG_ID`, `KY_CELLS`), then still refuses to start until the hosted
    end-to-end acceptance passes. `KYCALENDAR_STAFF_ORG_ID` and `KY_CELLS` are refused on a
    single-tenant install.
  - Erasure groundwork hands restored shared personal calendars to an eligible member of the
    same organisation, preserving content and sync state. Audit or slug conflicts keep the data
    for retry with the erased account deactivated; hosted startup remains gated.
  - Migration 40 adds shared storage-pool report/lease state. In gated multi-tenant code,
    expired grants refuse growth while shrinking remains allowed; renewal snapshots cannot
    spend capacity released remotely. Single-tenant storage limits remain unchanged.
  - Migration 41 records early pool-refresh signals with half-grant/shrinking writes and member
    erasure. The elected worker reports marked usage every five seconds and sizes demand from
    recent growth; storage admission and hosted startup remain gated as before.
  - In multi-tenant mode a backup run puts its sealed copy in an S3-compatible bucket
    (`KYCALENDAR_S3_*`, through ky-primitives' shared S3 client) instead of a directory, keeps
    `KYCALENDAR_BACKUP_KEEP` copies there and leaves nothing under `KY_DATA_DIR`. Single-tenant
    backups are unchanged.
  - Migration 42 mirrors each organisation's cell (KyIdentity's `home_region`). A deployment
    with cells serves only organisations of its own cells, on every way in; multi-tenant backup
    copies live under `cells/<cell>/` in the bucket.
  - **Upgrade impact:** the migration adds a column and its checks to the calendar object
    table, which on PostgreSQL validates every row once. Allow for it on a large install.

- PostgreSQL deployments can run as several identical replicas behind a load balancer that
  probes the new `GET /readyz` (`GET /livez` answers whenever the process serves; `/healthz`
  is unchanged). Background work is elected to one replica at a time; rate limits, CAPTCHA
  solutions and KyPost replay records are shared through the database; sign-in and office
  network changes reach every replica within 10 seconds. Replicas are not database high
  availability, and no capacity claim is made ([RUNNING.md](docs/RUNNING.md#postgresql-and-replicas)).
- PostgreSQL makes capsules: a verified SQLite snapshot sealed as before. Restore is the SQLite
  restore then `migrate-postgres` into an empty database. `kycalendar migrate-postgres` moves a
  stopped SQLite install to PostgreSQL, verified row for row.
- Stopping turns `/readyz` to 503 first; PostgreSQL keeps serving 5 more seconds (stop budget
  20 s, inside the 30 s grace). Requests end at 14 seconds with 503 `request_timeout`, except
  the named long routes. A database that cannot answer now gives 503, never a sign-out: the web
  app shows "temporarily unavailable" with Try again, and DAV and MCP clients get 503 with
  `Retry-After`.
- **Upgrade impact (PostgreSQL):**
  - A PostgreSQL start now refuses without an explicit `KY_DB_DSN` (the built-in
    `postgres:postgres` default is gone), `KY_SESSION_SECRET` in every `KY_ENV`,
    `KY_ENCRYPTION_KEY` or an existing `encryption.key` (none is minted), `KYCALENDAR_SCHEDULING`
    set to `true` or `false`, and `KY_DB_MAX_OPEN_CONNS` of at least 4. Each refusal names the
    setting.
  - `KY_CALENDAR_MAX_BYTES_TOTAL` now defaults to 40 MiB on PostgreSQL, as on SQLite (owner
    choice). An install already above 40 MiB must set a higher value before upgrading, or new
    calendar writes answer 507. The cap bounds calendar-object bytes only; it does not guarantee
    that the whole database fits in one capsule (256 MiB). Check with
    `SELECT bytes FROM calendar_usage`.
  - The per-owner default follows it: a tenth, so 4 MiB per user or group calendar instead of
    16 MiB on PostgreSQL. Set `KY_CALENDAR_MAX_BYTES_PER_USER` (or a higher total) to keep more.
  - The first PostgreSQL start records the shared settings; a later start with a different
    shared setting refuses until `accept-replica-config` is run with every replica stopped.
  - Stop every old replica before starting the new version; mixed versions are not supported.
  - `apply-setup` (installer activation) is refused on PostgreSQL; installer-managed deployments
    stay single-server SQLite.
- `docker-compose.yml` passes `KY_DB_DRIVER`, `KY_DB_DSN`, `KY_ENCRYPTION_KEY`,
  `KY_DB_MAX_OPEN_CONNS`, `KY_CALENDAR_MAX_BYTES_TOTAL` and `KY_CALENDAR_MAX_BYTES_PER_USER` from
  `.env`; unset, nothing changes.
- **Upgrade impact (both drivers):** pinning the pinned recovery key again with another k-of-n
  is now refused (409) instead of replacing the split; fixing a mistyped split is the manual
  procedure in RUNNING.md.

## 0.6.1 — pending

- Keep SQLite `v1.62.0` with its upstream-required libc `v1.80.1` and memory `v1.12.1`; defer independent updates of those runtime dependencies.

- Prepare application version `0.6.1` (from `0.6.0`) for the compatible dependency refresh. Rebuild or install the updated application; this version bump requires no additional data, account, key or configuration migration.
