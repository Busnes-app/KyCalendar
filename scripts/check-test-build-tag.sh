#!/usr/bin/env bash
# The suite end-to-end build tag (kye2e) and the private hosted build tag (kyhosted) open
# multi-tenant startup, so they may appear only in the gate files, e2e/, docs and these checks,
# and no release path may pass build tags at all
# (docs/superpowers/specs/2026-11-24-multi-tenant-e2e-design.md, Mechanism).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
tag=kye2e
fail=0

stray=$(git grep -l -i -e "$tag" -e kyhosted -- . \
  ':!internal/config/gate_release.go' ':!internal/config/gate_kye2e.go' ':!internal/config/gate_kye2e_test.go' \
  ':!internal/config/gate_hosted.go' ':!internal/config/gate_hosted_test.go' ':!cmd/server/gate_hosted_test.go' \
  ':!web/embed_public.go' ':!web/embed_public_test.go' ':!web/embed_hosted.go' ':!web/embed_hosted_test.go' \
  ':!e2e/' ':!*.md' ':!scripts/check-test-build-tag.sh' ':!scripts/check-release-image.sh' || true)
if [ -n "$stray" ]; then
  echo "::error::the $tag or kyhosted build tag appears outside the gate files and e2e/:" >&2
  echo "$stray" >&2
  fail=1
fi

# A -tags (or GOFLAGS) in a release path would let a release build pass the tag without editing
# a gate file. git describe --tags is the only other use of the word there.
mapfile -t release < <(git ls-files -- Makefile 'Dockerfile*' '*/Dockerfile*' 'docker-compose*.yml' \
  .github/workflows/ci.yml .github/workflows/release-image.yml .github/workflows/dependency-release.yml | grep -v '^e2e/')
if found=$(grep -n -H -E -- '(^|[^[:alnum:]_])-{1,2}tags([=[:space:]"]|$)|GOFLAGS' "${release[@]}" | grep -v 'git describe'); then
  echo "::error::a release path passes build tags:" >&2
  echo "$found" >&2
  fail=1
fi

# The three gate files exist and say what they must.
gate() { # file build-line multiTenantBuild hostedBuild
  { grep -qx "//go:build $2" "$1" && grep -qx "const multiTenantBuild = $3" "$1" && grep -qx "const hostedBuild = $4" "$1"; } ||
    { echo "::error::$1 must be //go:build $2 with multiTenantBuild = $3, hostedBuild = $4" >&2; fail=1; }
}
gate internal/config/gate_release.go '!kye2e && !kyhosted' false false
gate internal/config/gate_kye2e.go 'kye2e && !kyhosted' true false
gate internal/config/gate_hosted.go 'kyhosted && !kye2e' true true
[ "$fail" -eq 0 ] || exit 1

# The test build opens the gate, and only under a .test issuer (the untagged suite checks the
# release build refuses).
go test -count=1 -tags "$tag" -run '^TestE2EBuild' ./internal/config/
# The hosted build runs only multi, only with its own issuers and commands, and serves the Krotri
# web app; both tags together do not compile.
go vet -tags kyhosted ./...
go test -count=1 -tags kyhosted -run '^TestHostedBuild' ./internal/config/ ./cmd/server/
go test -count=1 -tags kyhosted ./web/
if out=$(go build -tags "$tag",kyhosted ./internal/config/ 2>&1); then
  echo "::error::kye2e and kyhosted together compiled; they must not" >&2; exit 1
fi
grep -q 'undefined: multiTenantBuild' <<<"$out" || { echo "::error::kye2e,kyhosted failed for another reason:" >&2; echo "$out" >&2; exit 1; }
# Until P8 builds client-side E2EE (owner decision D2) the hosted binary refuses to start, and
# -ldflags -X cannot open it (the linker refuses -X on the bool var outright); the kye2e binary
# still starts. P8 flips the const and this check.
grep -qx 'const sealedModeComplete = false' internal/config/hosted.go ||
  { echo "::error::internal/config/hosted.go: sealedModeComplete must be the const false until P8" >&2; exit 1; }
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
pkg=github.com/Busnes-app/kycalendar/internal/config
go build -tags kyhosted -ldflags "-X $pkg.sealedModeComplete=true" -o "$bin/hosted" ./cmd/server
if out=$(KYCALENDAR_TENANCY=multi "$bin/hosted" version 2>&1) || ! grep -q 'requires client-side E2EE' <<<"$out"; then
  echo "::error::the hosted binary started without client-side E2EE: $out" >&2; exit 1
fi
go build -tags "$tag" -o "$bin/kye2e" ./cmd/server
KYCALENDAR_TENANCY=multi "$bin/kye2e" version
# Default CodeQL discovery needs an untagged package. The tagged harness must compile too.
go -C e2e/suite list .
go -C e2e/suite vet -tags "$tag" ./...
# Its Docker-free unit tests run untagged; the stack tests skip without the tag.
go -C e2e/suite test -count=1 ./...
