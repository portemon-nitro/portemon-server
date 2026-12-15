---
name: branch-review
description: Use when reviewing everything a portemon-server branch adds on top of its base (master by default) — a fresh-context, deletion-biased review of all unmerged work that fixes established issues directly, validates the branch premise and design intent, verifies the complete branch with make check, and reports whether the development system or agent guidance could have prevented material findings without bloating guidance.
---

# Branch Review

Review **all unmerged changes on the current branch** with a fresh reader and a strong bias
toward deletion, reuse, and fixing the owning invariant rather than the reported symptom.
Fix established issues directly. Leave only decisions whose correct behavior genuinely
requires the human.

For spec-driven branches, this is the only generic repository-quality review in the
implementation pipeline. Assume no per-deliverable cleanup reviewer has already handled
naming, residue, speculative branches/helpers, simplification, test quality, lint, or
adversarial correctness; own those concerns here across the complete integrated branch.

The review also performs a prevention retrospective after the code review. That retrospective
may recommend guidance changes, but it must not edit guidance during the review.

## Dispatch

Run the review in one fresh subagent with empty context. The point is a reader that has not
inherited the implementation agent's rationale.

The dispatch prompt contains only:

1. `Read .agents/skills/branch-review/SKILL.md and follow it.`
2. The repository root as an absolute path.
3. `Derive the complete unmerged scope yourself from git. Fix established issues directly.`
4. `Return: premise findings; structural/file/function/test findings and fixes; net line
   delta; findings deliberately left and why; guidance/prevention feedback; final
   verification and lint status.`

If a finalized implementation spec exists for the branch, also pass the absolute path to its
`SPEC.md`, **every deliverable file listed in its Deliverables table**, and the applicable
approved-deviation record, if any. Do not pass implementation notes, author summaries,
failed approaches, or design rationalizations. If the reviewer has no shell/git, the
dispatcher first stages `diff.patch` / `diff --stat` / `log --format=%B` artifacts under
`.agents/tmp/` and states who runs `make lint` / `make check`.

When the subagent returns, inspect the summary and independently verify the final branch gate
before reporting completion.

---

Everything below is for the review subagent.

## Scope

```bash
BASE="$(git symbolic-ref --short refs/remotes/origin/HEAD 2>/dev/null | sed 's|^origin/||')"
BASE="${BASE:-master}"
git merge-base HEAD "$BASE"
git diff --stat "$(git merge-base HEAD "$BASE")"..HEAD
git log --oneline "$(git merge-base HEAD "$BASE")"..HEAD
git status --short
```

In this repository the remote default is `master`; derive it as above rather than assuming,
and if the branch's protected target is known to differ, use that. Review every committed
and uncommitted change above the base, including untracked files. Read the complete head
version of changed files, not only diff hunks. If the branch is the base branch itself or the
merge base is `HEAD`, report that there is no unmerged branch scope and stop. Preserve
unrelated human edits in the worktree; do not absorb them into review fixes.

### Commit messages

Inspect every unmerged commit message in full:

```bash
git log --format=%B "$(git merge-base HEAD "$BASE")"..HEAD
```

Outside a spec-prescribed history (see `spec-based-development`, where deliverable messages
are literal and verbatim), every commit must have one non-empty subject line matching
`<scope>: <description>` (e.g. `server: ...`, `store: ...`, `ci: ...`), with no body,
trailers, or AI attribution. Fix history violations directly so the branch itself is clean.
Before committing any fix, confirm a human git identity is configured
(`git config user.name` / `user.email`); if none is configured, stop and ask — never commit
under a fallback identity.

## Load the owning guidance

Before judging design, read:

- root `AGENTS.md`;
- `docs/architecture.md` (owners, lifecycle, persistence, HTTP boundary, extension rules);
- `.agents/skills/review-checklist.md`;
- `CONTRIBUTING.md` when tooling, pins, or the check gate are touched;
- the owning package's tests and any changed scripts/workflows.

There are no nested `AGENTS.md` files, no `.agents/docs/` tree, and no ADR directory in this
repository; durability/defensive rules live in `AGENTS.md` and `docs/architecture.md`, and
the review checklist points at the applicable ones. Read git history only when the branch
changes an architectural choice, restores an apparent omission, or otherwise depends on
historical intent. Do not read history as ritual; use it to resolve a real intent question.

Repository guidance is the source of repository rules. This skill owns the review procedure,
not a duplicate architecture manual.

## Review method

Perform these passes in order. Do not sample a large branch.

### Pass 0 — premise and intent

Before accepting the branch's framing:

- Establish the current/base behavior that motivated the change when feasible.
- Identify the exact execution/data path where the problem or missing behavior occurs.
- Identify the owner/invariant the change should affect (ownership map in `AGENTS.md`) and
  inspect sibling callers/paths.
- Ask whether an apparent gap/omission/restriction was intentional. Check tests,
  `docs/architecture.md`, and targeted history when that question is material. Remember the
  load-bearing restrictions: `init`-only database creation, no implicit schema
  upgrade on `serve`, one SQLite connection through `store.Write`, and the single
  version-stamped embedded schema.
- Compare the branch's design assumptions with the real repository behavior. A branch built
  on a false premise is a finding even if its code is internally clean.

If a finalized spec is present, treat it as desired-state authority while still verifying its
current-state premises against the repository. Approved deviations supersede only the exact
contracts they replace.

### Pass 1 — overall change shape

Start from the changed-file/module graph before reading function bodies:

- Does each new production file earn permanent existence in an existing owner package
  (`internal/server`, `internal/store`, …) rather than a new package?
- Is the same concern implemented twice or in parallel with an existing owner?
- Are dependency directions preserved (`main` composes; `store` holds no domain policy;
  `server` owns the HTTP boundary; nothing simulates gameplay or invents outcomes)?
- Did a feature change grow a framework, manager, hook system, compatibility layer, route/
  config/table surface, or dependency beyond what its current consumers need?
- Could deleting or merging a structural unit make the remaining review smaller and clearer?

Make structural cuts first.

### Pass 2 — per-file organization

For each surviving changed file:

- Does it own one coherent responsibility within its package?
- Is exported surface minimal and backed by current consumers? Are internals exported
  only to make tests easier?
- Are responsibilities duplicated across neighbouring files/packages?
- Are related operations colocated with the state/invariant they own?
- Are comments current contracts/facts rather than implementation-history prose?
- Are new config keys, routes, schema changes, or script/tooling changes each backed by an
  implemented consumer and registered consistently (config schema, routes in `server`,
  `schema.sql` + version bump, script file lists/checks where applicable)?

### Pass 3 — function and control flow

Read function bodies against `.agents/skills/review-checklist.md` and applicable guidance
in `AGENTS.md` / `docs/architecture.md`. Inspect every new fallback, compatibility branch,
recovery path, wait/poll, cache/state flag, and helper layer. Require a reachable current
caller, contract, invariant, or failure mode to keep extra complexity. Pay special
attention to: unchecked errors, dropped contexts/cancellation, transactions or locks held
across network waits, success reported before `store.Write` commit, error responses
leaking SQL/paths/tokens/bodies, relaxed strict-JSON checks, and shutdown ordering
(cancel waits → drain → close DB → release lock).

### Pass 4 — tests

Review missing and excessive coverage:

- Does the suite prove changed behavior at the owning boundary (table tests for
  config/JSON/error boundaries; real SQLite files for `store`; real HTTP via
  `httptest`/loopback for `server`; `run()` harness for CLI lifecycle)?
- Does real production composition get exercised where composition itself is the contract?
- Are failure/lifecycle sequences covered where material: rollback, restart identity,
  lock contention, failed initialization, snapshot failure leaving nothing published, shutdown
  during a wait?
- Are tests freezing expected-to-change representation or scanning source text instead of
  behavior/invariants?
- Are fake-driven production branches or mock-only persistence proofs present?
- Is expensive setup duplicated when one scenario could prove related postconditions?
- Are tests deterministic under `-race -shuffle` (ephemeral ports, temp dirs, no
  env-mutating parallelism, no sleeps as synchronization)?

For a spec-driven branch, independently reconcile every acceptance scenario in the finalized
deliverables against the tests at `HEAD`. Map scenarios by behavior; permanent test names
must not contain temporary acceptance IDs. Treat a scenario as unsatisfied when it is
missing, materially weakened, moved below its prescribed observable boundary, bypasses
required production composition, or no longer proves the specified expected result. Do not
rely on implementation notes, author scenario mappings, or claims that a changed test is
mechanically equivalent; establish the equivalence from the spec and test itself.

Fix tests and production design together when difficult testing exposes unnecessary coupling.

### Pass 5 — explicit simplification/replacement pass

Apply the replacement ladder from `.agents/skills/review-checklist.md` to every substantial
new abstraction, dependency, helper layer, option, hook, compatibility path, route, config
key, and public API. For each retained piece of permanent surface, be able to name its
current consumer and the responsibility/invariant that earns it.

Prefer a few high-confidence cuts over speculative churn. Net line delta is a diagnostic, not
an acceptance criterion.

### Pass 6 — adversarial correctness

Re-read the surviving design looking specifically for subtle bugs: partial acquisition
across lock → open → schema-check → bind, cleanup removing files it did not create,
rollback and publication failures, stale or shared database state, ordering of shutdown
vs. in-flight handlers, reentrancy of `store.Write` callbacks, `.service.lock` inode
handling, snapshot staging/publish races, error mapping that hides corruption, ambiguous
error-code/envelope strings, and accidental contract changes to routes, config, headers,
or the snapshot manifest format. Apply the durability rules in `AGENTS.md` and
`docs/architecture.md` ("Lifecycle", "Persistence", "HTTP boundary").

## Applying fixes and verification

Fix established issues directly, working in small edits and running focused tests as useful
(`go test -race -run '^TestName$' ./internal/<pkg>/`). Do not preserve buggy behavior merely
because changing it changes output when intended behavior is established by the task/spec, a
current contract, `docs/architecture.md`, or an accepted decision.

Leave an issue unresolved only when the correct behavior/design genuinely requires a human
choice. State the alternatives and evidence concisely.

Before declaring the review complete:

1. Run `make lint` (`scripts/check.sh --static`: tidy/verify, pin consistency,
   golangci-lint, actionlint, shellcheck, shfmt, gitleaks) and fix every finding at its
   source. There is no `scripts/lint.sh`; `make lint` is the fast static subset and the
   pre-commit hook runs exactly it.
2. Run the full suite with `make test` (`scripts/test.sh`, `-race -shuffle`).
3. Run `make check` — the canonical gate, identical to CI — including govulncheck, linux
   amd64/arm64 builds, and bounded fuzzing (`scripts/fuzz.sh`). Missing tools mean
   `make bootstrap` first; a gate that could not run is blocked evidence, never green.
4. Re-run affected verification after review fixes.
5. Report any remaining infrastructure/capability block honestly.

## Prevention and guidance feedback

After code findings are settled, ask of each **material failure class**, not every nit:

> Could the development system have prevented this issue earlier, and what is the cheapest
> authoritative prevention layer?

Classify the cause first:

- **missing knowledge** — a repository fact was absent or scoped where the agent would not
  reasonably discover it;
- **missing decision rule** — the facts were available, but the guidance did not tell the
  agent how to choose between plausible designs;
- **guidance discoverability** — the right rule existed but was duplicated, buried, or in
  the wrong scope;
- **mechanization gap** — agents are being asked to remember something a code invariant,
  API, lint/static/build gate, or test can enforce more reliably (e.g. a `.golangci.yml`
  rule, a `scripts/check.sh` consistency check, a typed owner API);
- **ordinary implementation defect** — no durable process/guidance change would reasonably
  prevent the mistake.

Recommend prevention in this order:

1. Make the bad state impossible through code/design invariants.
2. Change the owning API/responsibility so the correct path is natural.
3. Add a low-false-positive lint/static/build gate (`make check` paths).
4. Add/strengthen a durable behavioral test at the owning package.
5. Clarify, consolidate, or relocate existing guidance (`AGENTS.md`,
   `docs/architecture.md`, or the relevant skill in `.agents/skills/`).
6. Add a new narrow guidance rule only when judgment cannot be mechanized reliably.
7. Make no prevention change when the defect is ordinary or too specific.

### Anti-bloat gate for new guidance

Recommend a genuinely new permanent rule only when all applicable answers are yes:

- Does it describe a recurring/plausibly recurring **class** of mistakes rather than this
  implementation detail?
- Would an agent need this judgment before code exists, rather than being better protected
  by code, API shape, tooling, or tests?
- Is the rule not already clearly implied by existing guidance?
- Is there one obvious home: root `AGENTS.md`, `docs/architecture.md`, or a workflow skill
  under `.agents/skills/`?
- Can the rule be short and decision-oriented rather than preserving incident history?
- Does expected recurrence/severity justify the context cost?

Prefer **replace/strengthen**, **consolidate**, or **relocate** over **append**. Root
`AGENTS.md` is intentionally compact; treat roughly 2,000 words as a budget, not a target. A
proposal that grows it should normally identify an equal or larger deletion/relocation.

Do not edit agent guidance during this branch review. Report recommendations separately so a
later guidance-gardening change can deduplicate, generalize, reject, or mechanize them without
contaminating the code review.

For each recommendation report:

- material finding(s) that triggered it;
- failure-class classification;
- best prevention layer;
- whether this strengthens/relocates existing guidance or proposes a new rule;
- concise proposed rule or mechanism;
- why it passes the anti-bloat gate.

If no guidance/process change is justified, say so. End the section by answering: **Could the
development system have prevented any material findings without bloating agent guidance?**

## Rules

- Evidence is required for keeping complexity, not for deleting speculative complexity.
- Preserve intended contracts, not accidental implementation structure.
- The branch diff is the scope, but material pre-existing debt in directly touched code may
  be fixed when doing so makes the branch simpler or safer; label it in the summary.
- Never use implementation notes/author rationale to excuse a design. Review the code,
  repository contracts, accepted decisions, and spec/deviations when present.
- Never weaken `make check`, add `|| true`/skips/blanket suppressions, or relax a strict
  check to make the branch pass.
- Report final verification truthfully. Never turn an unavailable capability into green.
