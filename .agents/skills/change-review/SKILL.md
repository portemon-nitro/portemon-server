---
name: change-review
description: Use for standalone/ad-hoc uncommitted work in portemon-server that is ready for a pre-commit cleanup, or when a human explicitly requests a change review — a fresh-context review that fixes the working diff directly, applies AGENTS.md and the review checklist, and selects the narrowest credible Go tests/gates. Do not use as an automatic stage of spec-based-development; that workflow defers generic repository-quality review to the integrated branch review.
---

# Change Review

Review and clean the **uncommitted** working diff before commit. Scope is intentionally small:
fix established issues directly rather than producing a report of work the author can already
apply.

This skill is not an automatic stage of `spec-based-development`. That workflow performs
factual per-deliverable gates and defers independent generic cleanup to `branch-review` after
all deliverables are integrated.

## Dispatch

Run one fresh subagent with empty context. The dispatch prompt contains only:

1. `Read .agents/skills/change-review/SKILL.md and follow it.`
2. The repository root/worktree as an absolute path.
3. `Derive the uncommitted scope yourself from git. Fix directly.`
4. `Return: files changed; net line delta; cuts/renames/structural fixes; findings deliberately
   left and why; tests selected and why; final test status.`

If a finalized spec governs the work, also pass `SPEC.md`, exactly the active deliverable, and
applicable approved deviations. Do not pass implementation notes, author summaries, or failed
approaches; fresh review is meant to remove that bias.

The caller should inspect the return, run/confirm the selected verification, and
raise any unresolved behavior decision to the human. Before anything is committed, confirm a
human git identity is configured (`git config user.name` / `user.email`) — commit hygiene in
`AGENTS.md` requires it; if absent, stop and ask rather than committing under a fallback.

---

Everything below is for the review subagent.

## Scope

```bash
git status --short
git diff HEAD
```

Untracked files are in scope and must be read in full. Already committed work is out of scope.
If there is no uncommitted change, say so and stop. Preserve unrelated human edits in the
worktree: if the diff contains changes that are not part of this change, leave them alone and
say so in the return.

## Load applicable guidance

Before editing, read root `AGENTS.md`, `docs/architecture.md`, and
`.agents/skills/review-checklist.md`. There are no nested or subtree `AGENTS.md` files in this
repository — do not look for ones that do not exist. For test changes, read the owning
package's existing tests (they live beside the code in the same package).

If a finalized spec is provided, it is desired-state authority; repository guidance still
owns repository-wide conventions not overridden by the spec.

## Method

1. **Read the complete diff and new files before editing.** Understand the behavior and owning
   path; do not optimize a diff you have not understood. Read the diff around your change
   before staging anything.
2. **Check premise/ownership briefly.** Confirm the change acts at the owner named in the
   `AGENTS.md` ownership map rather than patching a caller-specific symptom. Escalate only
   material spec/product ambiguity.
3. **Apply the review checklist.** Cut/reuse first, then rename/flatten/restructure. Require a
   current consumer for new permanent shared/public surface: no new package, endpoint,
   `PORTEMON_*` key, table, route, or dependency without one.
4. **Review tests with production.** Remove fake-driven branches, implementation-shape or
   source-text tests, duplicate journeys, mock-only persistence proofs, and missing material
   failure coverage (rollback, restart identity, lock contention, shutdown during a wait,
   failed-initialization/snapshot sequences where the change touches those owners).
5. **Select the narrowest credible verification for this diff** (see below). `scripts/test.sh`
   takes no filter/layer arguments; narrow evidence comes from `go test` directly.
6. **Re-run checks affected by review edits.** Do not repeat an already-passing expensive
   check merely because commit follows unless later edits could invalidate it.
7. **Summarize** the concrete cleanup and evidence. State any unavailable required capability
   (missing pinned tool, missing C toolchain for `-race`) as blocked, not green — the remedy
   is `make bootstrap`, not a skip.

## Verification selection

Match evidence to the changed surface:

- Pure/local logic (`internal/config`, `internal/uuid`, JSON/error tables): focused package
  tests — `CGO_ENABLED=1 go test -race ./internal/config/` — plus `make fmt` output kept.
- Store/schema/lock/snapshot behavior: focused `internal/store` tests over real files,
  including the relevant failure sequence.
- HTTP behavior: focused `internal/server` tests over `httptest`/loopback with a real store.
- CLI/composition/lifecycle (`cmd/portemon-server`, `main` wiring, startup/shutdown):
  `cmd/portemon-server` tests, and consider the full suite since composition is shared.
- Docs/skill-only edits: no test run proves anything; run `make lint` only if scripts,
  workflows, or Go-adjacent config changed. State plainly that no tests were selected and why.
- Scripts, Makefile, `tools/versions.env`/`mise.toml` pins, `.golangci.yml`, CI workflow, or
  other tooling: `make check` (or at minimum `make lint` plus the affected script's own
  behaviour) — pin consistency and shell formatting are part of the gate.
- Broad/shared changes (store transaction helper, server construction, schema verification,
  anything `make check` would exercise differently): full `make test`, and `make check`
  before commit if the change is headed for the branch gate.

The final branch review is responsible for the exhaustive branch gate (`make check`). This
pass should not burn full-gate time twice by default.

## Rules

- Less owned complexity is better; line count is only a diagnostic. Never delete necessary
  correctness/durability code to improve the delta.
- Fix, do not propose, when intended behavior is established by the task/spec, current
  contracts, documentation (`docs/architecture.md`), tests, or accepted decisions.
- A branch/fallback/helper/test does not earn existence because a hypothetical corner case can
  be imagined. Name the current caller/contract/failure mode or cut it.
- Do not weaken a locked spec contract, a strict check, or the `make check` gate in the name
  of cleanup. Never add `|| true`, skips, blanket suppressions, or relaxed checks to make a
  change pass. A real contract conflict is a proposed deviation, not review permission to
  redesign silently.
- Report verification honestly, including blocked capabilities and unrelated worktree edits
  left untouched.

Guidance/prevention retrospectives belong to the final `branch-review`, not this pre-commit
pass.
