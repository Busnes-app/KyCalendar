# TestDB

## Purpose
Supplies tests with an isolated, empty database configuration so the same suite runs on either supported backend.

## Ownership
Owns test-only database provisioning and teardown. Never imported by production code.

## Local Contracts
- `Config(t *testing.T) config.DatabaseConfig` returns a SQLite temp file by default.
- With `KY_TEST_POSTGRES_DSN` set, it returns a Postgres config scoped to a per-caller schema, dropped on cleanup.
- Test files must obtain database config here, never by hardcoding a driver, so CI can switch backends.
- `SeedSQLite(t, dsn)` writes, at a SQLite DSN's file, a database every migration already ran on (made once per process, with its own sync epoch). Setup helpers that open the store at once use it: under `-race` the pure-Go SQLite takes about half a second per fresh migration. `Config` itself still hands out an empty database, which migration tests need.
- `Migrated(t)` is `Config` for a store opened at once. On PostgreSQL it is a database of its own, cloned (`CREATE DATABASE ... TEMPLATE ... STRATEGY WAL_LOG`, serialized via `pgCloneMu` so parallel tests do not hit `SQLSTATE 55006`) from a `kycal_tmpl_*` database every migration ran on, made once per process, and dropped on cleanup; its `sync_epoch` is fresh. It needs the CREATEDB privilege and a `postgres://` URL DSN. A package that uses it calls `DropTemplate()` in `TestMain` after `m.Run` (a no-op if no template was created). On SQLite it is `Config` (seed it with `SeedSQLite`). `Seeded(t)` returns `Migrated(t)` with SQLite already seeded at its path. PostgreSQL admin handles use `SetMaxOpenConns(1)`/`SetMaxIdleConns(0)` and returned configs set `MaxIdleConns: 1` so parallel tests do not exhaust server connections. Migrating a fresh schema costs about 0.45 s under `-race`; a clone about 0.07 s.
- `CalendarKey(t, cfg, id)` gives a calendar its first key: the store takes sealed entries only under the newest one.
- `NewRelay` is a loopback TCP relay to the test database that `Freeze` stops forwarding (connections stay open, nothing moves) and `Thaw` resumes; `HoldNew(true)` keeps connections accepted from then on open and unanswered for good (an unanswered dial); `Via` points a config at it. Tests of lock, readiness and process behaviour on a frozen database use it.

## Verification
- `go test ./...` (SQLite)
- `KY_TEST_POSTGRES_DSN=... go test -count=1 ./...` (PostgreSQL)

## Child DOX Index
None.
