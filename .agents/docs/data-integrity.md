# Data integrity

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
cannot rewind a head. Session state is memory-only, so losing a
session, a connection, or a boot never erases or invents a
decision; outcome routes read the ledger directly.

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

## Bounded retention

Retention is bounded by the same logical byte budgets for saves
and trades. Save payloads keep the newest five revisions per
playthrough under per-account and total caps. Trade rounds charge
4096 bytes of metadata from creation (including empty, aborted,
and indeterminate rounds), the actual selected-record bytes, and
the manifest — reserved at the 128 KiB worst case while offers
are accepted, retained at actual size after the decision, and
split between the two participant accounts by seat. Quota refusal
happens before a round or offer is accepted, so a later
confirmation never fails on a new discretionary charge. Server
completion of these endpoints does not prove gameplay legality:
the server records the bilateral decision and the clients'
application receipts, while record validity and escrow remain
client responsibilities.
