# Project Overview

`91` is a self-hosted private video site. It indexes videos stored on many cloud drives and plays them in the browser, deployed as a single service (native `install.sh` + `91` management command, or Docker Compose; default port `9191`).

- **Sources**: cloud drives (Quark, 115, PikPak, 123, WoPan, 139, Guangya, OneDrive, Google Drive), WebDAV, local storage/uploads, Telegram, and user-imported crawler scripts (`crawler.v3` protocol).
- **Library**: scheduled drive scanning and cleanup, tagging, deduplication, and generated cover/preview resources.
- **Playback**: direct-link playback where a drive allows it to save server bandwidth, otherwise proxied/HLS relay; short-video (TikTok-style) browsing mode and one-time "burn after viewing" sharing.
- **Frontends**: production UIs (`91-web`, `91-web-nostalgic`) live in separate repositories, are pinned by `frontend.lock.json`, and talk to the backend only through the HTTP API (`@91/client`).

## Repository Layout

- `backend/` — Go server (`cmd/server` entrypoint; `internal/` for API, media proxy, cloud drives, scanning, dedupe, previews, Telegram, static frontend serving). Pure-Go SQLite (`CGO_ENABLED=0`) with vendored dependencies in `backend/vendor/`.
- `sdk/` — `@91/client` framework-independent TypeScript SDK for the HTTP API.
- `examples/custom-frontend/` — Minimal example frontend consuming `@91/client`.
- `tests/` — Node/TypeScript tests covering SDK contracts, deployment/update/migration scripts, and CI/release workflows (including cross-language contract checks against `backend/`).
- `scripts/`, `Dockerfile`, `docker-compose*.yml`, `*.sh` — Build, SDK sync, packaging, and native/Docker deployment scripts.
- `docs/` — Architecture, protocol, and operations documentation. Before modifying a subsystem, check `docs/README.md` (and `backend/README.md` for local dev, configuration, and deployment details).

# Key Project Invariants

- **OpenAPI -> SDK contract**: `backend/internal/api/openapi.json` is the source of truth for HTTP routes and generated wire types. Go tests (`backend/internal/api/contract*_test.go`) enforce bidirectional route (except `/peer/*`) and DTO coverage, and `tests/clientContract.test.ts` checks SDK coverage and query schemas. When adding or changing API routes/DTOs, update `openapi.json`, regenerate `sdk/src/contract.ts` via `npm run generate:types` (never hand-edit it; `npm run lint` enforces `--check`), and update SDK wrappers/tests accordingly.
- **Embedded config template**: `backend/config.example.yaml` is embedded via `backend/config_template.go` and drives startup config reconciliation (which strips keys absent from the template). Any config schema change must update `backend/config.example.yaml`.
- **Vendored Go dependencies**: `backend/vendor/` is intentionally committed for offline `CGO_ENABLED=0` builds. Whenever `backend/go.mod` or `backend/go.sum` changes, run `cd backend && go mod vendor`.
- **Catalog schema -> backup policy**: Every SQLite table created or removed in `backend/internal/catalog/schema.sql` (and startup migrations in `backend/internal/catalog/`) must stay registered in `backend/internal/backup/tables.go` (enforced by `backend/internal/backup/tables_test.go`), and existing migrations must remain backward-compatible for older databases.
- **External frontends and SDK sync**: Production UI files do not live in this repo. Update and verify `@91/client` here by default; do not modify sibling frontend checkouts unless explicitly asked (when needed, remind the user or run `npm run sync:sdk -- <frontend-dir>...` via `scripts/sync-sdk.mjs`).
- **Cross-cutting tests & CI**: Backend edits can break Node tests under `tests/` (CI runs Node checks on backend changes too). When adding or moving top-level or script paths, check `.github/scripts/ci-changes.mjs`.

# Verification

Toolchain versions are pinned in `backend/go.mod`, `.nvmrc`, and `package.json`. Run targeted tests while iterating, and verify affected suites before wrapping up:

- **Backend**: `cd backend && go vet ./... && go test -count=1 ./...`
  - Full tests expect `ffmpeg`/`ffprobe` and Python 3 crawler deps (`yaml`, `requests`, `bs4`, `lxml`, `socks`); tests needing live credentials or GPU hardware are opt-in.
- **SDK, example, and contract/deployment tests**: `npm run verify`
  - Runs `lint` (`generate-sdk-types --check` + `tsc`), `npm test` (`tests/*.test.ts`; Compose migration cases require Python `yaml` or are skipped), SDK build, and `examples/custom-frontend` build.
- **Release/CI shell scripts** (when modified): `shellcheck .github/scripts/publish-images.sh scripts/build-release.sh scripts/prepare-frontend.sh`

# Working Guidelines

- **Root-cause fixes**: Keep changes focused on the task and fix underlying root causes rather than patching symptoms with workarounds.
- **Single source of truth**: Before adding or modifying any state, type, constant, config, or business rule, locate its canonical definition and reuse or derive from it rather than duplicating it; where cross-language boundaries require mirroring, keep copies explicitly synced and covered by tests.
- **Behavior-preserving refactors**: Refactoring and performance work must preserve observable behavior (features, defaults, fallbacks, edge cases, error semantics, ordering/concurrency, and persisted state). Map callers and provider-specific quirks first; treat failures in existing behavioral tests as regressions (updating tests that only pinned replaced internal wiring is fine). Never change functionality silently—get approval first, or preserve current behavior and note follow-ups.
- **Testing discipline**: Proof of a fix is not automatically a permanent test—verify changes with targeted runs or temporary repros, and delete temporary tests before finishing unless they clear the keep bar below. **Zero new tests is valid and expected** for small fixes, copy/logging tweaks, and behavior already guarded by types, contracts, or existing suites.
  - **Keep bar (both required)**: Add or extend a permanent test only when (1) `go vet`, `tsc`, OpenAPI/SDK contract checks, and existing tests would miss a realistic regression, **and** (2) it guards a high-consequence invariant (persistence/migration/backup integrity, data loss, concurrency/atomicity races, auth/share/secret boundaries, or external contracts: `openapi.json`/`@91/client`, `crawler.v3`, deployment scripts) or a core playback/scan/import regression.
  - **One layer only**: Test a behavior once at the lowest layer where it can fail. Never repeat domain cases in `api` or `cmd/server` unless the bug itself is in HTTP routing, auth, or wiring.
  - **Hard exclusions**: Never add permanent tests for trivial wrappers, user-facing prose, log level/wording, YAML comments, source-file regexes, unexported fields, or SQLite `EXPLAIN QUERY PLAN` output (for logging/error output, only test structured contract codes or secret redaction).
  - **Keep cases and files tight**: Extend existing `*_test.go` files (or existing tables) instead of creating task-scoped files (e.g. `*_optimization_test.go`). Reuse shared fixtures and trim redundant setup, mocks, or permutations rather than bloating tests around a small change.
- **Compatibility**: Refactor internal APIs cleanly without leaving backward-compatibility shims. Do not break external or persistent contracts (`openapi.json` / `@91/client`, `frontend.lock.json` package protocol, `crawler.v3`, config schema, backup/restore, or deployment migration) without explicit user approval; when approved, update generated files, migration logic, tests, and docs, and state the breaking impact explicitly.

# Documentation Rules

- Do not modify the root `README.md` unless explicitly requested.
- Place user/developer guides and mechanism docs under `docs/` (indexed in `docs/README.md`), backend runtime/config/deployment docs in `backend/README.md`, and code-adjacent maintenance records next to their package (e.g. `backend/internal/dedupe/RECORDS.md`).
- Keep documentation concise and accurate; use Mermaid flowcharts when they clarify complex workflows or relationships.

# Git Commit Conventions

Only create a Git commit when the user explicitly asks for one.

- Write messages in English; keep each commit focused on one conceptual change.
- Subject: imperative, sentence-case, <= 75 chars, no trailing period, no Conventional Commit prefixes (`feat:`, `fix:`, `chore:`), describing the outcome rather than the activity; use backticks around code identifiers when helpful.
- Non-trivial body: structure with `## Why` (omit when obvious), `## What changed`, and `## Testing` (if tests were not run, state why explicitly).
- Contributor credit: when adopting a contributor's issue, diagnosis, or PR, end with `Refs #<number>` and a `Co-authored-by: <name> <email>` trailer (using the email from their PR commits).

Example subject: `Invalidate tag cache on video tag changes and serve /api/tags no-store`
