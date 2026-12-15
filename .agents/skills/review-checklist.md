# Review Checklist

Shared review-only lenses for `change-review` and `branch-review`. Repository architecture,
ownership, durability rules, and test mechanics live in root `AGENTS.md`,
`docs/architecture.md`, and the owning code/tests; read those first. This file should not
become a second source of repository facts — when this checklist and `AGENTS.md` /
`docs/architecture.md` disagree, the latter win.

## Premise and intent

- **Prove the premise.** Establish the behavior the change claims to fix or add. Trace the
  actual execution/data path and identify the owner where behavior changes
  (`cmd/portemon-server`, `internal/config`, `internal/store`, `internal/server`,
  `internal/uuid` — see the ownership map in `AGENTS.md`).
- **Check intentional absence.** Before restoring an apparently missing branch, field,
  fallback, endpoint, config key, or schema change, inspect tests, `docs/architecture.md`, and
  relevant history when omission may be load-bearing. `init` being the only command that
  creates a database, and `serve` never auto-migrating, are deliberate restrictions.
- **Fix the bug class.** Inspect sibling callers/entry paths. A local symptom patch is a
  finding when the invariant belongs to a shared owner (e.g. strict JSON decoding in
  `internal/server`, transactions in `store.Write`).
- **Separate evidence from rationale.** Plausible author reasoning is not evidence. Prefer
  current callers, contracts, runtime paths, tests, and accepted decisions.
- **Require a current consumer.** Every new shared surface — endpoint, table, config key,
  flag, package, exported symbol, dependency — must name the implemented consumer that
  needs it now. A spec's future work is not a consumer.

## Simplification and replacement ladder

For every substantial new package, abstraction, dependency, helper layer, option, hook,
interface, route, config key, or public API, ask in order:

1. Can it be deleted because the requested behavior does not need it?
2. Can the existing owner absorb the behavior as a cohesive file in the same package?
3. Does the Go standard library already provide it (`net/http`, `log/slog`,
   `database/sql`, `encoding/json/v2`, `crypto/rand`)? This repository is stdlib-first.
4. Does an already-required dependency provide it? `go.mod` today carries exactly one
   SQLite driver (`modernc.org/sqlite`) plus `golang.org/x/sys`; a new dependency must
   materially reduce total owned code/tests/maintenance to earn its place.
5. Can the implementation remain small and local rather than shared/public?
6. If permanent shared surface remains, what concrete current consumer and invariant earn it?

Prefer findings that name the smaller replacement, not merely "this feels over-engineered".
Standard library first; no frameworks, ORMs, DI containers, or repository/service layers.
One caller is strong evidence against a reusable abstraction unless the boundary itself owns
resource lifetime, layer separation, or a current public contract.

Also look for:

- wrappers that only rename or forward (including store/server pass-throughs);
- interfaces with one implementation and no independent contract;
- configuration with one legitimate current value, or a `PORTEMON_*` key with no consumer;
- endpoints, tables, or schema changes for features that have no implemented consumer yet;
- duplicated normalization/validation that can happen once at the owning boundary;
- state, caches, feature flags, and compatibility shims with no current requirement;
- comments explaining complexity that can instead be deleted.

## Control flow and explicit intent

- **Just-in-case branches.** For each corner-case/fallback path, name the reachable current
  input/caller/contract that needs it. If none exists, cut it.
- **Unjustified recovery.** Silent defaults, swallowed errors (`_ = err`, bare returns),
  broad error collapsing, and plausible unknown-value mappings are suspect. Impossible
  states should usually fail loudly or be prevented by construction. A missing/corrupt
  database is fatal, never a reason to start empty.
- **Fake-driven production behavior.** A branch needed only because a test fake omits a
  required collaborator weakens production; fix the fake.
- **Ignored errors and context.** Flag unchecked errors (the linter enables
  `errcheck` with `check-blank`), dropped `context.Context` values, and awaits that
  ignore cancellation. Handlers and waits must respect cancellation on shutdown.
- **Error-boundary honesty.** Internal causes are logged with the request ID via
  `log/slog`; responses return stable codes in the documented envelope with no SQL text,
  paths, tokens, or bodies. Typed errors for external failures; programmer errors,
  corruption, and expected failures must not collapse into one another.
- **Strict JSON boundary.** Media type/charset checks, per-route byte limits, valid UTF-8,
  exactly one JSON object, and rejection of duplicate, unknown, and wrong-case members are
  contracts (see `internal/server/json.go`). A change that relaxes them needs a contract
  reason, not convenience. New fuzz targets must be registered in `scripts/fuzz.sh`.
- **Nesting and indirection.** Flatten control flow and delete names/temporaries/layers that
  make the invariant harder to see.
- **Semantic claims are proof obligations.** For words such as transactional, atomic,
  durable, consistent, or exactly-once, identify the mechanism (`store.Write` commit,
  WAL + `synchronous=FULL`, `VACUUM INTO` + verify + sync + rename) and test material
  failure cases where practical. Success is reported only after commit.
- **Names and literals.** Flag ambiguous names, generic IDs, and protocol/error strings
  that can diverge between producer and consumer (error codes, `X-Portemon-Recovery-Epoch`,
  snapshot `format`, manifest fields). Do not mechanically extract every literal.

## Correctness, durability, and lifecycle

`AGENTS.md` ("Correctness and durability") and `docs/architecture.md` ("Lifecycle",
"Persistence", "HTTP boundary") own these rules; apply them to the diff:

- **Single writer discipline.** One SQLite connection; all writes through `store.Write`,
  whose callback runs exactly once — never retry inside it. No transaction, connection,
  or lock held across a network wait or long poll: copy state out, release, then wait.
- **Database creation.** `init` is the only command that creates a live database and
  cleans up only the files it created on failure. `serve` never creates one
  implicitly and never upgrades one. A change that makes startup "recover" by
  starting empty is a finding.
- **Schema.** One embedded definition in `internal/store/schema.sql`, applied whole
  by `init` in one transaction and stamped with `PRAGMA user_version`
  (`currentSchemaVersion`). There are no in-place upgrades: an incompatible change
  bumps the version, and databases stamped with any other version (older, newer, or
  0) are refused until recreated with `init`. Domain SQL stays parameterized and
  inside `store.Write`.
- **Widened unique keys.** When a schema change adds a dimension to a unique key or primary
  key, re-derive every slot-replacement/delete/update predicate from the new key
  definition — dropping an existing dimension silently widens replacement to rows in
  other dimensions that must be retained. Test same-slot replacement and
  cross-dimension retention.
- **Publication.** Publish only complete durable state: snapshot through `VACUUM INTO` a
  private staging area, verify (integrity, foreign keys, metadata), sync files and
  directory, then rename. Never copy live database/WAL files; a failed snapshot leaves
  nothing published at the target.
- **Locking.** `.service.lock` keeps a stable inode under `flock`; never unlink or
  recreate it during operation. Read-only commands (`db-check`, `snapshot`) do not take it.
- **Ownership and lifetime.** `main` owns the lock, database handle, and listener;
  `Server` borrows the database and never closes it. Shutdown order: cancel process-owned
  waits, drain handlers (bounded), close the database, release the lock last. Flag partial
  acquisition leaks, half-valid objects, double close/release, and cleanup that removes
  files it did not create.
- **Identity across restarts.** `service_id` and `recovery_epoch` in `server_meta` survive
  ordinary restarts; `boot_id` is fresh per `serve`. A change that regenerates durable
  identity, or leaks owner identifiers in public responses, is a finding.
- **Resource failure sequences.** For multi-step acquisition (lock → open → schema-version check →
  bind), earlier resources must be released when a later step fails, and the original
  failure propagated — not converted into plausible partial success.
- **Race/shutdown surfaces.** Goroutines, listener ownership, and long waits need a
  cancellation path exercised by a test (see `TestShutdownCancelsWaitingHandler` for the
  existing shape). `make test` runs with `-race -shuffle`; a test that only passes
  unshuffled or non-race is not proven.

Defensive code is not automatically good. Prefer making invalid states impossible or loud
when the branch cannot be justified by a current contract.

## Tests

Read the Tests section of `AGENTS.md`, `CONTRIBUTING.md`, and the owning test files.

- New/changed behavior needs the smallest credible behavioral test at the owning layer:
  table tests for config/error/JSON boundaries (`internal/config`, `internal/server`),
  real-SQLite-file tests for `internal/store`, real HTTP (`httptest` servers, loopback
  listeners) for `internal/server`, and the `run()` CLI harness for
  `cmd/portemon-server`. There is no separate `tests/` tree and no test harness package —
  do not invent one without a current consumer.
- Prove with real SQLite files and real HTTP, including failure sequences: rollback,
  restart identity, lock contention, shutdown during a wait, failed initialization, snapshot
  refusal/failure leaving nothing published.
- The strict JSON decoder is fuzzed (`FuzzDecodeEnvelope` in `internal/server`); a new
  fuzz target must be added to the explicit `TARGETS` list in `scripts/fuzz.sh`.
- Prefer invariants/relationships over snapshots of expected-to-change representation.
- Reject source-text/change-detector tests that police implementation shape instead of
  behavior or an intentionally enforced architecture boundary. (An architecture rule that
  `make check` enforces mechanically — pin consistency, lint config — belongs in the gate,
  not in a Go test scanning source.)
- Real composition is required when wiring/composition itself is the contract; a
  hand-built mock graph cannot prove production startup, persistence, or HTTP behavior.
- Look for weak assertions, tests passing for the wrong reason, duplicate journeys,
  mock-only persistence proofs, and tests that mutate shared process env
  (`t.Setenv`) while running in parallel.
- A test does not justify production complexity when the tested behavior itself has no
  current requirement.

## Residue

- Debug/trace output, commented-out blocks, temporary flags, TODO scaffolding.
- Temporary spec/requirement/deliverable/acceptance/deviation/phase vocabulary in permanent
  artifacts (code, tests, test names, comments, docs) or commit messages.
- Dead exports, routes, config keys, tables, branches, compatibility aliases, and stale
  comments.
- Documentation or comments that preserve an implementation-history narrative instead of a
  current contract. Permanent docs describe current behavior only.
- Tooling residue: `|| true` on a check, blanket lint suppressions, skipped tests, or a
  relaxed strict check. `make check` failing means fix the cause, not the gate — unless
  the check itself is wrong, in which case fix it deliberately in the same change and
  explain why.
