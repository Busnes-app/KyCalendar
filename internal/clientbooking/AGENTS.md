# Client booking (clientbooking)

## Purpose
The booking page's half of hosted booking pages under client-side E2EE (E2EE spec EE14; build
plan P6): seal what the visitor types in their browser before anything reaches KyCalendar. Formats:
`docs/CONTENT-ENCRYPTION-FORMAT.md` ("Booking pages").

## Ownership
Owns `Prepare` (the hold body and the secrets the browser keeps), `ParseLink`, `Remail` (the
manage page's payload for a reschedule or cancel) and `AccessHash`. The wire shapes and the event
are `internal/booking`'s (`Seal`, `SealedHold`, `Event`); the cryptography is `internal/contentkey`'s
(`v2booking.go`). No I/O, no store, no HTTP.

## Local Contracts
- Runs in browsers as WebAssembly (EE5): it builds and passes its tests for `GOOS=js GOARCH=wasm`
  (CI's "Client crypto as WebAssembly" step).
- Server packages never import it (`TestServerForbiddenImports`): it opens the booker copy.
- The copy key and the manage link never go into a request to KyCalendar: the link travels only
  inside the payload sealed to KyPost, and the server gets the access token's SHA-256 at the hold
  and the token itself on the manage page.
- Name and note pass `booking.CleanName`/`CleanNote` here; KyPost applies the same rules to what it
  unseals.
- The KyPost key comes from `contentkey.KyPostSendingKeys` (the release pins), never from a server.
