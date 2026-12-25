# Hosted Calendar: the full Calendar UI on sealed data

Status: in progress (task n1216, owner approval 16 Dec 2026, launch blocker). Four pull requests,
each mergeable alone: (a) data interface and read views, (b) editing, (c) tasks, (d) outside
calendars and in-browser import.

## Why

Hosted members saw a stopgap list page (`HostedCalendars.tsx`, `PersonalItems.tsx`) instead of the
Calendar UI self-hosted users have. The self-hosted pages read and write the plaintext
`/api/calendars`, `/api/events` and `/api/tasks` routes, which the hosted build does not mount
(EE1, hosted allowlist). This design puts the same pages on the sealed collections.

## One UI, two data sources

`web/src/calendarData.ts` defines `CalendarData`, the only thing `CalendarPage`,
`CalendarSidebar` and `EventDialog` read and write through (a React context):

| Operation | Self-hosted (`apiCalendarData`) | Hosted (`sealedCalendarData`) |
| --- | --- | --- |
| `listCalendars` | `GET /api/calendars` | `personalCalendars` (signed chains, wraps, sealed names opened in Wasm) |
| `listEvents(start, end, tz, ids)` | `GET /api/events` | per collection: sync opened items, lay each skeleton out with Wasm `expandSkeleton` |
| `listTasks` | `GET /api/tasks` | sealed task lists, filtered and sorted in the browser by the server's rules (`taskFilter.ts`) |
| `createCalendar`, `patchCalendar` | calendar routes | owner-signed create (one kind: events or tasks); a rename seals the name (`PUT …/metadata`); colour stays in the browser |
| `createEvent`, `updateEvent`, `deleteEvent` | event routes | Wasm editor (`clientcore` `NewEvent`/`EditEvent`/`DeleteOccurrence`) on the opened object, sealed `PUT`/`DELETE` with `If-Match` and the parts version |
| `subscribeCalendar`, `refreshSubscription`, `updateSubscriptionLink` | subscription routes | owner-signed create with a sealed name, then the hosted P6 shapes: `POST /api/subscriptions {calendar_id, url}`, `PATCH …/{id} {url}`, `POST /api/calendars/{id}/refresh` |
| `importCSV`, `checkImport` | `POST …/import` | CSV or .ics read in the browser (Wasm `parseImport`), each item through the sealed create |
| `RowActions`, `RowNote` | none | Share, and the key-change review for a closed collection |

An operation a source leaves out hides its control. Self-hosted passes every route unchanged, so
its behaviour is the same; the hosted build lazy-loads `HostedCalendarPage`, which provides the
sealed source. CalDAV stays off in hosted, and there is no two-way Google or Microsoft sync.

## What is sealed where

- The server holds, per object, a readable skeleton (EE3: times, rules, exceptions, status) and
  KCP2 sealed parts (title, notes, location, alarms). The browser lays occurrences out from the
  skeleton alone (`clientcore.ExpandSkeleton`, shared with Android, exported as Wasm
  `expandSkeleton`); titles and notes come from `readPersonalItem`, which opens the parts with the
  collection key in Wasm. Nothing the browser sends carries content.
- Items are cached in memory per collection, keyed by object name, with the collection's sync
  token. A view change asks `GET …/changes?sync_token=` and fetches only changed objects; an
  expired token (410) or a delta over one page reads everything again, taking the head token
  first. The cache belongs to the session's `sealedCalendarData` (one per session,
  `sealedCalendarDataFor`, so it outlives the page's remounts) and is dropped with it; every
  request passes the session guard (revocation epoch, KEK scope, live session) first.
- Calendar colour is this browser's choice (`localStorage` `kycalendar.calendarColors`), never a
  server field. Show/hide stays `kycalendar.hiddenCalendars`.
- The default calendar (from the signed, sealed pins at unlock) lists first. The safety number is
  in Settings → Account.

## Placeholders and closed collections

An object this browser cannot open still has a readable skeleton, so it shows at its time as
"Can't be opened here", read-only, with no content. A collection that cannot be opened lists in
the sidebar with no events and a line saying so; one kept closed by a member's unconfirmed key
change offers "Review key change", which shows `ConfirmKeyChange` for each changed member.

## Editing (PR b)

- The browser builds each change with the same edit engine as the server and Android
  (`clientcore`), on the object it opened, and seals the whole result as one new holder base.
  The skeleton is split again from it, so nothing readable is added.
- Only an object the holder wrote all of is editable. Content that came from elsewhere (a mailed
  invitation, a worker part) would be relabelled as the holder's by a new holder base, so such an
  object stays read-only here.
- Every write names the version it was made from (`If-Match`, `expect_parts_version`); a stale
  view is refused (412) and the dialog says to reopen. A new event takes a fresh UID, kept for a
  retry of the same form after a lost answer, so a retry never adds it twice.
- People, video meetings, rooms and files need a server that reads the event, so the hosted
  dialog offers none and the source refuses them.

## Tasks (PR c)

- The Tasks page reads `TasksData` (`web/src/tasksData.ts`), the same seam as the calendar's. The
  hosted source shares the calendar's item cache: a task is the opened VTODO read by
  `tasks.Read`, the Tasks API's own reader, in Wasm.
- The browser checks a task change with `tasks.ParsePatch`, the boundary check the REST API and
  the Android client core share (`internal/tasks/input.go`, from #356), and edits through
  `clientcore.EditTask`; a create runs `tasks.New` under the draft UID so a retry cannot add it
  twice.
- Filters, search and sorts run in the browser on decrypted tasks (`taskFilter.ts`, the rules of
  `GET /api/tasks`): the server cannot read them.
- Hosted lists offer what needs no server reading: lists, quick add, the form, board, Today and
  Plan, completion (a repeating task moves to its next date as on the server). Inbox, areas,
  saved views, flagged mail, Progress (habits, goals, insights), subtasks, images, file links and
  list delete stay self-hosted.

## Outside calendars and import (PR d)

- **Subscribing** creates an owner-signed events collection with a sealed name, then hands the
  server only its ID and the link (`POST /api/subscriptions {calendar_id, url}`). A link that
  fails to load leaves the new collection empty (there is no sealed calendar delete); trying
  again with the same name reuses it. Change link (`PATCH {url}`) and Refresh use the hosted
  shapes; the link's host, refresh time and last error come from `GET /api/calendars`. The
  owner may rename a subscribed collection (sealed name); its events are read-only.
- **Reading a feed:** the server's refresh seals each feed object as one base under a worker key
  wrapped to the collection's newest key version (EE15), served with `worker_keys`. The browser
  opens such a base only for a collection the list marks subscribed and whose sealed description
  is the holder's marker `kycalendar:outside-calendar` (set when the browser creates the
  collection for a subscription, kept by renames), only when the object is
  that one base labelled `feed`, and only through a served wrap for the part's key version; it
  reads as source `feed`, never the holder's, so it is never edited. Elsewhere a worker part
  opens only as `docs/CONTENT-ENCRYPTION-FORMAT.md` "What a reading client opens" lists. The subscribe form says the server reads the link and its events while
  refreshing.
- **Import** reads the file in the browser (Wasm `parseImport`, at most 1 MiB, at most 5000
  items): a CSV by the self-hosted rules (`csvimport`, the same skip reasons), an .ics split by
  UID with its overrides and named zones, attendees and organizer dropped, each object checked
  as a CalDAV write; an .ics whose items would encode to more than 16 MiB in all (a time zone is
  copied into each item that names it) is refused, and so is one whose items' recurrence checks
  spend more than 2,000,000 rule steps in all or take over 10 seconds. Every item gets a random UID and object
  name, since the server reads UIDs and times. An item already in the calendar is found in the
  browser by its `key`: a CSV row by everything it holds (title, location, notes, all-day and
  UTC series times, as `readPersonalItem` reads an event back), so rows that differ in anything
  are all kept; an .ics item by the SHA-256 of its source form (source UID and content, with a
  fixed DTSTAMP so a fresh export of the same item still matches), which is sealed into the
  object (`X-KYCALENDAR-IMPORT-KEY`) and read back as `import_key`, so two items that share a
  source UID but differ are both kept. An event edited since no longer matches its CSV row. Each item is sealed (`newPersonalEvent` for a row, `sealImportedObject`,
  which takes only bytes an import in this page checked and does not repeat their recurrence check, for an .ics object) and created with `If-None-Match: *`;
  "exists" is a duplicate, 413 and 422 skip the row, a full store (507) or any other failure
  stops the import and earlier rows stay. A new calendar is made only after the file reads as a
  calendar with at least one item to add (`checkImport`).

## Gaps

- A failed first subscription leaves an empty collection (no sealed calendar delete).
- There is no calendar delete for sealed collections (no route).
- A changed occurrence shows its own title, notes and location (Wasm `overrides`), so editing or
  moving it keeps them. An All-events edit or drag from it starts from the series' text
  (`series_text`); the dialog swaps the text with the scope unless the user typed it.
- An event moves between times, not between calendars: the form picks a calendar only for a new
  event. Moving one would need a re-seal under the other calendar's key and a conditional
  delete, which this layer does not do.
- Renames have no version check: two renames at once, the last one wins.
- In hosted mode, object `PUT`/`DELETE` and metadata `PUT` need the browser's device proof
  (`X-Ky-Device-Proof`, the existing proof over method, path and session binding); the proof
  does not sign the body or the precondition, so it does not vouch for the sealed bytes or the
  name sent with it. Binding the body needs a new proof format (tracked follow-up).
- A skeleton that does not lay out (a damaged record) is left out of the views rather than
  failing them; when none in the range lays out (a fault that is not one record's, such as the
  zone), the view shows an error instead of an empty calendar.
- Only owned personal collections list, as before; calendars shared to the member are not shown
  yet.
- The change feed paging fix (#348) is not required: a multi-page delta falls back to a full read.
- Within a session the change feed only moves forward, and every item is reopened when its
  collection's key records change. A new session trusts the served state (design residual risk).
- An item whose readable times differ from its sealed base shows as a placeholder, at the
  skeleton's time and with no content.

## Proof

Unit tests: `sealedCalendarData.test.tsx` (layout from skeletons, placeholders, closed
collections, instance cap, sync from the last snapshot, row tools), `personalSync.test.ts`
(incremental sync, head token before listing, 410 and multi-page fallback, a change list that
never ends, placeholders keep their skeleton), `CalendarSidebar.test.tsx` (controls follow the
source), Wasm `TestExpandSkeletonExport`, `TestPersonalEventEditing`,
`TestPersonalEventEditsOnlyHolderObjects`; editing in `sealedCalendarData.test.tsx` and
`personalItems.test.ts`; tasks in `TestPersonalTaskEditing`,
`taskFilter.test.ts`, `TasksPage.test.tsx` and `sealedCalendarData.test.tsx`; outside calendars
and import in `TestFeedItemsOpenOnlyInSubscribedCollections`, `TestImportCSV`, `TestImportICS`,
`sealedCalendarData.test.tsx`, `personalItems.test.ts` and `CalendarSidebar.test.tsx`. Chromium (`KY_BROWSER_BRAND=krotri`): a sealed event in
week, month, day and list with no non-GET request and no content in any URL; lock, revoke, epoch
and pagehide checks on the new UI; create, series edit, occurrence and series delete, and a drag
(desktop) against the fixture store, every write sealed with its preconditions; calendar create
and rename with the colour kept in the browser; a task added, completed, reopened, edited and
deleted, and a new task list, every write sealed; an outside calendar subscribed (a failed link
first), refreshed and relinked with only the ID and link sent; a CSV imported twice (duplicates
counted, a bad row reported) and an .ics into a new calendar, every event sealed. A feed's events
are not shown in Chromium: the fixture cannot seal under a worker key, and the real server
fetches public addresses only, so feed decryption is proven by the Wasm test alone.
