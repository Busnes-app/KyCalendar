#!/usr/bin/env bash
# Two brand-new people go through every hosted app in Chromium; NEWCOMER.md says what must be true first.
#
#   newcomer.sh              the run, against the service NEWCOMER_ID names (needs Docker and a terminal)
#   newcomer.sh rehearse     the same script on a throwaway install (needs Docker and Go; on Major: kslot)
#   newcomer.sh forget       deletes the passwords, passkeys and browser profiles a stopped run left here
set -euo pipefail
cd "$(dirname "$0")"
state=newcomer-state
case "${1:-run}" in
rehearse)
  E2E_NEWCOMER=1 exec go test -tags kye2e -count=1 -timeout 90m -v -run '^TestNewcomer$' . ;;
forget)
  exec docker volume rm -f "$state" ;;
run) ;;
*)
  sed -n '2,6p' "$0"; exit 64 ;;
esac
: "${NEWCOMER_ID:?the address of the identity service; see NEWCOMER.md}" "${NEWCOMER_MAIL_DOMAIN:?the domain of the new addresses}"
out="${NEWCOMER_OUT:-$PWD/artifacts/newcomer-$(date -u +%Y%m%d-%H%M%S)}"
mkdir -p "$out"
chmod 777 "$out" # Chromium runs as another user
docker build -q -t kye2e/newcomer images/browser >/dev/null
# Only the names go on the command line: the values stay in the environment.
names=()
while IFS= read -r name; do
  case "$name" in NEWCOMER_OUT | NEWCOMER_STATE) ;; NEWCOMER_*) names+=(-e "$name") ;; esac
done < <(compgen -e)
echo "Results: $out/report.md"
exec docker run --rm -it --memory 2g --shm-size 256m -v "$state:/profile" -v "$out:/out" "${names[@]}" --entrypoint node kye2e/newcomer /suite/newcomer.mjs
