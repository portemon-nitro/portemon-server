# Data integrity

## Authorization at the durable write

Request-start authentication is never write authorization. Every
transaction that mutates durable state revalidates the device
inside the same transaction, before receipt lookup or any
mutation (`requireDeviceValidTx`): a credential revoked or
recovered after the body read began cannot approve a pairing,
publish or delete a save, replay a receipt, or revoke devices.
The same transaction-local check also joins the account
moderation row, so a banned account's credential is rejected
before any receipt lookup or mutation, and the request-start
`authenticate` join refuses banned accounts (and, fail-closed,
accounts whose moderation row is missing) the same way.
Invalid credentials and database failures stay distinguished.
Authenticate early only to bound costly I/O (for example before
taking an upload slot); the transaction-local check is what
licenses the effect. Regression shape: pause a real request
after authentication with a blocked body reader, revoke/recover,
release, and require rejection with no state change.

## Durable decisions and recovery epochs

The SQLite database is the only authority for acknowledged state:
account credentials, friend registrations, save revisions, and
trade decisions. Success is reported only after the transaction
commits (`synchronous=FULL`, WAL, one connection). Immutable,
forward-only migrations record schema history; snapshots publish
through `VACUUM INTO`, verification, sync, and rename, never by
copying live files.

A trade round has exactly one persisted terminal decision,
`committed` or `aborted`, written atomically with both
playthrough trade heads. Terminal rows are never rewritten:
retries return the recorded outcome, and an abort after a commit
cannot rewind a head. Confirmation retries bind the immutable
prepared manifest revision and digest (carried in the retained
manifest bytes), not the mutable row revision the terminal
transition advanced. Session state is memory-only, so losing a
session, a connection, or a boot never erases or invents a
decision; outcome routes read the ledger directly. Cooperative
Frontier challenges and their child battles are likewise
memory-only session state: no barrier, battle result, reward,
or streak is written to SQLite, and losing the boot loses the
challenge without inventing an outcome.

Retry tests must resend the **original request bytes** (same
identifiers, same body) after losing the response, and assert
unchanged durable effects — rebuilding a request from the latest
response is a different request against new state, not a retry.
The same rule applies across phase boundaries: party-refresh
acks and accepted offers replay from retained receipts/durable
hashes after settlement instead of re-executing live guards.

Disaster recovery changes the recovery epoch. Snapshot rollback
can therefore produce three distinct trade views, and the server
keeps them distinct:

- a terminal row present in the snapshot stays terminal;
- a round created after the snapshot is missing and reports
  `trade_unknown` — absence is never read as an abort;
- a nonterminal row resurrected from an older epoch reports
  `indeterminate`, keeps its playthrough reservation, and refuses
  confirmation, offers, and aborts. Uncertainty blocks that
  playthrough instead of silently refunding a potentially spent
  record; only an explicit user recovery decision outside the
  automatic protocol resolves it.

Ordinary restarts keep the epoch. Startup recovery durably aborts
same-epoch pending rounds before readiness, because both
confirmations cannot exist without the terminal row; a failed
recovery keeps the server unready. The asynchronous backup RPO is
separate from live transaction durability: the newest recoverable
snapshot bounds what a restore can know, and the views above are
how that bound surfaces to clients.

Asynchronous exchanges keep the same three-way distinction.
A listing is durable escrow, not a synchronous reservation: it
does not set `active_trade_id`, never expires, and is untouched
by startup recovery. Each operation commits atomically with its
actor's single shared sequence advance, and the merged
`/transfers` history reads synchronous and asynchronous entries
by that one sequence; a gap or duplicate fails the read instead
of silently shortening history. After a restore, committed
outcomes stay readable verbatim, a missing operation is unknown
(never an abort or a refund, and neither a fence nor the late
original request may recreate it), and a resurrected
nonterminal listing is indeterminate: public-invisible and
blocking server adoption, save upload/deletion, and further
transfer admission for its playthrough until explicit user
recovery outside the automatic protocol. A current-epoch
cancellation fence wins or loses atomically against the
original request, never both.

## Account moderation

Every account has exactly one `account_moderation` row, created
atomically with the account (and backfilled for pre-existing
accounts by migration), holding a random 32-lowercase-hex
`report_ref` that never changes and is never client-selected.
The offline operator ban runs under the exclusive storage lock:
one transaction sets the ban timestamp and reason (1-256 Unicode
scalars, no controls), revokes every active device, and deletes
approved unclaimed pairings. A repeat ban is idempotent and keeps
the first reason; unban clears both fields and leaves devices
revoked, so return is by recovery-key issuance only. Recovery
and pairing claim re-check eligibility inside their issuing
transactions and mint nothing for a banned account — a refused
claim leaves the pairing unconsumed. The ban deletes no saves,
friend edges, or trade records, and a non-banned counterparty's
committed trade outcome remains readable. As with every durable
decision, a ban is only as current as the restored snapshot: a
restore to a snapshot taken before the ban undoes it within the
RPO, and operators reconcile bans issued after that snapshot.

## Bounded retention

Retention is bounded by logical byte budgets, a physical
free-space reserve, and bounded ephemeral cleanup — one
account of the rules:

- **Logical budgets.** Save payloads keep the newest five
  revisions per playthrough under per-account and total caps.
  Trade rounds charge 4096 bytes of metadata from creation
  (including empty, aborted, and indeterminate rounds), the
  actual selected-record bytes, and the manifest — reserved at
  the 128 KiB worst case while offers are accepted, retained at
  actual size after the decision, and split between the two
  participant accounts by seat. Quota refusal happens before a
  round or offer is accepted (all charged accounts checked), so
  a later confirmation never fails on a new discretionary
  charge. Gift receipts charge 4096 bytes plus the exact stored
  template bytes per receipt against the same account and
  aggregate budgets, with a per-account receipt count cap; an
  existing receipt replays without new growth, so a refused
  claim leaves no partial row and a retry under an exhausted
  budget still returns the stored entitlement. Gift receipts
  are lifetime history for their playthrough (including after
  the save is deleted) and are never pruned to make room.
- **Exchange ledger.** Listings charge 4096 bytes per row plus
  exact stored record and preview bytes; operations charge
  4096 per row plus the full stored decision bytes, including
  the payloads embedded in the decision, because the decision
  is a second persisted representation of those bytes; the
  fixed row charge already covers the application
  acknowledgement columns, so acknowledging adds no charge.
  New operations are admitted only within the per-account
  operation cap after reserving one completion row per
  outstanding listing, so terminal settlement always has its
  reserved slot. A deposit is admitted only if the aggregate
  budget also covers the worst-case eventual incoming record
  and one terminal decision, so a committed claim or withdrawal
  never needs a new discretionary charge; exchanges charge the
  buyer, and terminal completions are exempt from quota and
  reserve refusal. Operation rows are capped per account and
  are never pruned.
- **Terminal publications.** A publication charges 4096 bytes
  plus its exact profile and canonical payload bytes to the
  publisher, a view or save row charges 512 bytes to the
  viewer, and ranking and location rows charge 1024 bytes each,
  all inside the same account and aggregate budgets. Active
  publications cap at 20 per kind per account with a 256-row
  retained total, views cap at 1000 distinct viewers per item
  and 4096 rows per viewer, and ranking rows are retained for
  the current and three previous weeks. Publications expire 90
  days after upload (views never extend retention); owner
  deletion hides a record immediately and leaves a tombstone
  for at least the seven-day receipt window, after which the
  bounded cleanup purges the payload, species projections, and
  view rows together. Public reads re-check expiry, deletion,
  and publisher eligibility at query time, so an expired or
  banned-owned record is invisible before any purge runs.
  Publication rows are display data only and never carry the
  trade ledger or any ownership entitlement.
- **Tower challenges and teams.** A rank row charges 1024
  bytes; a challenge charges 4096 bytes plus its exact frozen
  snapshot bytes, and while it is open it also carries the
  reserved worst-case terminal growth (8 KiB result plus
  16 KiB optional team), released at the terminal decision in
  favour of the actual result bytes; a published team charges
  4096 bytes plus its exact team and profile bytes. All of it
  sits in the same account and aggregate budgets, summed once
  into the shared aggregate. Creation is refused on quota or
  physical reserve before any row lands; the terminal result
  is pre-reserved, so it never fails on a new discretionary
  charge, and rank update, optional publication (including
  atomic oldest-team replacement at the twenty-team cap), and
  the committed outcome land in one transaction. Open
  challenges expire after thirty days with no inferred result;
  terminal snapshots are pruned thirty days past terminal and
  retained as digest-plus-outcome summaries for ninety days in
  total, and expired teams stop being visible at ninety days.
  Frozen snapshots are private entitlements: a publisher ban
  hides the team from selection, counts, and leaders but never
  rewrites a downloaded snapshot, and an old-epoch open
  challenge after restore is indeterminate until explicitly
  abandoned.
- **Physical reserve.** The same admission predicate charges
  worst-case growth headroom against a 32 MiB free-space floor
  for *every* persistent-growth path: new accounts/devices and
  pairings, pairing claims, new friend edges, playthrough
  identities, save versions, trade reservations/offers, gift receipts,
  new terminal publications, views, ranking contributions,
  location rows, and tower challenges.
  Account recovery deliberately uses a smaller 4 MiB emergency
  floor; revocation and terminal trade transitions are never
  reserve-gated. The floor is a documented minimum safety
  allowance, not a claim to cover full restore — WAL/checkpoint,
  backup staging/cache, and restore headroom are operational
  budgets sized from measured disk capacity (see
  `docs/deployment.md` and `docs/backup-and-recovery.md`).
  Logical budgets are not disk budgets: save payload bytes
  exclude indexes, metadata, and table growth.
- **Mutation receipts.** Ordinary receipts charge 4096 bytes
  per row plus their exact stored response bytes in the same
  budgets, admitted (with the physical reserve) inside the
  mutation transaction before commit; a retry replays the
  stored reply and never re-runs the effect. That full receipt
  is mandatory for mutable operations, however small (Geonet
  location, weekly rankings, terminal marks/deletion): a
  delayed retry must not undo a later deliberate change or
  rewrite rows. Only operations whose durable domain record is
  the immutable, request-hash-binding decision (a terminal
  publication, a gift entitlement, a tower challenge/result/
  abandon record) may instead store a compact hash-bound
  receipt with no response body and re-derive the reply;
  their callback must be inert when the decision exists. When
  budgets or reserve refuse even that compact row, the
  committed domain reply still returns (the domain row carries
  the binding), so a known replay never fails on receipt
  growth and repeated publications or claims cannot amplify
  stored bytes; any other admission failure aborts. Save
  deletion keeps full replay but admits its small receipt
  under the emergency reserve when it genuinely reduces
  logical usage, even above the normal budgets.
- **Ephemeral cleanup.** Expired mutation receipts, expired
  pairings (after a day past expiry), and consumed pairings
  (after a week, keeping the no-double-claim answer meanwhile)
  are reclaimed in bounded batches from maintenance, never by
  unbounded deletes inside caller transactions. Terminal
  trade/save decisions are never deleted to make room.

Server completion of these endpoints does not prove gameplay
legality: the server records the bilateral decision and the
clients' application receipts, while record validity and
escrow remain client responsibilities.
