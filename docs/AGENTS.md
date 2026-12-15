# KyCalendar documentation

## Purpose

Own the product's user manual and documentation workflow.

## Ownership

- `agents/` owns detailed agent guidance split from the root `AGENTS.md`.

- `src/` owns manual chapters; existing reference documents and plans retain their own scope.
- Root README owns the product entry point; CONTRIBUTING.md and SECURITY.md own their policies.

## Local Contracts

- `book.toml` and `src/` own the user manual; `src/SUMMARY.md` lists every chapter.
- Describe implemented behavior and preserve release/readiness limits. Root README and referenced runbooks remain authoritative for exact commands and policy.
- Keep setup, user tasks, troubleshooting, security references and contribution guidance current when product behavior changes.
- `book/` is generated and ignored. `.github/workflows/docs.yml` builds/checks the book and uploads an artifact; public-site publication is separate.
- Verify with `mdbook build docs` and `python3 docs/check-links.py` from the repository root. The checker validates generated local links/anchors, not external URLs.

- The client E2EE spec records the hosted slot and signer contract. The hosted web design owns its wire protocol, capability matrix and staging gates. Keep operator-facing claims tied to shipped behavior.
- The Android design (`superpowers/specs/2026-12-15-calendar-android-design.md`, draft) owns the verified-client reset that the hosted web design's CW6 defers. No verified non-web client ships before that design is councilled and built.

## Work Guidance

- Use task-based language for users. Link detailed configuration and contributor material from their own chapters.

## Verification

- `mdbook build docs`
- `python3 docs/check-links.py`

## Child DOX Index

None.
