# Feed

## Purpose
Mirrors published ICS links (an Outlook or Google calendar's "publish" link) into read-only
subscribed calendars.

## Ownership
Owns link checks, the fetching client and its address policy, feed parsing, link sealing and
the refresh (`Refresher.Check`, `RunDue`). Routes live in `internal/api/subscriptions.go`;
storage and the read-only guard in `internal/store`.

## Local Contracts
- A link is a bearer secret. `Seal`/`Open` encrypt it under `crypto.DeriveKey(master, "kycalendar:calendar-subscription-url")`. Logs carry only the opaque calendar ID (never the external feed hostname or URL); `Message` maps every failure to a fixed user-facing string and never to response text or the URL.
- `NormalizeURL`: `https://` or `webcal://` (rewritten to https), a host, no user info, at most 2048 bytes; the fragment is dropped.
- `NewClient` is `sso.NewGuardedClientLimit` with the body cap at `MaxBody`+1 (10 MiB; over it is "too large") and up to 3 redirects; every hop is HTTPS and every dial passes the policy. `RefusePrivate` (production) refuses everything `sso.RefuseLocal` does plus RFC 1918, IPv6 ULA, CGNAT (`100.64.0.0/10`), all IANA special-purpose blocks (including documentation and anycast), deprecated site-local IPv6, and zoned addresses. Pass the original address to `sso.RefuseLocal`.
- When refreshing `privateRefusedPrefixes`, compare the [IPv4](https://www.iana.org/assignments/iana-ipv4-special-registry/) and [IPv6](https://www.iana.org/assignments/iana-ipv6-special-registry/) registries with `sso.RefuseLocal` and `Addr.IsPrivate`. Cover each remaining allocation in full, including more-specific entries, and update `TestRefusePrivate`.
- `Parse` groups VEVENTs by UID (master and `RECURRENCE-ID` overrides together) with the VTIMEZONEs they name, drops VALARMs, METHOD and other components (VTODO included: subscribed calendars are events only), and passes each object through `davbackend.Prepare` (the CalDAV write checks); failures are skipped and counted. More than `MaxObjects` (5000) UIDs refuses the feed. Encoding is deterministic and DTSTAMP is pinned to LAST-MODIFIED (else the epoch), because Exchange restamps DTSTAMP on every fetch; `TestParseStable` pins that an unchanged feed gives identical bytes.
- Feeds are hostile input. `Parse` recovers go-ical's panics (it panics on some malformed parameters, and refreshes run outside HTTP recovery) as "not a calendar"; refuses any parameter value over `calendar.MaxParamValue` (1 KiB) before decoding, because go-ical builds parameter values a byte at a time (`calendar.LongParams` splits lines and parameters exactly as `decoder.go` does: lines on `\n` with only a trailing `\r` dropped, a parameter name running to the next `=` even past a `:`, quoted and unquoted values; keep it in step if go-ical is bumped); and refuses a feed once the encoder has produced `maxParsed` (32 MiB), because time zones are copied into every object that names them: every byte offered to the encoder counts, kept or skipped, and each object's encoding stops at `calendar.MaxObjectSize` (`capped`). `TestParseContainsDecoderPanics`, `TestParseRefusesHugeParameters` and `TestParseCapsExpandedSize` pin these.
- Time is bounded too: `calendar.Inspect` may spend its per-object recurrence budget on every one of up to 5000 objects, so `Parse(ctx, ...)` gets `maxParseTime` (5 s) for the whole feed, checked between objects ("too large" when it runs out), and stops early when the caller's `ctx` ends. `TestParseStopsAtItsDeadline` and `TestLoadHonoursItsContext` pin both.
- `Refresher.Load` holds one of 4 server-wide `slots` while it fetches and parses, so routes and the refresh loop together never run more than 4 feeds at once.
- **Hosted mode (`Refresher.Sealed`, "Outside calendars", EE15):** `Replace` splits each fetched object with `skeleton.SplitV2(…, "feed")`, seals the base under one fresh worker key per run wrapped to the calendar's newest key version (`SubscriptionSealTarget`), and stores the whole version with `ReplaceSealedSubscription` as one write, which also replaces the calendar's worker keys; a rotation in between seals once more to the new version. Every 200 re-seals every object (new ciphertext each time); a 304 writes nothing. No plaintext of a feed is stored or logged; a failure to seal is the fixed "could not be stored". `TestE2EEP6*` in `internal/api` pin it.
- The subscriptions of a paused owner (`store.AccountPaused`), or of one whose org doesn't serve or is unknown, wait: `DueSubscriptions` leaves them out, `Load` asks its `admit` once the slot is free and before it fetches, and both writes, `Replace` and `RecordSubscriptionCheck`, refuse with `store.ErrOwnerPaused` in the statement or transaction itself. So whatever a fetch that began before the stop brought, an error included, the copy, the validators, the failures and the schedule stay as they were (`TestAPausedPersonsOutsideCalendarsWait`). In a request `admit` is the sign-in check, and `Server.ownerPaused` answers what the sign-in is told now; no half-made subscription is left (`TestAStopDuringALinkRequestStoresNothing`).
- `Check` records every outcome: success clears `failures`/`error` and schedules `Interval` (15 min) plus up to 2 min jitter; a failure keeps the last events and backs off 15 min, 1 h, then 6 h. 404/410 say the link no longer works. A 304 changes nothing.

## Verification
- `TestParseChargesRefusedObjects` runs under `testing/synctest` so CPU work cannot advance the parse deadline: its refusal must come from charging skipped objects to the byte budget, independent of runner speed. Deadline behavior is covered separately by `TestParseStopsAtItsDeadline`.
- `go test ./internal/feed/` (fixture `testdata/m365.ics` is shaped like an Exchange published calendar); route-level tests in `internal/api/subscriptions_test.go`.

## Child DOX Index
None.
