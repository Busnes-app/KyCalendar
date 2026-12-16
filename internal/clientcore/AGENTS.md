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
- An operation used by both adapters lives here, not in either adapter. Move the web's operations
  here as the Android app needs them.

## Verification

- `go test ./internal/clientcore/` and the CI "Client crypto as WebAssembly" step.

## Child DOX Index

None.
