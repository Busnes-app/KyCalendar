# Calendar client core

## Purpose

The client operations both client adapters call: `cmd/calendarwasm` (browser, `syscall/js`) and
`mobile` (Android, `gomobile bind`). Android design §3.1.

## Ownership

This package owns only the composition of client operations into byte-in, byte-out functions.
`internal/contentkey`, `internal/skeleton`, `internal/clientitip` and `internal/clientbooking` own
the formats and their checks.

## Local Contracts

- Pure Go: no `syscall/js`, no gomobile types, no I/O, no package state.
- Arguments and results are bytes and plain values. Returned secrets and plaintext belong to the
  caller, which clears them.
- No server package imports it (`cmd/server` `forbiddenImportPrefixes`).
- `NewEvent(fields)`, `EditEvent(object, edit)` and `DeleteOccurrence(object, recurrenceID)` run the
  server's own edit engine (`calendar.NewEvent`/`EditAll`/`EditOne`/`DeleteOne`) on a client's
  JSON, decoded strictly (no unknown fields, nothing trailing) and checked by
  `calendar.ParseEventInput`; objects are decoded through `decodeCalendar`. They return plaintext iCalendar for the caller to split and seal;
  `ErrDeleteWhole` means the object's only occurrence went, so the object is deleted instead.
- `ExpandSkeleton` expands a readable skeleton (EE3) over a window of at most `MaxWindow` for a
  viewer's IANA zone, through `calendar.Expand`, and returns JSON `Occurrence`s: absolute Unix
  milliseconds for timed ones, viewer-local dates (end exclusive) for all-day ones. At most
  `MaxInstances`; a runaway rule comes back as its first occurrence flagged `partial`. Bytes from outside are decoded through `decodeCalendar`, which refuses
  `calendar.LongParams` input first. An occurrence says `cancelled` from its own `STATUS`, and `declined`
  when `self` (the viewer's address) answered no to it on somebody else's meeting, read as in
  `itip.AnswerOf`, a single date by its own answer. Reminders skip both. It needs a
  zone database: both adapters embed one (`time/tzdata`), `mobile` and the browser module
  `cmd/calendarwasm` (`TestWasmEmbedsTimeZoneData`); the tests embed one for the js/wasm run.
- `NewTask(fields)` and `EditTask(object, fields, zone)` run the server's own task engine
  (`tasks.New`, `tasks.Apply`) on a client's strictly decoded `tasks.Fields`, checked by
  `tasks.ParsePatch`; a parent's existence and depth are checked by the server, which holds the list.
- Account reads: `Unlock(served, payload)` verifies the served account records against a keyring
  payload and returns an `UnlockedAccount` (account and inbox seeds, verified directory, pins; no signing
  seed and nothing of the payload). `OpenCollection` verifies a calendar's chain, grants, contacts
  and wrap, for the account's own calendars and for one another account owns and shares with it
  (`Collection.Owner`, `Role`, `Writable`: from the owner's signed records, the owner pinned); `SharedBy` names the owner of a calendar whose grants give this account a role before that owner is pinned; `Collection.Metadata`, `OpenItem` and `ReadItem` read with its keys.
  `CollectionSnapshot.Older` carries the wraps of the versions before the newest: the newest must open, an older one that
  doesn't only closes what is under it, and only the newest (`Collection.Key`) seals. `Due` (somebody who may no longer read
  holds the newest version, or an ended key made it; a member, who knows no other member's keys, also sees that the owner's account or
  identity key was replaced: `contentkey.OwnerKeyReplaced`) leaves a collection readable and not writable
  (`TestOlderWrapsOnlyAdd`, `internal/api` `TestEntriesUnderEarlierKeysOpen`).
  `CollectionSnapshot.SeenGrant` is the hash of the newest grant record the browser saw: `ServedGrants`, the only way
  served grants are decoded, refuses a list without it, so what a server serves from before an ended share opens and signs
  nothing. `NewestGrant` (`Collection.Granted`) is the mark to keep next, nil for a forked chain.
  `ServedHead` answers it for a collection that doesn't open; only confirmed people count as signers there.
  `OpenItem` opens the parts the holder sealed and, by `workerSource`, three kinds the server or a visitor adds under a worker
  key: a feed's base alone in a subscribed collection, a booking page's base as an event's first and only base (never beside a calendar-key part), and the link of a
  meeting's room. Those, and parts under a doubted version (made by an ended key), read as their source and never as the holder's:
  no scheduling state from them counts, and an item with one isn't `HolderOnly`, so it is shown and exported but not edited. Every
  other part keeps the item closed (`TestPartsWithoutTheHoldersKeyOpenAsUntrusted`, `TestOtherPartsWithoutTheHoldersKeyStayClosed`).
  `OpenedItem.Origin` says so (`Booked`, `Room`, `Ended`), and `ReadItem` answers it as `origin`, with the visitor's `name` and `email` of a
  booking: every client shows it with the entry. Text of an entry that can't be edited comes without `Bidi_Control` characters. A booking
  that holds more than a booking page makes (`booking.Plain`) stays closed (`TestOrigin`). The name comes without curly quotes and at
  most `booking.MaxName` long. A booking has no `meeting`: nobody invited its holder. `Copy()` marks an entry with an origin as `Foreign`
  (see `internal/clientitip`).
  Skeleton times must match the newest base except for a booking, whose moves change only the skeleton.
  All calendar-key parts of an entry must be one hand's (`oneHand`, `TestOneHand`): the version never goes down in the order of
  `seq`, and a doubted or late part beside a trusted one closes the entry. A room's link must be `https` with a host (`TestRoomLinks`).
  A name under a doubted or a replaced version is `ErrDoubted` (`Name` answers `""`), served a wrap of it or not, and never closes the calendar;
  whoever replaces the key seals the name again under the new one (`Under`) only while nobody but the owner ever held a key: anybody else could have sealed it, and under the new key it would pass for the owner's. Otherwise the owner confirms or gives a name. A name never keeps a key from being replaced. `FeedMarker` counts only while
  nobody but the owner ever held a key (`KeyChain.OnlyEver`); `Rename` drops it otherwise. A listing or rename opens `ForName()`, the newest key alone.
  `Waiting` tells the owner that a member lacks a key the owner has (`LacksKeys`); `CalendarKeys.Lacking` lists which. `OpenToChange` opens an own
  calendar to change who may open it, also while a member's key change is unconfirmed: then its keys are for nobody else.
  `LateParts` finds the parts of an item that are new under a key the client knew to be replaced; `PersonalItem.Late` makes them read
  like parts under a doubted version. Every client that reads items more than once keeps each item's last `Sealed` and late parts and the
  newest key version it knew, also for an item that didn't open, and passes `Late` to every read, edit and export (`TestLateParts`).
  When `LateParts` fails, ask again without the earlier reading; if that fails too, don't open the item.
  `ExportItem` returns an item's merged iCalendar for the member's own file, without the import key. `ReadItem`'s `overrides` hold a changed occurrence's text, its own times and the end the series gave it (`was_end`). `PersonalItem.Zone` is the viewer's IANA zone: a time without a zone (floating) reads as that zone's, the same instant `ExpandSkeleton` shows; without `zone` it reads as UTC, so every client passes it, or an edit moves such an event. An event object that holds only changed occurrences opens too (`alone`): its text and times are the first one's, and `EditEvent` scope `this` and `DeleteOccurrence` take each by its key.
  `ReadPersonalItem` is the browser's form, caching at most 32 collections by snapshot bytes. A key that leaves
  the cache is zeroed (`dropCollections`: a full cache, `SetPins` and `Wipe`), so a `Collection` from
  `ItemInputs` is used within one operation (`TestCachedKeysAreWipedWhenDropped`). `ParseItem`
  refuses more than `MaxWorkerKeys` (16) worker keys. `Wipe` also clears the account and inbox seeds. State lives in the value the adapter holds, which
  isn't safe for concurrent use. Arguments are bounded by `MaxAccountInput`. The pin store
  (`NewPinStore`, `TakeOvertaken`, `FoldPins`, `LoadPins`, `ConfirmContacts`) is here because unlock and every
  collection load use it; signing and enrollment stay in `cmd/calendarwasm`, and so does sealing an entry with guests.
- Sealing (`seal.go`): `SealNewEvent`, `SealNewTask`, `SealEditEvent`, `SealDeleteOccurrence` and `SealEditTask` run the edit
  functions above on a `Collection` and answer the skeleton and one new holder base, under the newest key only. An edit takes the
  entry as served, opens it, needs it to be `HolderOnly` and keeps its scheduling state and guests; its `seq` is one past the last.
  `ErrDeleteWhole` crosses as itself. Why nothing was sealed is a `Refusal` where a person can act on it: `read-only`, `due`,
  `not-yours`, `invalid`, `too-large`; an entry that doesn't open answers its own error.
  - The caller names a new entry (`plainUID`: printable ASCII that iCalendar doesn't escape), so a retry can't make a second one.
  - A task's parent is refused: checking it takes the whole list.
  - A subscribed calendar isn't refused here; the server refuses the write. An adapter that offers writing checks `Feed()` first.
  - `PhoneRefusal` is the phone's narrower rule, the server's own (`phone_writer_scope`) seen from the client: the account's calendar that
    nobody else ever held, and no subscription; metadata that doesn't open could hide the mark of one and refuses with `failed`.
    `PhoneEntryRefusal` is its rule for an entry: no meeting and no mark of one, also the
    holder's own.
  - A calendar opened from kept keys seals as one opened at a sign-in does (`TestSealingFromEitherSide`, `TestSealingNeedsAWritableCalendar`).
- A phone's own key (`writer.go`): `UnlockedAccount.RegisterWriter` vouches for it with the payload's web signer and keeps nothing of
  the payload; `NewWriteProof` covers one request. Both give the bytes to sign first and what the server takes after. Only `mobile` calls them.
- Kept keys (`kept.go`): `UnlockedAccount.Keep` makes two versioned binary records from which `OpenKept` opens calendars after a
  restart, without the payload: the keys, and a floor (organisation, account, identity, the heads of the three account chains and of
  each calendar's key chain). The app reads neither.
  - Only a calendar that is the account's alone is kept or opened: its own, no grant served, no other holder in any record
    (`KeyChain.OnlyEver`). `KeptAccount` has no account key, inbox key or pins, so a new version or a shared calendar waits for the next
    sign-in. What it opens is `Due` by the same rule as at a sign-in (nobody else ever held it, so pins and grants have nothing to
    add), and also while its newest version is doubted.
  - Heads only move forward. `Keep` checks a floor it is given itself, as `Follows` does, and fails for another account, identity or
    older account records (`TestKeptFloorHoldsTheAccount`). A calendar that is shared or behind its head is left out by name with its
    `Refusal` and doesn't stop the others (`TestKeepLeavesOut`). The head of the account's own calendar moves whenever its records
    verify and contain the old head, kept or opened or not, so it can't come back as it was before it was shared
    (`TestKeptCalendarsThatChanged`, `TestSharedCalendarCantComeBackAsItWas`). That includes one no wrap opens and, after a restart,
    one without a kept key: the app must hand those in too (`TestClosedCalendarCantComeBackOlder`, `TestSeenHeadsOnlyMoveForward`). Records that don't verify, and a calendar that isn't
    served, move nothing (`TestLeftOutCalendarCantComeBackOlder`). The app stores `Floor` after a refusal too.
  - Only a client that sets `ForKeeping` before it opens a calendar remembers heads, and `Keep` fails without it: the web sets nothing
    (`TestKeepNeedsForKeeping`). Somebody else's calendar never enters the floor (`TestKeptAccountIgnoresOthersCalendars`).
  - `OpenCollection` needs the newest version's key and compares every kept key with the verified chain
    (`TestKeptKeysMustMatchTheChain`). A version with a kept key is doubted if it was at sign-in, if the
    chain says so, or if no wrap served for it now verifies as trusted. The first two stay, since the floor holds the chains' heads; the
    last is judged at each opening, as the browser does. What is under a version without a kept key stays closed (`TestKeptDoubt`).
  - A change to either record's layout changes its format line; an unknown one is refused, never guessed at.
- Events with guests (`guests.go`; the rules are `clientitip`'s): `GuestEnv` is the account and the people
  an operation is about, as `clientitip.Env`. `Trust` says how far the pins know somebody's served identity:
  `new`, `known`, `verified` (safety number compared) or `changed`, which is also an address remembered for
  another account, a remembered identity that signs another address than the one accepted, and somebody never seen before whose keys were replaced without the old one's signature
  (the number is compared first), and a bundle whose email isn't a plain address (the case of A to Z aside). Emails
  are compared as `clientitip.MemberAddress`, never raw; whoever is `changed` isn't in the `Env`, so nothing they sign counts and nothing is
  sealed to them. `OpenedItem.Copy` and `Source` are a stored item as those rules read it. `ReadItem` adds
  `meeting` (organizer, `mine`, `ended`, `mark`, own answer, `signed_by`, guests, and `dates`: answers to single dates where they differ from the one to the series, an empty one for a date that asks again); the guests' answers come
  only from the organizer's sealed record. A series with guests also shows its `rule` and `last_end` (a date for all-day events). `zone` is empty for a start in UTC, and `unknown_zone` says that the start's TZID is none we know, so its times are read as UTC. A mark (`itip.Mark`) expands to nothing and isn't exported.
- `testdata/web-account.json` is sealed by the browser module's own exports; reseal it only with
  `TestWebFixtureOpens -update-fixture` in `cmd/calendarwasm`. Its keys are throwaway.
- An operation used by both adapters lives here, not in either adapter. Move the web's operations
  here as the Android app needs them.

## Verification

- `go test ./internal/clientcore/` and the CI "Client crypto as WebAssembly" step.

## Child DOX Index

None.
