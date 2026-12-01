#!/usr/bin/env bash
# Proves the documented SQLite -> PostgreSQL cutover (docs/RUNNING.md, spec AC27) through the
# shipped docker-compose.yml, with the documented commands:
#   1. a SQLite install with the bootstrap admin, a person, a calendar and an event;
#   2. `docker compose stop app` exits 0 and leaves no kycalendar.db-wal;
#   3. the bundled postgres profile; `docker compose run --rm --no-deps --env-from-file
#      migration.env app migrate-postgres --check` then without --check: the source digest is
#      unchanged, and a repeat is refused;
#   4. .env switched to PostgreSQL, `docker compose up -d app`: /readyz 200, the admin signs
#      in and the person reads the event;
#   5. Back up now writes a local capsule and backup-drill passes;
#   6. with the app stopped, `accept-replica-config` runs;
#   7. with COMPOSE_PROFILES=postgres in .env, a plain `docker compose down` stops PostgreSQL too
#      and a plain `docker compose up -d` brings both back, serving the same data.
# A test override changes only what a throwaway run needs: the image under test, unique
# names, a random loopback port, named volumes, an --internal network for the shipped PostgreSQL
# 18, empty push relay variables and no CAPTCHA. Everything this run made is removed on exit.
#
# Usage: scripts/check-postgres-cutover.sh [image]   (default kycalendar:ci)
set -euo pipefail

image=${1:-kycalendar:ci}
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
run_id=$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')
name=kycal-cutover-$run_id
work=$(mktemp -d)

dc() { docker compose -p "$name" --project-directory "$work" -f "$repo/docker-compose.yml" -f "$work/override.yml" "$@"; }

cleanup() {
  dc --profile postgres down -v --remove-orphans >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
# The compose file mounts ./scripts/postgres-17-to-18.sh from the project directory.
mkdir "$work/scripts" && cp "$here/postgres-17-to-18.sh" "$work/scripts/"

fail() {
  echo "cutover check failed: $*" >&2
  dc --profile postgres logs --tail 40 >&2 2>/dev/null || true
  exit 1
}

cat >"$work/override.yml" <<EOF
services:
  app:
    image: $image
    container_name: $name-app
    ports: !override
      - "127.0.0.1::8080"
    environment:
      - PUSH_RELAY_URL=
      - APNS_RELAY_URL=
      - KY_CAPTCHA_PROVIDER=none
    volumes: !override
      - data:/app/data
      - backups:/app/backups
    networks: [default, db]
  postgres:
    container_name: $name-pg
    ports: !reset []
    networks: [db]
networks:
  db:
    internal: true
volumes:
  data:
  backups:
EOF

umask 077
session_secret=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
password=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
dsn="postgres://postgres:$password@postgres:5432/ky_server?sslmode=disable"
# Credentials live in .env and migration.env (mode 600), never on a command line.
cat >"$work/.env" <<EOF
KY_SESSION_SECRET=$session_secret
KY_ADMIN_PASSWORD=Cutover-Admin-Pass-1
KYCALENDAR_SCHEDULING=false
KY_POSTGRES_PASSWORD=$password
EOF
printf 'KY_MIGRATE_POSTGRES_DSN=%s\n' "$dsn" >"$work/migration.env"

base() { echo "http://127.0.0.1:$(dc port app 8080 | sed 's/.*://')"; }
# Sets url once the app answers. The port is looked up each try: a restart (the app may
# start before PostgreSQL accepts connections) publishes a new random host port.
ready() {
  for _ in $(seq 1 60); do
    url=$(base)
    if python3 "$here/cutover-client.py" ready "$url" 2>/dev/null; then return 0; fi
    sleep 1
  done
  return 1
}
# Reads the data volume with no network. The app image has no shell: the shipped PostgreSQL
# 18 image (Alpine, digest-pinned in docker-compose.yml) does.
pg_image=$(sed -n 's/^ *image: \(postgres:18[^ ]*\)$/\1/p' "$repo/docker-compose.yml")
[ -n "$pg_image" ] || fail "no postgres:18 image in docker-compose.yml"
inspect() { docker run --rm --network none -v "${name}_data:/app/data" "$pg_image" sh -c "$1" 2>/dev/null; }

echo "1. SQLite install with the bootstrap admin, a person, a calendar and an event"
dc up -d app >/dev/null 2>&1 || fail "docker compose up failed"
ready || fail "the SQLite server never became ready"
printf 'Cutover-Temp-Pass-1\n' | dc exec -T app /app/kycalendar create-user -username ann >/dev/null 2>&1 ||
  fail "create-user failed"
python3 "$here/cutover-client.py" seed "$url" || fail "could not write the event on SQLite"

echo "2. docker compose stop app"
dc stop app >/dev/null 2>&1
code=$(docker inspect -f '{{.State.ExitCode}}' "$name-app")
[ "$code" = 0 ] || fail "the server exited $code on stop"
inspect 'test ! -s /app/data/kycalendar.db-wal' || fail "the stopped server left kycalendar.db-wal behind"
before=$(inspect 'sha256sum /app/data/kycalendar.db' | cut -d' ' -f1)

echo "3. the postgres profile, then migrate-postgres --check and the copy"
dc --profile postgres up -d postgres >/dev/null 2>&1 || fail "the postgres service did not start"
for _ in $(seq 1 60); do
  # The image initialises on a socket-only server first; TCP means the real one is up.
  if dc exec -T postgres pg_isready -q -h 127.0.0.1 -U postgres; then break; fi
  sleep 1
done
dc exec -T postgres pg_isready -q -h 127.0.0.1 -U postgres || fail "PostgreSQL never became ready"
migrate() { dc run --rm --no-deps -T --env-from-file "$work/migration.env" app migrate-postgres "$@" --source /app/data/kycalendar.db 2>&1; }
out=$(migrate --check) || fail "migrate-postgres --check failed: $out"
case $out in *"Check passed"*) ;; *) fail "unexpected --check output: $out" ;; esac
out=$(migrate) || fail "the migration failed: $out"
case $out in *"every table verified"*) ;; *) fail "unexpected migration output: $out" ;; esac
case $out in *"$password"*) fail "the migration printed the database password" ;; esac
after=$(inspect 'sha256sum /app/data/kycalendar.db' | cut -d' ' -f1)
[ "$before" = "$after" ] || fail "the migration changed the SQLite file"
inspect 'test ! -e /app/data/kycalendar.db-wal && test ! -e /app/data/kycalendar.db-shm' || fail "the migration left -wal or -shm"
if again=$(migrate); then
  fail "a second migration into the populated database succeeded"
fi
case $again in *"already holds data"*) ;; *) fail "the repeat was refused for another reason: $again" ;; esac

echo "4. .env switched to PostgreSQL; the app starts on it"
printf 'COMPOSE_PROFILES=postgres\nKY_DB_DRIVER=postgres\nKY_DB_DSN=%s\n' "$dsn" >>"$work/.env"
dc up -d >/dev/null 2>&1 || fail "docker compose up on PostgreSQL failed"
ready || fail "the server never became ready on PostgreSQL"
python3 "$here/cutover-client.py" verify "$url" || fail "the migrated data is not served"
dc logs app 2>&1 | grep -qF "$password" && fail "the server logged the database password"

echo "5. Back up now writes a local capsule, and backup-drill passes"
python3 "$here/cutover-client.py" backup "$url" "$repo/internal/backup/testdata/pairing-v050.json" ||
  fail "Back up now failed on PostgreSQL"
drill=$(dc exec -T app /app/kycalendar backup-drill 2>&1) || fail "backup-drill failed: $drill"
case $drill in *PASSED*) ;; *) fail "backup-drill did not pass: $drill" ;; esac

echo "6. accept-replica-config with the app stopped"
dc stop app >/dev/null 2>&1
accepted=$(dc run --rm --no-deps -T app accept-replica-config 2>&1) || fail "accept-replica-config failed: $accepted"
case $accepted in *"Replica configuration"*) ;; *) fail "unexpected accept-replica-config output: $accepted" ;; esac

echo "7. plain docker compose down and up -d"
out=$(dc down 2>&1) || fail "docker compose down failed: $out"
case $out in *"still in use"*) fail "docker compose down left the network in use: $out" ;; esac
left=$(docker ps -aq --filter "label=com.docker.compose.project=$name")
[ -z "$left" ] || fail "docker compose down left containers running"
dc up -d >/dev/null 2>&1 || fail "the plain docker compose up failed"
ready || fail "the server never became ready after a plain up"
python3 "$here/cutover-client.py" verify "$url" || fail "the data is not served after a plain down and up"

echo "cutover check passed through docker compose: source digest $before unchanged, event served from PostgreSQL, capsule written and drilled, plain down and up keep PostgreSQL"
