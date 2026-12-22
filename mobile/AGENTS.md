# Calendar Android binding

## Purpose

The gomobile adapter that `KyCalendar-for-Android` ships as an AAR (Android design §3.1). Kotlin
implements none of the Calendar formats; it calls this package.

## Ownership

This package owns the Java-visible API (`org.kysecurity.calendar.gocore.mobile`) and its boundary
rules. `internal/clientcore` and the Go client packages own the operations.

## Local Contracts

- Only gomobile-bindable signatures: `[]byte`, `string`, `int64`, `bool`, `error` and exported
  struct pointers.
- Every byte argument is bounded by `clientcore.MaxInput`, except the served
  account and calendar records (`clientcore.MaxAccountInput`, as in the browser) and a served object
  (`maxObject`, just over the server's 2 MiB write limit), refused before parsing. An object also
  carries at most `clientcore.MaxWorkerKeys` worker keys. Every failure crosses as the one generic
  `errFailed`.
- Secrets and plaintext live in handles (`GeneratedKey`, `KeyHandle`, `Split`, `Account`, `Calendar`) whose `Close`
  clears the handle's own buffer. `GeneratedKey.TakeSeed` returns the seed once. A
  `runtime.AddCleanup` backstop clears that buffer when a handle Kotlin forgot to close is
  collected.
- `UnlockAccount(served, payload)` opens a member's account read-only, over the browser's own code
  (`clientcore.Unlock`). `Account.OpenCalendar` returns a `Calendar` handle holding the verified
  calendar key; `Calendar.Name` and `Calendar.OpenObject` read with it. The key itself never
  crosses to Kotlin. There is no signing, sealing, enrollment or device-key export here.
  - The payload also holds the web's signing seeds. `UnlockAccount` zeroes the payload slice it is
    given, on success or failure. gomobile passes Java arrays by reference and commits writes
    back, so the caller's array is zeroed too: pass a copy to keep one.
  - `Account.Close` clears the account seed and the key of every open `Calendar`; `Calendar.Close`
    clears one. All calls on an account and its calendars take one lock, so `Close` waits for a
    running read. Every operation after `Close` fails.
  - `UnlockAccount` is for the moment of sign-in only. The payload must never be stored, in any
    form, to call it again. Opening the account after a restart needs its own entry point with a
    read-only key; it does not exist yet.
- Residual copies that nothing clears (Wave 3 §3.2):
  - the ML-DSA and Ed25519 signing keys `clientcore.Unlock` expands to check that the payload
    belongs to the account's device, dropped when it returns;
  - the opened object JSON `Calendar.OpenObject` returns, and the strings and parsed iCalendar
    behind it;
  - the X-Wing key each operation derives (`xwing.PrivateKey` keeps a seed copy and the expanded
    `crypto/hpke` key), and the key pair `clientcore.GenerateKeyPair` makes;
  - the Go copies `TakeSeed`, `OpenHandoff` and `Split.Base` return, which gomobile copies into
    Java arrays and then leaves to the garbage collector;
  - copies the Go runtime makes while growing or moving memory.
- `run` bounds inputs (`clientcore.MaxInput`; org and account names at 1 KiB), recovers panics
  and maps every failure to `errFailed`.
- gobind also generates empty Java constructors for the handle classes. An empty handle holds
  no secret and every operation on it fails, so they are harmless; Kotlin uses only the
  `Mobile.*` factories.
- After `Close`: every `KeyHandle` operation fails; `GeneratedKey.TakeSeed` fails; `Split.Base`
  returns nil. `GeneratedKey.PublicKey` and `Split.Skeleton` stay readable (they are public).
- Handles hold only unexported fields, so the generated Java `equals` treats any two handles of a
  class as equal. Kotlin compares handles by reference (`===`) only and never keys a collection
  on them.
- `NewEvent`, `EditEvent` and `DeleteOccurrence` return a `Split` handle, never plaintext
  iCalendar: the built object is split and cleared inside Go. `DeleteOccurrence` returns a nil
  `Split` and no error when the occurrence was the object's last, so Kotlin deletes the object.
- `ExpandSkeleton(skeleton, fromMillis, toMillis, zone)` returns the occurrences the Android views
  lay out (`clientcore.ExpandSkeleton`). The package embeds `time/tzdata`, so expansion never
  depends on the phone's own zone files.
- `NewTask` and `EditTask` return a `Split` handle, like the event edits.
- No server package imports it (`cmd/server` `forbiddenImportPrefixes`).
- `gomobile` and `gobind` are pinned as `tool` entries in `go.mod`; builds use `GOTOOLCHAIN=local`
  so F-Droid can build from source without a download.

## Work Guidance

Build the AAR (NDK 27.3.13750724, API 31):

```bash
GOBIN=/tmp/gomobile-bin go install golang.org/x/mobile/cmd/gomobile golang.org/x/mobile/cmd/gobind
PATH=/tmp/gomobile-bin:$PATH GOTOOLCHAIN=local gomobile bind -target=android/arm64,android/amd64 \
  -androidapi 31 -javapkg org.kysecurity.calendar.gocore -trimpath -ldflags="-s -w" \
  -o calendarcore.aar ./mobile
```

## Verification

- `go test ./mobile/` (host tests).
- CI job "Android binding (gomobile)" builds both AARs, checks both ABIs and every class, compiles
  `testdata/Consumer.java` against the generated JAR (this catches a removed or retyped method the
  app calls, not every signature change), and fails if the `arm64-v8a` AAR is 20 MB
  or more. Change `Consumer.java` with any change to the Java-visible API.

## Child DOX Index

None.
