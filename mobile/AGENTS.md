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
- Every byte argument is bounded by `clientcore.MaxInput`. Every failure crosses as the one generic
  `errFailed`.
- Secrets and plaintext live in handles (`GeneratedKey`, `KeyHandle`, `Split`) whose `Close`
  clears Go's buffer. `GeneratedKey.TakeSeed` returns the seed once. Heap copies made by the
  runtime or gomobile marshalling are outside that guarantee (Wave 3 §3.2).
- After `Close`: every `KeyHandle` operation fails; `GeneratedKey.TakeSeed` fails; `Split.Base`
  returns nil. `GeneratedKey.PublicKey` and `Split.Skeleton` stay readable (they are public).
- Handles hold only unexported fields, so the generated Java `equals` treats any two handles of a
  class as equal. Kotlin compares handles by reference (`===`) only and never keys a collection
  on them.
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
