# Project Overview

`91` is a self-hosted private video site. It indexes videos stored on many cloud drives and plays them in the browser, deployed as a single service (native `install.sh` + `91` management command, or Docker Compose; default port `9191`).

- **Sources**: cloud drives (Quark, 115, PikPak, 123, WoPan, 139, Guangya, OneDrive, Google Drive), WebDAV, local storage/uploads, Telegram, and user-imported crawler scripts (`crawler.v3` protocol).
- **Library**: scheduled drive scanning and cleanup, tagging, deduplication, and generated cover/preview resources.
- **Playback**: direct-link playback where a drive allows it to save server bandwidth, otherwise proxied/HLS relay; short-video (TikTok-style) browsing mode and one-time "burn after viewing" sharing.
- **Frontends**: production UIs (`91-web`, `91-web-nostalgic`) live in separate repositories, are pinned by `frontend.lock.json`, and talk to the backend only through the HTTP API (`@91/client`).

## Repository Layout

- `backend/` — Go server (API, media proxy, cloud drives, scanning, dedupe, previews, Telegram, static frontend serving). Pure-Go SQLite (`CGO_ENABLED=0`) with vendored dependencies in `backend/vendor/`.
- `sdk/` — `@91/client` framework-independent TypeScript SDK for the HTTP API.
- `examples/custom-frontend/` — Minimal example frontend consuming `@91/client`.
- `tests/` — Node/TypeScript tests covering SDK contracts, deployment/update/migration scripts, backup/restore, and CI/release workflows (some assertions also inspect Go source).
- `scripts/`, `Dockerfile`, `docker-compose*.yml`, `*.sh` — Build, SDK sync, packaging, and native/Docker deployment scripts.
- `docs/` — Architecture, protocol, and operations documentation. Before modifying a subsystem, check `docs/README.md` (and `backend/README.md` for local dev, configuration, and deployment details).

# Key Project Invariants

- **OpenAPI -> SDK contract**: `backend/internal/api/openapi.json` is the source of truth for HTTP routes and generated wire types. Go tests (`backend/internal/api/contract*_test.go`) enforce bidirectional route (except `/peer/*`) and DTO coverage, and `tests/clientContract.test.ts` checks SDK coverage and query schemas. When adding or changing API routes/DTOs, update `openapi.json`, regenerate `sdk/src/contract.ts` via `npm run generate:types` (never hand-edit it; `npm run lint` enforces `--check`), and update SDK wrappers/tests accordingly.
- **Embedded config template**: `backend/config.example.yaml` is embedded via `backend/config_template.go` and drives startup config reconciliation (which strips keys absent from the template). Any config schema change must update `backend/config.example.yaml`.
- **Vendored Go dependencies**: `backend/vendor/` is intentionally committed for offline `CGO_ENABLED=0` builds. Whenever `backend/go.mod` or `backend/go.sum` changes, run `cd backend && go mod vendor`.
- **External frontends and SDK sync**: Production UI files do not live in this repo. Propagate `@91/client` updates to sibling frontend checkouts with `npm run sync:sdk -- <frontend-dir>...` (`scripts/sync-sdk.mjs`).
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
- **Behavior-preserving refactors**: Refactoring and performance work target architecture, data modeling, maintainability, or efficiency—do not silently change observable behavior (features, defaults, fallbacks, edge cases, error semantics, ordering/concurrency guarantees, or persisted state semantics).
  - Before restructuring a module, map its callers and existing behavior—including seemingly awkward workarounds or provider-specific quirks—and add focused characterization tests only for risky, uncovered observable behavior.
  - Treat failures in existing behavior tests as regressions; do not weaken or rewrite behavioral assertions to fit the new design (updating or removing tests that only pinned replaced internal wiring is fine).
  - Functional changes require explicit user request or prior approval: if you spot a better functional design, a suspected bug, or an existing behavior that blocks a cleaner architecture, do not alter it silently—either present the before/after change and rationale for approval before editing, or preserve the current behavior and list the suggestion for follow-up.
- **Testing discipline**: Write concise, high-signal tests proportional to risk—do not pad changes with redundant or low-value tests.
  - **Prioritize**: bug-fix regressions, state transitions, persistence/migration/backup integrity, concurrency/atomicity races, security/auth boundaries, and external contracts (`openapi.json` / `@91/client`, `crawler.v3`, deployment scripts).
  - **Test once at the right layer**: Unit-test pure logic in its owning package and use higher-level API/integration tests for wiring and end-to-end flows; do not repeat the same edge-case matrix across `recommend`/`catalog`/`api`/`cmd` layers.
  - **Skip low-value & brittle assertions**: Do not add tests for trivial wrappers, copy-only edits, or paths already covered by existing tests. Assert stable outcomes (HTTP status, error `code`, persisted state, return values)—not exact user-facing prose, log wording, YAML comments, source-file regexes, unexported fields, or SQLite `EXPLAIN QUERY PLAN` output unless that exact detail *is* the requirement or bug.
  - **Keep cases and files tight**: Cover distinct equivalence classes and real boundaries rather than redundant permutations. Extend existing `*_test.go` files instead of creating task-scoped files (e.g., `*_optimization_test.go`).
- **Compatibility**: Internal structure and internal APIs do not require backward-compatibility shims—refactor them cleanly without leaving legacy wrappers, while keeping observable behavior intact unless a functional change is approved. Do not introduce breaking changes to external or persistent contracts (`openapi.json` / `@91/client`, `frontend.lock.json` package protocol, `crawler.v3`, config schema, backup/restore, or deployment migration) without explicit user approval; when approved, update generated files, migration logic, tests, and docs, and state the breaking impact explicitly.

# Documentation Rules

- Do not modify the root `README.md` unless explicitly requested.
- Place user/developer guides and mechanism docs under `docs/` (indexed in `docs/README.md`), backend runtime/config/deployment docs in `backend/README.md`, and code-adjacent maintenance records next to their package (e.g. `backend/internal/dedupe/RECORDS.md`).
- Keep documentation concise and accurate; use flowcharts when they clarify complex workflows or relationships.

# Git Commit Conventions

Only create a Git commit when the user explicitly asks for one.

- Write messages in English; keep each commit focused on one conceptual change.
- Subject: imperative, sentence-case, <= 75 chars, no trailing period, no Conventional Commit prefixes (`feat:`, `fix:`, `chore:`), describing the outcome rather than the activity; use backticks around code identifiers when helpful.
- Non-trivial body: structure with `## Why` (omit when obvious), `## What changed`, and `## Testing` (if tests were not run, state why explicitly).
- Contributor credit: when adopting a contributor's issue, diagnosis, or PR, end with `Refs #<number>` and a `Co-authored-by: <name> <email>` trailer (using the email from their PR commits).

Example subject: `Invalidate tag cache on video tag changes and serve /api/tags no-store`
