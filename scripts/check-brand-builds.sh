#!/usr/bin/env bash
# Usage: scripts/check-brand-builds.sh (from the repo root, after `npm run build` in web/)
# The public build (committed web/dist) is Ky and only KY_BRAND=krotri builds Krotri (ky-ui
# README "Brand"). Each build's title and install manifest pass ky-ui `check-brand --built` and
# name its own product; its bundle names no other brand. The bundles skip `--built` because ky-ui
# itself ships the lowercase `krotri` catalog tag and CSS selector, which that check counts as copy.
set -euo pipefail
krotri=$(mktemp -d)
trap 'rm -rf "$krotri"' EXIT
(cd web && KY_BRAND=krotri npx vite build --outDir "$krotri" --emptyOutDir --logLevel warn)
check() { # profile dist title manifest-name foreign-name
  KY_BRAND=$1 node web/src/ky-ui/check-brand.mjs --built "$2/index.html" "$2/manifest.json"
  grep -q "<title>$3</title>" "$2/index.html" || { echo "::error::$2/index.html: title is not $3" >&2; exit 1; }
  # shellcheck disable=SC2016 # the single quotes keep the JavaScript from the shell
  node -e 'const m = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")); if (m.name !== process.argv[2]) throw new Error(`${process.argv[1]}: name ${m.name}`)' "$2/manifest.json" "$4"
  if grep -l "$5" "$2"/assets/*.js; then echo "::error::the $1 bundle names $5" >&2; exit 1; fi
  grep -q "$3" "$2"/assets/*.js || { echo "::error::the $1 bundle never names $3" >&2; exit 1; }
}
check ky web/dist KyCalendar KyCalendar 'Krotri'
check krotri "$krotri" 'Krotri Calendar' 'Krotri Calendar' 'name:.KyCalendar.'
echo "check-brand-builds: Ky and Krotri builds clean"
