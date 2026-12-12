#!/usr/bin/env bash
# Fail if a tracked file is a compiled executable (OpenSSF Scorecard Binary-Artifacts).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

types='application/(x-(executable|pie-executable|sharedlib|object|archive|mach-binary|dosexec)|vnd\.microsoft\.portable-executable|java-archive|x-java-applet|wasm)$'
# Hosted Calendar embeds its reproducibly built client module. The embedded-asset
# tests require exactly one module, pin it to the entry and CI rebuilds its bytes.
found=$(git ls-files -z | sed -z 's|^|./|' | xargs -0 -r file --mime-type -- | grep -E "$types" | grep -Ev '^\./web/hosted/dist/assets/calendar-[A-Za-z0-9_-]+\.wasm:[[:space:]]+application/wasm$' || true)
if [ -n "$found" ]; then
  echo "Compiled binaries are tracked; build them from source instead:" >&2
  echo "$found" >&2
  exit 1
fi
