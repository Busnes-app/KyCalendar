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
  account and calendar records and the kept keys and floor (`clientcore.MaxAccountInput`, as in the
  browser) and a served object
  (`clientcore.MaxObjectInput`), refused before parsing. An object also
  carries at most `clientcore.MaxWorkerKeys` worker keys. Every failure crosses as the one generic
  `errFailed`, except from the calls about kept keys (`Account.Keep`, `Account.Follows`, `OpenKept`,
  `KeptAccount`): those fail with one fixed word of `clientcore.Refusal` (`account`, `new-key`, `shared`,
  `older`, `failed`), never with anything of the input (`TestKeptFailuresAreFixedWords`). The sealing calls and
  `Calendar.WriteRefusal` do the same with `shared`, `read-only`, `due`, `not-yours`, `invalid`, `too-large` and `failed`
  (`TestSealingRefusals`).
- Secrets and plaintext live in handles (`GeneratedKey`, `KeyHandle`, `Split`, `Account`, `Calendar`,
  `KeptRecords`, `KeptAccount`) whose `Close`
  clears the handle's own buffer. `GeneratedKey.TakeSeed` returns the seed once, and
  `KeptRecords.TakeKeys` the keys record. A
  `runtime.AddCleanup` backstop clears that buffer when a handle Kotlin forgot to close is
  collected.
- `UnlockAccount(served, payload)` opens a member's account read-only, over the browser's own code
  (`clientcore.Unlock`). `Account.OpenCalendar` returns a `Calendar` handle holding the verified
  calendar key; `Calendar.Name` and `Calendar.OpenObject` read with it. A handle never
  gives a key to Kotlin; only `Account.Keep` does, in its keys record. There is no enrollment or device-key export here, and the web's signer signs one thing
  only: `UnlockAccountForWriting`'s registration.
  - The payload also holds the web's signing seeds. `UnlockAccount` zeroes the payload slice it is
    given, on success or failure. gomobile passes Java arrays by reference and commits writes
    back, so the caller's array is zeroed too: pass a copy to keep one.
  - `Account.Close` clears the account seed and the key of every open `Calendar`; `Calendar.Close`
    clears one. All calls on an account and its calendars take one lock, so `Close` waits for a
    running read. Every operation after `Close` fails.
  - `UnlockAccount` is for the moment of sign-in only. The payload must never be stored, in any
    form, to call it again; after a restart the app uses `OpenKept`.
- Kept keys (`kept.go`; the rules are `clientcore`'s): `Account.Keep(floor)` makes two records of the
  calendars open at that moment. The keys record holds calendar keys: Kotlin takes it once, seals it
  under Android Keystore and zeroes its copy. The floor covers every own calendar handed to
  `OpenCalendar`, so the app must hand it one without a wrap too. The floor record holds no secret, but whoever can put an
  older one back can make older records count again, so the app seals it too. `LeftOut` names every open
  calendar that got no key.
  - After a restart `OpenKept(served, floor, keys)` opens the account without the payload and zeroes
    `keys` as `UnlockAccount` does its payload. `KeptAccount.OpenCalendar` returns the same `Calendar`
    handle. It reads and seals; to write, the phone also needs its registered key.
  - The app stores the floor before the keys after `Keep`, and `KeptAccount.Floor` before it shows
    anything it opened and after a refused calendar. It passes the stored floor to `Keep`; an unreadable or missing one beside stored
    keys is never treated as "none yet".
- Writing (`writer.go`; the formats are `contentkey`'s, the rules `clientcore`'s). The phone's own P-256 key never leaves Android
  Keystore, so what it signs is a `ToSign`: Kotlin signs `Message` and gets what the server takes from `Signed`.
  - `UnlockAccountForWriting(served, payload, binding, publicKey, nowMillis)` is `UnlockAccount`, and while the payload is there its
    web signer vouches for the phone's key. No usable key or binding never stops the sign-in: only `Account.WriterRegistration`
    fails, and the app reads without writing (`TestSignInWithoutAUsableKey`). `binding` is `proof_binding` of the native exchange.
    The server takes the registration for a minute after `nowMillis`; later it takes a new sign-in.
  - The sealing calls need the person's own calendar that nobody else ever held and that is no subscription
    (`Collection.PhoneRefusal`, asked in every call). They answer a `SealedEntry`, or none and no error when the last occurrence went.
  - An edit takes the entry as served just before, with `late` from `LateParts`, an empty list too: without `late` the call fails.
    When `LateParts` fails, as it does for a damaged `Before`, the entry isn't edited.
  - The app makes the name of a new entry with `NewUID` and stores it with the draft before it seals.
  - `WriteToSign(request, body, nowMillis)` covers the request exactly as sent, and every sending needs a new one.
  - `internal/api` `TestAndroidLibraryWrites` runs all of it against the server, with the browser reading and writing the same entries.
- Residual copies that nothing clears (Wave 3 §3.2):
  - the ML-DSA and Ed25519 signing keys `clientcore.Unlock` expands to check that the payload
    belongs to the account's device, dropped when it returns, and once more to vouch for the phone's key;
  - the editor's fields Kotlin passes to a sealing call, and the strings and iCalendar built from them;
  - the opened object JSON `Calendar.OpenObject` returns, and the strings and parsed iCalendar
    behind it;
  - the X-Wing key each operation derives (`xwing.PrivateKey` keeps a seed copy and the expanded
    `crypto/hpke` key), and the key pair `clientcore.GenerateKeyPair` makes;
  - the Go copies `TakeSeed`, `TakeKeys`, `OpenHandoff` and `Split.Base` return, which gomobile copies into
    Java arrays and then leaves to the garbage collector;
  - copies the Go runtime makes while growing or moving memory.
- `run` bounds inputs (`clientcore.MaxInput`; org and account names at 1 KiB), recovers panics
  and maps every failure to `errFailed`.
- gobind also generates empty Java constructors for the handle classes. An empty handle holds
  no secret and every operation on it fails, so they are harmless; Kotlin uses only the
  `Mobile.*` factories.
- After `Close`: every `KeyHandle` operation fails; `GeneratedKey.TakeSeed` and
  `KeptRecords.TakeKeys` fail; `Split.Base`
  returns nil. `GeneratedKey.PublicKey`, `Split.Skeleton`, `KeptRecords.Floor` and
  `KeptRecords.LeftOut` stay readable (they are public).
- Handles hold only unexported fields, so the generated Java `equals` treats any two handles of a
  class as equal. Kotlin compares handles by reference (`===`) only and never keys a collection
  on them.
- `NewEvent`, `EditEvent` and `DeleteOccurrence` return a `Split` handle, never plaintext
  iCalendar: the built object is split and cleared inside Go. `DeleteOccurrence` returns a nil
  `Split` and no error when the occurrence was the object's last, so Kotlin deletes the object.
- `ExpandSkeleton(skeleton, fromMillis, toMillis, zone, self)` returns the occurrences the Android views
  lay out (`clientcore.ExpandSkeleton`). `self` is `Account.Address()` or "": only with it does an
  occurrence say `declined`. The package embeds `time/tzdata`, so expansion never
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
