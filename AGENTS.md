# Agent guidance

## Project intent

`portemon-server` is a small Go coordination service for Portémon online
features. The game runs offline-first and owns simulation and local saves;
this server owns accounts-agnostic service identity, durable SQLite state,
HTTP boundaries, and later coordination features. Keep the boundary sharp:
the server never simulates gameplay, never invents outcomes, and never
treats a build version as a game-engine version.

## Ownership map

- `cmd/portemon-server/main.go` — CLI composition only: commands, signals,
  exit codes, lock/database/listener lifetime.
- `internal/config` — the single strict `PORTEMON_*` environment schema.
- `internal/store` — SQLite connection, transactions, the embedded
  schema, the process lock, checks, and snapshots. No domain policy
  lives here.
- `internal/server` — HTTP translation, strict JSON decoding, error
  envelopes, and (as features land) in-memory coordination state.
- `internal/uuid` — canonical random UUIDs from `crypto/rand`.
- `internal/store/schema.sql` — the single embedded database definition,
  applied whole by `init` and stamped with `PRAGMA user_version`.
- `mise.toml` tasks + `scripts/` — the one command authority for local and CI (mise tasks delegate to the scripts; there is no Makefile).
- `mise.toml` [tools] — pinned tool versions, installed and verified by mise.
- `.agents/docs/architecture.md` — current architecture and extension rules.

## Evidence before edits

- Trace the current owner and its siblings before changing behavior.
  Separate observed evidence from inference; say which is which.
- Preserve unrelated human edits in the worktree. Read the diff around
  your change before staging anything.
- Require a current consumer for every new shared surface. Plan for the
  future work is not a consumer.

## Smallest sufficient design

- Standard library first (`net/http`, `log/slog`, `database/sql`,
  `encoding/json/v2`); one SQLite driver; no frameworks, ORMs, DI, or
  repository/service layers.
- Add cohesive files to the existing owners instead of new packages or
  generic abstractions. Feature code belongs in `internal/server`;
  schema changes belong in `internal/store/schema.sql`.
- Do not add endpoints, tables, config keys, or flags for features that
  have no implemented consumer yet.

## Correctness and durability

- `init` is the only command that creates a live database. `serve`
  never creates one implicitly; a missing or corrupt database is a
  fatal startup error, never a reason to start empty.
- One SQLite connection, WAL, `synchronous=FULL`, foreign keys on. Use
  `store.Write` for transactions; success is reported only after commit.
- Never hold a transaction, connection, or lock across a network wait or
  a long poll. Copy state out, release, then wait.
- The schema carries one version (`currentSchemaVersion` in
  `internal/store/schema.go`, stamped as `PRAGMA user_version`).
  There are no in-place upgrades: an incompatible schema change
  bumps the version, and databases stamped with any other version
  are refused until recreated with `init`.
- Publish only complete durable state: snapshot through `VACUUM INTO`,
  verify, sync, then rename. Never copy live database/WAL files.
- The service lock file `.service.lock` keeps a stable inode; never
  unlink or recreate it during operation.
- Typed errors for external failures. Log causes with a request ID;
  return stable codes without SQL text, paths, tokens, or bodies.
- Do not swallow errors, retry callbacks inside `store.Write`, or relax
  a strict check to make a change pass.

## Tests and tooling

- Prove behavior with real SQLite files and real HTTP (`httptest`
  servers, loopback listeners), including failure sequences: rollback,
  restart identity, lock contention, shutdown during a wait.
- Table tests for config/error/JSON boundaries. Fuzz the strict JSON
  decoder. Avoid source-text assertions and mock-only persistence proofs.
- `mise run check` is the canonical gate; `mise run lint` is the fast static
  subset used by the pre-commit hook. Missing tools fail — run
  `mise run bootstrap`. Never add `|| true`, skips, or blanket suppressions.
- Lint suppressions must be specific, explained, and actually used.
- Race tests need a C toolchain: use the mise-pinned `zig cc`
  (`CC` in `mise.toml` `[env]`; `mise run test` uses `-race`), never
  an ambient host compiler.

## Skills

Workflow skills live in `.agents/skills/`; read the relevant one before starting
matching work:

- `spec-based-development` — implementing a finalized `SPEC.md` + `deliverables/Dxx-*.md`
  bundle through isolated subagent pipelines.
- `acceptance-testing` — production-composed acceptance scenarios (CLI lifecycle, HTTP).
- `tdd` — test-first cycle and Go test layer selection for behavior changes.
- `change-review` — fresh-context cleanup of the uncommitted diff before commit.
- `branch-review` — fresh-context review of all unmerged branch work, plus the
  guidance-prevention retrospective.

`.agents/skills/review-checklist.md` is the shared review lens for the two review
skills; `AGENTS.md` and `.agents/docs/architecture.md` remain the source of repository rules.

## Commands and commits

- `mise run bootstrap` installs the pinned tools from `mise.toml` into
  mise's shared cache (mise is required; there is no fallback path).
- Common commands: `mise run fmt`, `mise run test`, `mise run build`, `mise run fuzz`,
  `mise run check`. `mise run init` creates the development database explicitly; `mise run serve` serves it.
- Commit subjects are scoped: `<scope>: <description>` (for example
  `server: ...`, `ci: ...`). Keep planning material under ignored
  `.agents/tmp/`; permanent docs describe current behavior only.
