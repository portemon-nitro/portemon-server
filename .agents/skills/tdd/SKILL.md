---
name: tdd
description: Use when implementing or changing behavior in portemon-server — features, bug fixes, HTTP/store/config changes, schema changes, lifecycle or shutdown changes, and refactors that need characterization. Requires writing and observing a failing Go test before production code. Not for docs-only or skill-only edits.
---

# TDD

Test-first implementation is the repository workflow, not a suggestion. A failing test
observed **before** the production edit is the only evidence that the edit is what fixed
the behavior. `AGENTS.md` ("Tests and tooling") owns the standing rules; this skill owns
the cycle.

## Cycle

1. **Identify the smallest observable contract and the correct test layer.** Name the
   behavior in one sentence, then pick the layer that isolates it cheapest (see
   "Layer selection").
2. **Read the nearby tests.** Find the existing owner (`<owner>_test.go` beside the code)
   and extend it; do not duplicate a behavior another package already asserts, and do not
   create a new test harness/package.
3. **Write one failing test — or a characterization test — before production code.**
4. **Run the narrow test and verify it is red for the intended behavioral reason.** A red
   from a compile error, wrong env, missing tool, or unrelated failure is not a signal;
   fix the test first. Narrow runs use `go test` directly (see below); `mise run test`
   has no filter arguments.
5. **Implement the minimum behavior that makes it green**, at the owning package
   (`cmd/portemon-server`, `internal/config`, `internal/store`, `internal/server`,
   `internal/uuid`). Follow the ownership map in `AGENTS.md`.
6. **Refactor while green.** Run `mise run fmt` if formatting moved.
7. **For stateful, persistent, or lifecycle code, add at least one failure or multi-step
   sequence test**: a rolled-back `store.Write`, a second `serve` refused by the lock, a
   restart that must preserve `service_id`/`recovery_epoch`, a failed snapshot leaving
   nothing published, shutdown cancelling a waiting handler. Pick the sequence that
   distinguishes correct ownership from the plausible bug; do not multiply cases
   mechanically.
8. **Run the narrow test, then the owning package, then `mise run test`** — and `mise run check`
   when the change touches tooling, scripts, pins, or broad composition (see
   `change-review` for verification selection).
9. **Report** the red signal, the green signal, the tests added or changed, and any case
   deliberately omitted with the reason.

## Layer selection

Tests live beside their owner in the same package; there is no `tests/` tree.

- **Table/unit** — pure validation and boundaries: `internal/config` (env schema),
  `internal/server` JSON/error decoding, `internal/uuid`. Table-driven; add cases to the
  existing table rather than a parallel test.
- **Store integration** — real SQLite files under `t.TempDir()`: schema (final shape,
  version stamp, legacy/ahead-schema refusal), `store.Write` commit/rollback/cancel, pragmas, lock
  exclusion, checks, snapshots. Never a mock database.
- **HTTP** — `httptest` servers or a real `Server.Serve` on a loopback listener
  (`127.0.0.1:0`) over a real store: status codes, envelope shape, headers, strict-JSON
  rejection, readiness failure, shutdown-during-wait.
- **CLI lifecycle** — the in-process `run()` harness in
  `cmd/portemon-server/main_test.go`: exit codes, `init`/`db-check`/`snapshot`
  sequences, competing-process refusal. Env-dependent tests use `t.Setenv` and must not
  run in parallel with each other.
- **Fuzz** — the strict JSON decoder (`FuzzDecodeEnvelope`, `internal/server`). A new fuzz
  target is only exercised by `mise run fuzz` / `mise run check` after it is added to
  `[tasks.fuzz]` in `mise.toml`; an unregistered fuzz function is dead evidence.
- **Acceptance** — a user-visible flow through production composition (real binary
  lifecycle: `init` → `serve` → HTTP → restart/`db-check`/`snapshot`). `.agents/skills/acceptance-testing/SKILL.md`
  owns its rules; read it before writing one.

When behavior is only protected at a higher layer, prefer a lower-layer test if it
isolates the failure cause; keep the acceptance test when composition is the contract.

## Running tests

- Narrow: `CGO_ENABLED=1 go test -race -run '^TestName$' ./internal/server/` (the same
  flags the `test` task in `mise.toml` uses; `-race` needs a C toolchain — the
  mise-pinned `zig cc` via `CC` in `mise.toml` `[env]`, so run it
  under an activated mise environment or `mise exec --`). Package scope:
  `go test -race ./internal/store/`.
- Full package suite: `mise run test` (`mise.toml` `[tasks.test]`: `-race -shuffle=on
  -count=1 ./...`). It takes no filter/layer arguments — do not invent any.
- Gate: `mise run check` adds lint, pin consistency, shell/action checks, gitleaks, cross
  builds, govulncheck, and bounded fuzzing. Missing tools fail — run `mise run bootstrap`
  (mise's shared cache), never skip or suppress.

## Rules

- Never write production code first and backfill a passing test.
- Never weaken or delete a valid failing acceptance test merely to make the branch green.
- Assert behavior and ownership boundaries, not helper call order or private fields
  without a durable reason.
- Prefer real collaborators when cheap and deterministic: real SQLite files, real HTTP
  over loopback/`httptest`, real lock files. Fake only true outside boundaries if one
  exists; a mock store or mock HTTP transport proves nothing about persistence or the
  wire contract.
- Do not add production forwarding interfaces/hooks only for tests.
- Do not create a regression test that scans source text merely to prove an old
  implementation name is absent. Test the current behavioral or architectural contract
  that made the deletion correct.
- A round trip needs an independent contract anchor when writer and reader are both
  project code (e.g. a snapshot is only proven when `db-check` on it, as a data directory,
  passes — not merely that the file exists).
- Refactors require characterization before movement when behavior is not already
  protected.
- A failing test must fail before the implementation edit is applied; record that red
  signal, don't just assert it in prose.

## Red for the right reason

A red result is only useful if it names the missing behavior. When the test fails, read
the error: is it the behavior, or a compile error, a missing pinned tool
(`verify_go_version` / `require_tools` in `scripts/lib.sh`), a missing C toolchain for
`-race`, a wrong `PORTEMON_*` env, or a poisoned fixture? An environment failure means
the test setup is wrong, not the production code. Fix the setup (usually `mise run bootstrap`
in a fresh clone) and re-observe.

Tests must be deterministic under `-shuffle` and `-race`: no fixed ports (use
`127.0.0.1:0`), no shared files outside `t.TempDir()`, no sleeps as synchronization —
poll a semantic endpoint/state with a bounded context deadline, and cancel-and-drain
servers you start.

## Red flags

| Thought | Reality |
|---|---|
| "I'll write the code, then a test to prove it" | Backfilled tests protect the implementation you happened to write, not the contract. The test must fail before the edit. |
| "It passes without my change, close enough" | The test never observed the bug. Make it red for the intended reason first. |
| "This acceptance test blocks me, I'll weaken it" | A valid failing acceptance test is the contract. Fix production, or record evidence and escalate — never quietly weaken. |
| "I'll mock the database for speed" | Persistence is the contract. Real SQLite files in `t.TempDir()` are cheap; a mock proves neither WAL/durability nor schema behavior. |
| "I'll assert the internal call order, it's deterministic" | Assert behavior and ownership. Call order and private fields are implementation detail. |
| "The refactor is behavior-preserving, no tests needed" | If the behavior is unprotected, it moves with the code. Characterize first. |
| "The round trip passes, so the format is right" | Writer and reader can share the same mistake. Add an independently authored anchor (open the snapshot with `db-check`, parse the manifest, re-read with a fresh handle). |
| "One final `mise run check` run is enough" | Narrow test first, then package, then `mise run test` — a red at the end is cheap to localize early. |
| "`mise run test --filter` will narrow this" | There is no such flag. Use `go test -race -run` for the narrow evidence, `mise run test` for the suite. |
