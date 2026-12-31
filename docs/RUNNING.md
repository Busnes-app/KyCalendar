# Running

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

Published image (needs `docker-compose.yml` from this repository, no build):

```bash
mkdir -p -m 700 data backups && sudo chown 10001:10001 data backups   # the container's UID
docker compose up -d
```

For production, set `KY_ENV`, `KY_APP_URL` and `KY_SESSION_SECRET` in `.env` first; see
[Settings in `.env`](#settings-in-env).

Source install (never paste this into a published-image install: the build overlay wins over a
`KY_IMAGE` digest pin, and a source install must set this line before its first `up -d` on a
new checkout; an install from before the published image existed has no such line yet, so run
this block once and confirm with `docker compose config --images`, which must print
`kycalendar:local` rather than the `ghcr.io` name):

```bash
make ci        # gofmt, vet, race tests, smoke test
(umask 077; t=$(mktemp ./.env.XXXXXX) && touch .env \
  && cf=$({ grep '^COMPOSE_FILE=' .env || [ $? -eq 1 ]; } | tail -n1 | cut -d= -f2-) && cf=${cf:-docker-compose.yml} \
  && case ":$cf:" in *:docker-compose.build.yml:*) ;; *) cf="$cf:docker-compose.build.yml";; esac \
  && { grep -v -e '^COMPOSE_FILE=' .env || [ $? -eq 1 ]; } > "$t" \
  && printf 'COMPOSE_FILE=%s\n' "$cf" >> "$t" && mv "$t" .env)
mkdir -p -m 700 data backups && sudo chown 10001:10001 data backups   # the container's UID
docker compose up -d --build
```

A source build reports the release line in `internal/appversion/VERSION` (Settings,
`kycalendar version`, backups) unless `.env` sets `KYCALENDAR_VERSION`, for example to
`$(git describe --tags | sed 's/^v//')` on a release tag. Published images and `make build` stamp it themselves.

For a foreground development server instead, use `make run` in a separate terminal.
It binds `127.0.0.1:8080` and uses `.dev-data/`; stop it before using the same port for Compose.

Update a published-image install on the rolling tag:

```bash
docker compose pull && docker compose up -d
```

A digest-pinned install (`KY_IMAGE` in `.env`) gets nothing from `pull`: re-run the pin recipe in
`docker-compose.yml` with the commit sha you want first, or delete that line to follow `:latest` again.

`AGENTS.md` is the contract for working in this repository.

`make run` never touches `./data` or `./backups`, which hold the container's live database,
key and capsules, and `make clean` removes only build output.

## Monitoring

`GET /healthz` is public and answers the suite's `ky.health/1` JSON for KyPulse: 200 while
`ok` or `degraded`, 503 when `down`. It names two checks, `database` and `backup`, and never an
error message; on a single-tenant server `backup` is `degraded` (`last_run_failed`)
while the schedule is on and the last run failed. A multi-tenant server has no such schedule.
Results are cached for 5 seconds. Compose probes it every 30 seconds, so
`docker compose ps` shows the container unhealthy while it answers 503.

## Network and container defaults

- A bare binary listens on `127.0.0.1`; set `KY_HOST=0.0.0.0` to listen on every interface.
  The image sets `KY_HOST=0.0.0.0`, because a container must.
- Compose publishes port 8080 on `127.0.0.1` only. Put a TLS reverse proxy on the same host in
  front of it and set `KY_APP_URL=https://<your host>` in `.env`. Only when the proxy runs on
  another machine, publish on the LAN with `KY_BIND_ADDRESS=0.0.0.0` (or one LAN address) in
  `.env`. The static-IP overlay below gives a proxy on a Docker network a fixed target and
  publishes nothing itself; the LAN-DNS overlay changes only name resolution.
- With `KY_ENV=production` the server refuses to start unless `KY_APP_URL` is `https://`.
  `KY_ALLOW_INSECURE_HTTP=true` accepts plain HTTP anyway; sessions and app passwords then
  cross the network in the clear.
- `KY_ANDROID_ASSETLINKS_JSON` (hosted only) is the Digital Asset Links JSON array served at
  `/.well-known/assetlinks.json`, so Android verifies the Calendar app's
  `/auth/android/callback` App Link. Startup refuses anything but a non-empty JSON array of
  statement objects, each with a non-empty `relation` list of non-blank strings and a `target`
  object. Unset, the route answers 404.
- `KY_OPERATED_BY_BUSNES=true` is for installs busnes.app LLC runs: sign-in and About then say
  "Krotri, built on Ky Technologies." Unset (the default), they say
  "Built on Ky Technologies."
- The container runs as UID/GID 10001 on a read-only root filesystem with no capabilities;
  only `/app/data`, `/app/backups` and a `/tmp` tmpfs are writable. An install from before
  this change has `./data` and `./backups` owned by root, and the server cannot open its
  database. Fix the ownership once, with the stack down:

  ```bash
  docker compose down && sudo chown -R 10001:10001 data backups && docker compose up -d
  ```

  A new install creates both before its first `up -d` (the quick start above does); a
  directory Docker creates for a missing bind mount is owned by root.

## Settings in `.env`

Compose passes these from `.env` to the server: `KY_APP_URL`, `KY_ENV`, `KY_SESSION_SECRET`,
`KY_ADMIN_PASSWORD`, `KY_TRUSTED_PROXIES`, `KY_RATE_LIMIT_EXEMPT_NETWORKS`, `KY_RATE_LIMIT_SSO_START_PER_MINUTE`, `KY_AUDIT_RETENTION_DAYS`, `KY_SCIM_TOKEN`, `KY_KYSIGNON_ISSUER`,
`KY_KYSIGNON_CLIENT_ID`, `KY_KYSIGNON_SECRET`, `KY_KYSIGNON_HMAC_SECRET` and the
`KYCALENDAR_*` settings below. Unset, each keeps the server's default.
`KY_KYSIGNON_HMAC_SECRET` is the signing secret of KyIdentity's directory connector, for an install that KyIdentity's
installer did not set up; its URL is `https://<your host>/api/sso/kysignon/sync`. A production `.env`
(mode 600) holds at least:

```dotenv
KY_ENV=production
KY_APP_URL=https://<your host>
KY_SESSION_SECRET=<random, e.g. openssl rand -hex 32>
KY_TRUSTED_PROXIES=<your proxy's address>/32
```

Switches that weaken security (`KY_ALLOW_INSECURE_HTTP`, `KY_COOKIE_SECURE`) are not passed;
for local testing, set them in a local override's `environment:`.

## How long the audit log is kept

`KY_AUDIT_RETENTION_DAYS` is how many days the server keeps audit records: a whole number from 1 to
36500, 365 if unset; anything else stops the start. Older records are deleted at the start and then once
a day, or more often for a period under 24 days (hourly for one day). They can't be brought back except from a backup.
With a short period, a restore from an older backup can no longer tell from the log which passwords
changed since (`docs/RESTORE.md`, Step 3).

## Office networks and rate limits

Sign-in, password change, CalDAV and agent (`/mcp`) sign-in are limited per client address:
20 sign-ins a minute, 10 password changes a minute, 10 failed CalDAV or agent sign-ins per
15 minutes. Staff in one office usually share one public NAT address, so they share those
limits; one phone with an old app password can lock every calendar app in the office out for
15 minutes.

The email step of the sign-in screen, which only chooses between a password and single sign-on,
has its own budget, `KY_RATE_LIMIT_SSO_START_PER_MINUTE` (default 300 a minute per address,
IPv6 grouped by /64, counted in each replica's memory), so 200 people behind one address can each reach KyIdentity within a
minute; starting single sign-on itself has no per-address limit, and KyIdentity checks and
limits the credentials.

List the office's networks to lift the per-address limits for them only: in `.env` as
`KY_RATE_LIMIT_EXEMPT_NETWORKS=203.0.113.0/24,2001:db8:1::/48`, or as an administrator under
**Server settings → Office networks** (one per line; takes effect at once, audited as
`admin.rate_limit_networks`, needs a sign-in younger than 10 minutes). The server uses both
lists. It is empty by default. Ranges broader than /16 (IPv4) or /48 (IPv6), loopback and
anything unparsable are refused: at startup for the variable, with the reason on save for the
screen. A saved list that no longer parses at startup is ignored and logged, never widened.

What still applies to a listed network: the per-account sign-in window (10 failures per
account per 15 minutes), the per-account password-change limit, the CAPTCHA, and on CalDAV and
`/mcp` ten failures per account name (CalDAV) or per token (`/mcp`) per address per 15 minutes,
plus the per-user limit on wrong secrets. So one misconfigured device locks out only its own
account.

The exemption has a ceiling: all listed networks together share 300 sign-ins, 300 password
changes and 300 failed CalDAV or agent sign-ins a minute past the per-address limits. Beyond
that their requests meet the ordinary per-address limits again until the minute is over, so one
host inside the office cannot make unlimited attempts.

The match uses the client address the server already resolves through `KY_TRUSTED_PROXIES`, so
a forged `X-Forwarded-For` cannot claim a listed network. Set `KY_TRUSTED_PROXIES` first when a
proxy fronts the server.

**Risk.** Everyone who reaches the server from a listed address loses the per-address limit.
List only networks you control. Never list guest Wi-Fi, a shared or public network (a
co-working space, a hotel, a carrier's CGNAT range), a VPN provider's exit, or the reverse
proxy's own address: with the proxy listed, every client would be exempt whenever forwarding
breaks.

## Container IP address

To assign the app a static IP on the Docker network, append
`docker-compose.static-ip.yml` to the existing `COMPOSE_FILE` value in `.env`, preserving
any build or LAN-DNS overlays. For a published-image install without other overlays:

```dotenv
COMPOSE_FILE=docker-compose.yml:docker-compose.static-ip.yml
KY_CONTAINER_IP=172.30.0.10
KY_NETWORK_SUBNET=172.30.0.0/24
```

Choose an unused IP inside the subnet and a subnet that does not overlap your existing
networks. These settings are consumed by Compose; `KY_HOST` remains the listener address
inside the container. Without the overlay, Docker continues assigning addresses automatically.

For an existing deployment, run `docker compose down` before changing these settings,
then `docker compose up -d` to recreate the network (brief downtime; omit `-v` to retain
database volumes). For a new deployment, just run `docker compose up -d`.

## Upgrading: compose passes `.env` settings

`docker-compose.yml` now passes `KY_ENV`, `KY_SESSION_SECRET`, `KY_ADMIN_PASSWORD`,
`KY_TRUSTED_PROXIES` and the four `KY_KYSIGNON_*` variables from `.env`; before, those lines
did nothing. Read `.env` before the next `docker compose up -d`: each of them set there now
takes effect. `KY_ENV=production` refuses to start without an `https://` `KY_APP_URL` and a
`KY_SESSION_SECRET`, and `KY_KYSIGNON_ISSUER` binds sign-in to that provider (see
[Sign-in](ACCOUNTS-AND-GROUPS.md#sign-in)). To keep the old behaviour, delete those lines from `.env`. The published port is
unchanged (`127.0.0.1` unless `KY_BIND_ADDRESS` says otherwise), and the container now has a
healthcheck on `/healthz`.

## PostgreSQL and replicas

SQLite is the default: one server, one host. On PostgreSQL, KyCalendar can run as several
identical replicas behind a load balancer that health-checks them. This section is what that
needs. Application replicas are **not** database high availability: every replica depends on
the one PostgreSQL database, and nothing here makes PostgreSQL itself redundant. No capacity
or throughput claim is made. The design follows ky_server_base pull request #121 (merged
2026-11-18).

### Prerequisites

- Every replica uses the same database and schema, with a direct connection or session
  pooling. Transaction pooling (PgBouncer `pool_mode=transaction`) breaks the session locks
  that elect background work.
- A PostgreSQL start refuses, naming the setting, unless:
  - `KY_DB_DSN` is set, and not with the `postgres:postgres` credentials;
  - `KY_SESSION_SECRET` is set, in every `KY_ENV`;
  - the encryption key comes from `KY_ENCRYPTION_KEY` or an existing `<KY_DATA_DIR>/encryption.key`
    (a PostgreSQL start never mints one: replicas must share it);
  - `KYCALENDAR_SCHEDULING` is `true` or `false` (automatic mode decides per process);
  - `KY_DB_MAX_OPEN_CONNS` is at least 4 (the worker lock, the backup lock, a snapshot and a
    request each hold a connection). Each replica also keeps one connection outside that pool,
    listening for the other replicas' wakes (PostgreSQL `LISTEN`); count it in
    `max_connections`.
- `KY_DB_MAX_IDLE_CONNS` defaults to `KY_DB_MAX_OPEN_CONNS`: a replica keeps the connections a
  burst opened instead of reconnecting for the next one, and closes a connection unused for five
  minutes. Count `KY_DB_MAX_OPEN_CONNS` per replica in `max_connections`, as before.
- Each connection attempt gives up after 5 seconds unless `KY_DB_DSN` sets a nonzero
  `connect_timeout`. Each pooled connection is replaced at its own time between 80% and 100% of
  the connection lifetime (`database.conn_max_lifetime`, 15 minutes by default).
- On a single-tenant server `KY_CALENDAR_MAX_BYTES_TOTAL` defaults to 40 MiB on PostgreSQL as on
  SQLite, so nobody can outgrow every capsule. It caps calendar-object bytes only; it does not guarantee that
  the whole database fits in a capsule (the audit log, change history and indexes add to it). An
  existing PostgreSQL install already above 40 MiB must set a higher value, or new calendar
  writes are refused (507). The per-owner default follows it: a tenth, 4 MiB per user or group
  calendar (it was 16 MiB on PostgreSQL); set `KY_CALENDAR_MAX_BYTES_PER_USER` to keep more. See
  what the instance holds with `docker compose exec postgres psql -U postgres -d ky_server -c 'SELECT bytes FROM calendar_usage'`.
  A capsule still carries at most 256 MiB, and the log warns at 80%.
- With `KYCALENDAR_TENANCY=multi` there is no cap for the whole install: leave
  `KY_CALENDAR_MAX_BYTES_TOTAL` unset or `0`, any other value refuses the start.
  `KY_CALENDAR_MAX_BYTES_PER_USER` is `0` (no such cap) by default too; each organization's storage
  pool and its own `max_bytes_per_user`, both from KyIdentity, bound what it stores. Such a server
  makes no capsules, so none can be outgrown: back up PostgreSQL and the object storage
  ([RECOVERY.md](RECOVERY.md)).
- Installer-managed deployments (`apply-setup`) are single-server SQLite; `apply-setup` is
  refused on PostgreSQL (`--check` still inspects).
- A mixed-version rolling upgrade is not supported: stop every old replica first
  ([why](#stop-every-old-server-first)). In particular, turn
  KyCalendar off for an organization in KyIdentity only when every replica knows the `paused` account
  state, and let KyIdentity send `ky_reason` only after that. An older image takes a paused person
  for a disabled one: it ends their sessions and tells their phones to erase. So don't go back to an
  older image while anyone is paused either: turn the app on again first and check that
  `SELECT COUNT(*) FROM users WHERE status = 'paused'` returns 0.
  Update every KyCalendar replica before a KyIdentity that sends the sign-out reason `access_revoked`,
  and before KyIdentity is restored from a backup: an older replica makes the browsers it signs out
  delete their calendar key.
- On a multi-tenant server, set `KYCALENDAR_INVITATIONS=plan` only after **every** server runs a version
  that knows the setting: first update them all with it unset (or `off`), then change it as a shared
  setting ([below](#shared-and-per-host-settings)). An older server beside them would still save and
  delete events that have guests without telling anybody. Don't go back to an older version either while
  it is `plan`: set it to `off` first.
- `KYCALENDAR_INVITATIONS=outside` also lets members invite people outside by ordinary mail, sent by KyPost
  from their own mailbox. Set it only after every server runs a version that knows the value (an older one
  doesn't start with it), KyPost is linked and serves calendar mail of version 2, and the release you run
  pins KyPost's sending key. To go back, set `plan` or `off`; messages that KyPost has are still followed to
  their end.
- `KYCALENDAR_SHARING=true` lets members of a multi-tenant server share their own calendars:
  [Sharing calendars](#sharing-calendars-on-a-multi-tenant-server).

### Sharing calendars on a multi-tenant server

`KYCALENDAR_SHARING` is `false` by default. While it is, the browser doesn't offer to share a calendar and the
server refuses new shares and more access.

**Before you switch it on**, every server must run a version whose browser app can share calendars and stop it
again (this one or a newer one). Earlier versions know the setting too, but

- they take encrypted parts of an entry that a newer one refuses, and a newer one keeps those as they are;
- they refuse the new key a calendar gets when somebody's access ends, so the calendar stays view only until it is
  loaded from a newer server.

So, in this order:

1. [Stop every old server](#stop-every-old-server-first), start the new version everywhere with the switch off.
2. Change `KYCALENDAR_SHARING` to `true` as a [shared setting](#shared-and-per-host-settings): stop every server,
   change it on all of them, record it once, start them.
3. Members see *Share* beside their own calendars after the next load of the page. Calendar apps that are older than
   this version may keep a calendar closed once its key was changed. They erase nothing, and open it after an update.

**The way back** is the switch: set it to `false` the same way. Nobody new gets access and nobody gets more. Calendars
that are shared stay shared; their owners still see with whom, and can lower or stop it. Turning the switch off ends no share by
itself. Don't go back to an earlier version while calendars are shared: it doesn't have the checks above.

### Stop every old server first

Stop every server of the old version before the first one of the new version starts. The new one brings the
database up to date when it starts. An old server isn't refused on the newer database: it would run on, but it
doesn't know what was added. The same holds for as long as you go back to an older version.

What a server of an older version does wrongly beside or after the new one, on every install (in brackets the migration):

- **Sign-outs on purpose (65).** It doesn't record that somebody signed a phone out on purpose, or removed it.
  The phone hears only that its session ended, and keeps its copy.
- **People removed before their first sign-in (66).** It forgets the removal, so a sign-in under way can still
  make an account.
- **Backups (66, 72).** The ones it takes fail.
- **Signed requests.** It refuses what a page or client of this version signs, and takes the signature used before,
  which doesn't cover the content of a request. This has no migration, so stop the old servers here too. Then reload
  every open Calendar page: a tab opened before the update still shows its old message ("Calendar could not confirm
  the save"), keeps the text that was typed, and stores nothing until it is reloaded. Copy the text before you reload.

On a multi-tenant server also:

- **Restored databases.** It neither checks nor writes the restore mark ([Restore](RESTORE.md)). It serves a
  restored database that `fence-restored-database` hasn't been run on.
- **Disabled people (62).** Somebody disabled through it doesn't come back when KyIdentity enables them again.
- **Deleted people.** It doesn't free their username for the next person.
- **Guests (63).** It sends queued messages about events with guests without checking again whom they go to.
- **Phones of a deleted organization (64).** If it does the final deletion, the phones are never told to erase
  their copy. This can't be repaired later.
- **Subscribed calendars (67).** What it stores can be taken for unchanged later, until the feed changes again.
- **Export while the plan is unpaid (68).** It reads the list of organizations without this permission. Organizations
  that are already suspended then have no export until KyIdentity changes something about them.
- **Guests outside (69).** It doesn't start while `KYCALENDAR_INVITATIONS` is `outside`. With another value it never
  asks KyPost what became of mail to guests, so that stays open in the event.
- **Groups (71).** When somebody leaves a group through it, the next key of the group's calendars gets no room
  beyond the ordinary limit on key data.
- **Changes made on a phone (72).** It refuses them, and it can't register a phone's key. What phones saved before
  stays and opens everywhere.

Two things can be repaired:

- **Somebody disabled before the update, or by an old server, can't sign in after being enabled again.**
  Multi-tenant: disable and enable them once more in KyIdentity. Single-tenant: an administrator enables them
  under Settings, People, as always.
- **No export for suspended organizations, because an old server ran after migration 68.** Stop every server, delete
  the mark up to which KyIdentity's list was read, and start only the new version, which reads the whole list again:

  ```sql
  DELETE FROM server_settings WHERE key = 'tenancy_orgs_since';
  ```

### Shared and per-host settings

At its first start a replica records a fingerprint of the settings all replicas must share,
each value keyed under a key derived from the encryption key, in the `server_settings` row
`replica_config_fingerprint`. A later start that differs refuses, naming the settings and
never their values. A different encryption key is reported alone and is never accepted.

- **Shared:** `KY_APP_URL`, `KY_APP_NAME`, `KY_ENV`, `KY_SESSION_SECRET`, the encryption key,
  `KY_COOKIE_SECURE`, `KY_COOKIE_DOMAIN`, `KY_RATE_LIMIT_EXEMPT_NETWORKS`, the CAPTCHA settings,
  SCIM, `KY_SSO_ENABLED`, `KY_KYSIGNON_*`, the SAML settings, `KYCALENDAR_SCHEDULING`, `KYCALENDAR_INVITATIONS`, `KYCALENDAR_SHARING`, the KyPost
  and KyMessages URL, secret-file contents and allow-private switches, `KYCALENDAR_BACKUP_DEPOSIT_INTERVAL`,
  `KYCALENDAR_BACKUP_ALLOW_PRIVATE_RECOVERY`, every `KY_CALENDAR_MAX_*` cap.
- **Per host:** `KY_HOST`, `KY_PORT`, `KY_DATA_DIR`, `KY_DB_DSN`, the pool sizes,
  `KY_TRUSTED_PROXIES`, `KYCALENDAR_BACKUP_DIR`, `KYCALENDAR_BACKUP_KEEP`, `KY_ADMIN_PASSWORD`
  (bootstrap only), `KY_AUDIT_RETENTION_DAYS` (the server that runs the scheduled jobs applies its own).

To change a shared setting: stop every replica, change it everywhere, record it once, start them:

```bash
docker compose run --rm --no-deps app accept-replica-config
```

It prints the names of the changed settings and writes an `admin.replica_config_accepted` audit
row. It refuses while a replica still runs, and it is never the way to change the encryption key.

### What replicas share, and what stays per process

Sign-in limits, DAV and MCP failure budgets, the office budget, CAPTCHA solutions and KyPost
event IDs live in the database on database time, so every replica counts against one limit. A
database that cannot answer a limit denies the request. Sign-in settings saved on one replica
reach the others within 10 seconds, and a sign-in that started under the old provider is
refused ("start again"); office networks follow the database within 5 seconds. The per-sender
invite-count window and the audit budget for unknown credentials are shared the same way, as is
the 64 MiB invitation byte budget.

Per process, because none of them limits a caller: the caches of KyIdentity and KyMessages
answers (suite apps, suite people, presence), which only save calls (the per-account limits on
those routes are shared); the import gate, which spreads load per process; the displayed count
of exempted requests; and each replica's own lookup of the KyPost and KyMessages links.

### Background work

One replica at a time runs the scheduled jobs (deliveries, meetings, suite groups,
subscriptions, pruning, and on a single-tenant server the backup schedule), elected by a PostgreSQL session lock that is
probed every second; a replica that loses its database connection stops them within about two
seconds, and the next owner waits three seconds before it starts. This is single ownership,
not exactly-once: the jobs are already idempotent (copies are written against their ETag, a
KyPost send carries the outbox key as its event ID, a KyMessages PUT reconciles). Every backup
run of a single-tenant server, scheduled, Back up now or CLI `deposit`/`export-capsule`, holds one `backup-run` lock: a
second answers 409 `busy` (the CLI exits 1). The library's seal and local-copy write cannot be
interrupted mid-call; that window is an upstream follow-up, so a run whose lock is lost while
sealing finishes that step before it stops.

### Load balancer

- Probe `GET /readyz` every second. It answers 503 while the replica drains or when the database
  does not answer within a second, with only a status word. `GET /livez` answers 200 whenever the
  process serves and never touches the database; restart on it, never on `/readyz`.
  `/healthz` stays the KyPulse health check.
- Multi-tenant: `/readyz` adds `"tenancy_sync":"failing"` to its 200 once no replica has finished
  reading KyIdentity's organizations for five minutes; a server that just started waits five minutes
  before it says so. Keep routing requests, but
  raise an alarm: after 24 hours without an answer every customer is refused.
- Retry only idempotent requests whose connection failed, never after a timeout.
- Upstream timeout about 15 seconds for ordinary requests, which end at 14 seconds with 503
  `request_timeout`. That 503 does not prove the request had no effect: check before retrying.
  The routes below keep longer budgets of their own. Give each a little more than its budget, so
  the server's own answer at the end of the budget still reaches the client:

  | Route | Server budget | Upstream timeout |
  |---|---|---|
  | `POST /api/backup/deposit`, `POST /api/backup/drill`, `POST /api/backup/export-capsule` | 16 minutes | 17 minutes |
  | `GET /api/export` (a member's download of their calendars) | 10 minutes | 11 minutes |
  | `POST /api/calendars/{id}/import` (CSV import) | 5 minutes | 6 minutes |
  | `POST /api/subscriptions`, `PATCH /api/subscriptions/{id}`, `POST /api/calendars/{id}/refresh` (published calendars) | 2 minutes | 3 minutes |
  | `POST /api/backup/pair-remote` | 1 minute | 2 minutes |
  | `/api/sso/kysignon/callback`, `PUT /api/admin/signin`, `POST /api/admin/signin/test`, `POST /api/book/{slug}/hold`, `POST /api/presence`, `GET /api/presence/me`, `PUT /api/presence/me`, `POST /api/suite/chat` | 20-second outbound client | 30 seconds |

  Simplest, and the only choice in Nginx Proxy Manager, which cannot set per-route timeouts on
  `{id}` paths: one 17-minute upstream timeout for the whole site (nginx `proxy_read_timeout 17m;`).
  The server still ends every ordinary request at 14 seconds itself.
- nginx and Nginx Proxy Manager passive health checks only notice failed connections; they cannot
  see `/readyz`, so they keep sending requests to a draining replica until it closes. That
  behaviour is not exercised here.

On SIGTERM a PostgreSQL replica turns `/readyz` to 503, refuses new deposits, drills and exports,
cancels its background work, keeps serving for 5 seconds, then drains requests for 5 seconds and
waits up to 10 seconds for cancelled work to record its outcome: 20 seconds, inside Compose's
30-second `stop_grace_period` and Kubernetes' default grace. SQLite skips the 5-second wait.

A Kubernetes sketch, **not executed** (KyCalendar's Kubernetes placement is optional):

```yaml
terminationGracePeriodSeconds: 30
readinessProbe: {httpGet: {path: /readyz, port: 8080}, periodSeconds: 1, timeoutSeconds: 2, failureThreshold: 1}
livenessProbe: {httpGet: {path: /livez, port: 8080}, periodSeconds: 10}
```

### Backups on replicas

This part is for a single-tenant server. A multi-tenant one makes no capsules and pairs with no
KyRecovery: back up its PostgreSQL database and its object storage instead
([RECOVERY.md](RECOVERY.md)).

On PostgreSQL a capsule carries a verified SQLite snapshot of the database as
`data/kycalendar.db`, the same member, parts and drill as on SQLite. `KYCALENDAR_BACKUP_DIR` is
per replica by default; a directory shared by every replica is also fine, because every write
and prune happens under the `backup-run` lock.

The recovery key pin lives in the database: a pin or a pairing also stores the key and its k-of-n,
sealed under a key derived from the encryption key. Each replica writes its own `recovery.pub`
from it at startup and before each run. A `recovery.pub` naming another key, or a record that does
not open, refuses every run and shows on **Backup & recovery**. A replica that reports the pinned
key unavailable usually just lacks the file: start once the replica that pinned it, or copy its
`data/recovery.pub` to this one.

To replace the pinned key on purpose, or to fix a mistyped k-of-n (pinning the same key with
another split is refused with 409 on both drivers), there is no button. Unpair first if paired,
stop every replica, delete the pin rows, remove `data/recovery.pub` on every replica host, start,
and pin again:

```bash
docker compose stop app
docker compose exec postgres psql -U postgres -d ky_server -c "DELETE FROM server_settings WHERE key IN ('kyrecovery_key_id','kyrecovery_threshold','kyrecovery_total_shares','kyrecovery_public_key')"
sudo rm ./data/recovery.pub   # on every replica host
docker compose up -d app
```

On SQLite run the same `DELETE` with the server stopped, using the host's `sqlite3` package (the
image has none), then give anything it wrote back to the data directory's owner (whatever that is,
rootless Docker included):

```bash
docker compose stop app
sudo sqlite3 -nofollow ./data/kycalendar.db "DELETE FROM server_settings WHERE key IN ('kyrecovery_key_id','kyrecovery_threshold','kyrecovery_total_shares','kyrecovery_public_key')"
sudo chown -R "$(stat -c %u:%g ./data)" ./data
sudo rm ./data/recovery.pub
docker compose up -d app
```

### Moving a SQLite install to PostgreSQL

Needs Docker Compose 2.34 or later (`docker compose version`): older releases refuse
`run --env-from-file` with `unknown flag`.

With the bundled `postgres` service (database `ky_server`, user `postgres`, its password
`KY_POSTGRES_PASSWORD` in `.env`):

```bash
docker compose stop app                                  # it checkpoints its -wal
docker compose --profile postgres up -d postgres         # --no-deps below needs it running
(umask 077; cat > migration.env)                         # paste the line below without its #, then Ctrl-D
# KY_MIGRATE_POSTGRES_DSN=postgres://postgres:<KY_POSTGRES_PASSWORD>@postgres:5432/ky_server?sslmode=disable
docker compose run --rm --no-deps --env-from-file migration.env app migrate-postgres --check --source /app/data/kycalendar.db
docker compose run --rm --no-deps --env-from-file migration.env app migrate-postgres --source /app/data/kycalendar.db
```

The address stays in a mode-600 file, never in argv or shell history. It is a URL: a password
holding `@`, `/`, `:` or another reserved character must be percent-encoded there (or use a hex
password, `openssl rand -hex 24`). `--check` verifies and
rolls back. The copy is one transaction under the bootstrap lock: it refuses a database that
already holds data, a newer schema, a running server and an unflushed `-wal`, never writes the
source, checks it, compares every table row for row before it commits and moves the audit
sequence past the copied rows.

Then add to `.env` and start the app with `docker compose up -d`; it keeps
`data/encryption.key` and `data/recovery.pub`:

```bash
COMPOSE_PROFILES=postgres          # every up and down now includes the postgres service
KY_DB_DRIVER=postgres
KY_DB_DSN=postgres://postgres:<KY_POSTGRES_PASSWORD>@postgres:5432/ky_server?sslmode=disable
KYCALENDAR_SCHEDULING=false        # or true if KyPost is linked
KY_SESSION_SECRET=<keep yours; if unset: openssl rand -hex 32>
```

Without `COMPOSE_PROFILES`, a plain `docker compose down` leaves PostgreSQL running and the next
`docker compose up -d` starts the app alone, which restarts in a loop on `lookup postgres: no
such host`. With it set, one such restart after a reboot, while PostgreSQL comes up, is normal.
PostgreSQL requires `KY_SESSION_SECRET` in every `KY_ENV`; setting it for the first
time signs everyone out once.

`docker-compose.yml` passes `KY_DB_DRIVER`, `KY_DB_DSN`, `KY_ENCRYPTION_KEY`,
`KY_DB_MAX_OPEN_CONNS` and the calendar caps from `.env`. `scripts/check-postgres-cutover.sh` runs
these steps through `docker-compose.yml` with the built image in CI, including
`accept-replica-config`.

- **Retry:** a target that already holds data is refused, including one a PostgreSQL start
  already wrote an `admin` into. Empty it and run again:
  `docker compose stop app && docker compose exec postgres psql -U postgres -c 'DROP DATABASE ky_server' -c 'CREATE DATABASE ky_server'`
  (the app holds connections, so the drop fails while it runs).
- **Roll back:** stop the app, remove `KY_DB_DRIVER` and `KY_DB_DSN` from `.env`, start. The SQLite
  file was never written, so it is as you stopped it; anything written on PostgreSQL since stays
  there.

### PostgreSQL 17 to 18

The bundled `postgres` service runs PostgreSQL 18. PostgreSQL 18 cannot open a 17 data
directory, so an install that ran the 17 service moves its data on the next
`docker compose up` (with `COMPOSE_PROFILES=postgres`, or `--profile postgres`), by itself:

1. `postgres-17-dump`, a one-shot on the 17 image with no network, starts 17 on the old
   `pgdata` volume and writes `pg_dumpall` into the new `postgres` volume at
   `upgrade-from-17/dump.sql`. It only reads the 17 data; it never deletes or reinitialises it.
2. `postgres` (18) restores that dump into a new cluster at `18/docker` in the `postgres`
   volume, then starts normally. Roles and passwords come across, so `KY_DB_DSN` is unchanged.

Every later `up` sees the move is done and skips both steps; a fresh install just initialises 18.

- **Disk:** about twice the 17 data, free on the volume's filesystem (the dump plus the new
  cluster). With less, the one-shot stops with the space it needs and writes nothing; free space
  and run `up` again.
- **Time:** dump and restore scale with the data: seconds for a typical install, longer for
  gigabytes. The app restarts until PostgreSQL accepts connections, as after a reboot.
- **A failed restore** never leaves an empty database: PostgreSQL 18 stops without a cluster and
  the next start tries again. `docker compose logs postgres-17-dump postgres` says why.
- **`postmaster.pid exists`:** the one-shot refuses while anything else still runs 17 on
  `pgdata` (Compose stops the old `postgres` container first; a `docker compose run` or another
  project may not). Run `docker compose stop postgres`, then `up` again.
- **Roll back:** stop everything, restore the previous `docker-compose.yml` (the release you ran
  before), and `docker compose up -d`. 17 starts on the untouched `pgdata` volume; anything
  written on 18 since stays only in the `postgres` volume.
- **Back to 18 after a rollback:** once 17 has run again, the next `up` with this file refuses:
  `postgres-17-dump` exits with `PostgreSQL 17 has run on ... since it was moved to 18` and
  PostgreSQL 18 does not start, because 18 lacks what 17 wrote since. Choose one, then
  `docker compose up -d` again (nothing is deleted either way):
  - **Move 17 again** (keeps what 17 wrote; what was written on 18 before the rollback stays
    only in the renamed cluster): `docker compose down`, then
    `docker compose run --rm --no-deps --entrypoint sh postgres-17-dump -c 's=.replaced-$(date +%Y%m%d%H%M%S); mv /pg18/18 /pg18/18$s && if [ -e /pg18/upgrade-from-17 ]; then mv /pg18/upgrade-from-17 /pg18/upgrade-from-17$s; fi'`
    (renames `18/`, and `upgrade-from-17/` if you have not removed it, with a dated suffix).
  - **Keep 18 as it is** (what 17 wrote since stays only in `pgdata`):
    `docker compose run --rm --no-deps --entrypoint rm postgres-17-dump /pg18/18/moved-from-17.checkpoint`.
- **Clean up, when you are satisfied** (your choice; nothing removes these for you):
  `docker compose exec postgres rm -r /var/lib/postgresql/upgrade-from-17` removes the dump. It is
  safe: 18 keeps starting, and a later rollback is still caught on the way back, because the
  marker lives at `18/moved-from-17.checkpoint`. Removing the 17 data is a separate step:
  `docker volume rm <project>_pgdata` (see `docker volume ls`) removes it and with it the
  rollback. Keep the `postgres-17-dump` service: once the move is done it exits at once.

`scripts/test-postgres-17-to-18.sh` proves this in CI through `docker-compose.yml`: real 17
data from the previous service definition, the move, rollback, the refusal after 17 ran again
and both ways on, rerun, the dump clean-up (with a rollback after it), a bad dump and a fresh install. `scripts/postgres-17-to-18.sh` is the shared Ky upgrade kit, byte-identical across repos.

## Sealed export signing key

Exporting an organization with sealed calendars (`kycalendar export-org`) signs a snapshot
commitment (`commitment.json`) with a hybrid ML-DSA-65 + Ed25519 keypair so members can verify the
archive offline with `kycalendar-open-export -export-key <pubkey-file>`.

### Provisioning

1. **Generate the keypair on the operator's own machine** (never in CI or shared logs):

   ```sh
   kycalendar export-signing-key generate -out /secure/path/export-signing.key -pub-out /secure/path/export-signing.pub
   ```

   This writes the 64-byte hex seed pair atomically with mode `0600` (refusing to overwrite an
   existing file), writes the base64 public key to `-pub-out` (refusing to overwrite or follow a
   symlink), and prints only the key ID — private key material is never printed or logged. Omit
   `-pub-out` to write the base64 public key to standard output instead.
2. **Derive the public key from an existing private key at any time:**

   ```sh
   kycalendar export-signing-key public -in /secure/path/export-signing.key -out /secure/path/export-signing.pub
   ```

   (`-in` falls back to `KY_EXPORT_SIGNING_KEY_FILE` when omitted; omitting `-out` writes the base64
   public key to standard output and the key ID to standard error.)
3. **Provision the private key for `export-org`:** store `/secure/path/export-signing.key` at mode
   `0600`, owned by the account that runs `kycalendar export-org`, and pass it via
   `-signing-key /secure/path/export-signing.key` or `KY_EXPORT_SIGNING_KEY_FILE`. `export-org`
   refuses key files readable by group or other users, symlinks, or non-regular files.
4. **Publish the public key out-of-band:** distribute `export-signing.pub` and its key ID over an
   authenticated channel separate from the archive itself (for example your organization's
   documentation or release notes). Members verify and open an export with:

   ```sh
   kycalendar-open-export -in <export-dir> -out <opened-dir> -export-key export-signing.pub -org <org-id> -recovery-code -
   ```

### Rotation

- **Planned rotation:**
  1. Generate a fresh keypair at a new path on the operator's machine (`kycalendar export-signing-key generate -out export-signing-2027.key -pub-out export-signing-2027.pub`). Never overwrite the previous keyfile in place.
  2. Publish the new public key and its key ID alongside the previous public key (labelled with their key IDs and active date ranges) before switching `export-org` (`-signing-key` or `KY_EXPORT_SIGNING_KEY_FILE`) to the new private key.
  3. Keep retired, non-compromised public keys archived so members can still verify older archives against the key recorded in `commitment.json`'s `key_id`.
  4. Delete the retired private key once no further exports need it.
- **Compromise response:**
  1. Stop signing with the affected key immediately and remove its private key from export hosts.
  2. Generate and provision a replacement keypair as above and publish its public key.
  3. Re-export any organizations whose archives are still needed under the new key, and instruct members to verify with the new `-export-key <new-pubkey-file>` and `-not-before <RFC3339>` set to the re-export time so archives signed by the retired key are rejected.
