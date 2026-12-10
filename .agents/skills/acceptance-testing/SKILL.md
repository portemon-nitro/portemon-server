---
name: acceptance-testing
description: Use when a portemon-server deliverable changes user-visible HTTP behavior, production composition/startup, the CLI lifecycle (init/serve/migrate/db-check/snapshot), persistence across restarts, or acceptance criteria in a spec — authors production-composed acceptance scenarios before implementation. Not for pure validation logic covered at a lower layer.
---

# Acceptance Testing

Acceptance tests prove an externally observable flow through the production composition
path. They are contract tests: authored before implementation, red for the intended
reason until the behavior lands.

This repository has no separate acceptance harness, `tests/` tree, or capability system.
Acceptance scenarios live with their existing owners — CLI lifecycle in
`cmd/portemon-server/main_test.go`, HTTP composition in `internal/server/server_test.go` —
using the patterns already there. Do not invent a harness, and do not reach for a
different repository's concepts (game worlds, rendering, ROM fixtures): the production
composition here is **binary + config + real SQLite file + loopback HTTP listener**.

## When acceptance applies

1. **Read the relevant deliverable and any existing acceptance matrix** in the spec and
   implementation notes (scenario owners, required flows).
2. **Identify the public/externally observable flow and the production entrypoint**:
   a CLI command sequence, an HTTP route, startup/shutdown, or a restart.
3. **Select acceptance only when the behavior crosses meaningful production
   boundaries** — composition/wiring, persistence, process lifecycle, or the HTTP wire.
   Otherwise record a narrow exemption in the notes and rely on TDD at the correct lower
   layer (`.agents/skills/tdd/SKILL.md`). Do not create an acceptance test for a
   docs-only or skill-only change merely to satisfy a ritual.

Prefer the smallest set of production-composed scenarios that proves every material
observable outcome. Combine related postconditions from one natural flow (e.g. one
`init → migrate → serve → restart → db-check` journey) instead of duplicating setup.

## Scenario contract

4. **Add or update a scenario before production implementation.** The scenario stays red
   until the implementation lands; never weaken it to make the branch green.
5. **Use real production composition.** Either drive the in-process CLI harness
   (`run()` with buffers, as in `main_test.go`) or construct the real `Server` over a
   real `store` database and serve it on a loopback listener the way `main` does
   (as in `server_test.go`). Do not hand-assemble a substitute pipeline, do not call
   store internals in place of the command/route under test, and do not fake the
   database, the JSON decoder, the lock, or the listener. The strongest form — the built
   binary (`make build`, `./dist/portemon-server`) driven as a subprocess — is the
   existing pattern's equivalent when the spec explicitly demands the shipped binary;
   otherwise match the neighbouring tests.
6. **Stop at the HTTP/CLI boundary.** Loopback plain HTTP on `127.0.0.1:0` is the
   production listener contract; a reverse proxy terminating public TLS is deployment,
   not this binary. Never bind a fixed port, never require network beyond loopback.
7. **Fake only true outside boundaries — normally none.** Configuration comes from real
   `PORTEMON_*` env (development mode, a `t.TempDir()` data dir, `127.0.0.1:0`) via
   `t.Setenv`; never from a parallel test-only config path. Secrets, tokens, and
   production data dirs never appear in fixtures.
8. **Drive semantic steps and wait on semantic state**: run a command and assert its exit
   code/output; issue an HTTP request and assert status/headers/body; poll an endpoint
   (bounded by a context deadline) until ready; cancel the serve context and assert
   drain/shutdown behaviour. No fixed sleeps, no `time.Sleep` as synchronization.
9. **Verify the scenario fails for the intended missing behavior** before implementation
   starts. Red must name the missing behavior, not a compile error, a missing pinned
   tool, or a missing C toolchain. Run it with the tools the gate requires
   (`make bootstrap` first in a fresh clone); an environment failure is not a red
   observation — fix the setup and re-observe. There are no optional capabilities to
   skip on: a scenario that could not run is unverified, and the deliverable is blocked,
   not green.
10. **Freeze the behavioral contract after the intended red is observed.** Implementation
    may refactor test plumbing, but it must not weaken or materially change the scenario's
    setup, action, observable boundary, expected result, or required lifecycle to make
    the branch green. A semantic change requires an approved contract
    correction/deviation; the implementation agent cannot authorize it.
11. **Return** scenario IDs (temporary notes only — never in committed test names/code),
    the production boundary exercised, the red result, and cleanup behaviour (cancel →
    drain → close DB → release lock, in `main`'s order; every started server and opened
    database closed, even on failure).

## Layer boundaries

Acceptance is not a synonym for other layers:

- **Table/unit** — config schema, JSON/error decoding, UUID shape. No composition.
- **Store integration** — migrations, transactions, lock, snapshot over a real file.
  No HTTP, no process lifecycle beyond the call under test.
- **HTTP tests** — routes/envelope/headers over `httptest` or a loopback `Server`.
  Composition-adjacent; becomes acceptance when it is the prescribed observable boundary.
- **Acceptance** — the full externally observable flow through production composition:
  CLI lifecycle and/or HTTP over a real database, including restart/lock/shutdown
  sequences where the spec makes them the contract.

When a scenario finds a bug that can be isolated at a lower layer, put the regression
there unless the composition itself also failed independently — and keep the acceptance
scenario for the composition contract.

## Real-data rules

- Real SQLite files only, always under `t.TempDir()` (or the test's own temp data dir);
  never the repository, `make run`'s `.local-data/`, or a developer's real data dir.
- Assert semantic state — status codes, stable error codes, durable identity surviving a
  restart, schema/migration state readable by a fresh handle, snapshot contents verified
  by `db-check` — not copied payloads, giant golden bodies, file byte layouts, or
  incidental private representation.
- A fresh handle/process must be able to re-read what the scenario wrote (restart,
  reopen, `db-check`); same-handle round trips alone can hide durability bugs.
- Keep tests deterministic under `-race -shuffle`: unique temp dirs and ephemeral ports,
  no `t.Parallel` on tests that mutate process env.

## Exemption path

For a non-behavioral deliverable, append a precise exemption to the implementation notes:
deliverable, why no externally observable boundary is crossed, and the lower-layer test
owner (if any). Change no production code.

## Red flags

| Thought | Reality |
|---|---|
| "It opened a real database, so it is acceptance" | A store call against a file is store integration. Acceptance crosses the CLI/HTTP/process boundary through production composition. |
| "I'll build the server response by hand in the test" | Hand-assembled handlers test reconstruction, not composition. Boot the production path (`run()` or `Server.Serve`). |
| "`make run` worked on my machine, that is the acceptance pass" | A manual run is not a committed scenario. Acceptance is a repeatable test in the owning package, run by `make test`. |
| "I'll sleep until the port is up" | Poll the endpoint with a bounded context deadline; a fixed port also flakes under `-shuffle`/parallel packages. |
| "I'll assert loosely until it passes" | A valid contract changes only with evidence and an approved contract correction/deviation, never quietly weakened. |
| "The tool wasn't installed, the suite stayed green" | A run that never executed is not a red observation and not a pass. Bootstrap the pinned tools or record the deliverable unverified. |
