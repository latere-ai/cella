---
title: "State: desired and observed, the store contract, transactions, secret values, the journal, queues and operations, optional Postgres"
status: in-progress
track: core
depends_on:
  - specs/003-manifest-contract.md
  - specs/004-runtime-contract.md
  - specs/005-lifecycle-controller.md
affects: [internal/store/, internal/config/, migrations/]
effort: large
created: 2026-09-12
updated: 2026-10-14
author: changkun
---

# State

## Overview

Two states. Desired state is what a caller applied, resolved: every
`Sandbox`, `Secret`, `Volume`, `SandboxSet`, and `Environment` object,
with the status the controller writes beside it. It is the control
plane's and lives in the store. Observed state is what the data plane
reports about a sandbox: phase, timestamps, the shape granted, the
labels the driver stamped. It is the driver's, and the store keeps a
copy as an index, rebuilt from the driver at start and after a lost
watch. Beside them the store keeps secret values encrypted, the
revocation list for tokens, the spawn ledger, the event journal, and
the worker operation queue. Everything lives in
memory by default and in Postgres when `CELLA_DB_URL` is set. A
durable store is what lets a sandbox the data plane lost be recreated
rather than forgotten, and what lets several control plane replicas
share one set of desired sandboxes, one queue of them and one set of
workers; an in-memory store is what
lets one binary run on a laptop with nothing beside it.

This spec is `internal/store`'s implementation contract. The narrow
interfaces `controller` declares for itself ([[005-lifecycle-controller]])
are satisfied by an adapter in `internal/serve` over this store.

## Current state

[[043-postgres-store]] builds `internal/store`, both adapters, and one suite over them: desired state with a version, the observed index, the journal's append and read, the leases, and the secret value envelope. The seams it leaves are the revocations, the queue and the operations: their tables are in the schema and their interfaces are declared, with no accessor on `Tx` until a caller exists. [[026-direct-control-plane]]'s locked file snapshot stays for a single process with `CELLA_DATA_DIR` and no database.

Design provenance: The hosted platform kept all product state in Postgres and
read runtime truth from labels; the split into desired and observed is
what this spec adds, so that a durable store recovers a sandbox instead
of merely remembering it.

## Design

### The contract

```go
type Store interface {
	// Tx runs fn in one transaction: every write inside commits together
	// or not at all. The memory store holds one mutex for the duration.
	Tx(ctx context.Context, fn func(Tx) error) error
	Tx // the same method sets, outside a transaction, each call its own
	Ready(ctx context.Context) error
	Close() error
}

type Tx interface {
	Desired() Desired
	Observed() Observed
	Values() Values
	Revocations() Revocations
	Keys() Keys
	Ledger() Ledger
	Journal() Journal
	Operations() Operations
	Records() Records
	Leases() Leases
}

// v1.Object is the interface every kind implements (003): Kind, ID,
// Owner, Name, and the object itself for JSON.
type Desired interface {
	Put(ctx context.Context, obj v1.Object, ifVersion int64) (version int64, err error) // ErrVersionConflict when the row moved; 0 creates
	Get(ctx context.Context, kind, id string) (v1.Object, int64, error)
	ByName(ctx context.Context, kind, owner, name string) (v1.Object, int64, error)
	List(ctx context.Context, kind string, f Filter, page Page) (objs []v1.Object, next string, err error)
	Delete(ctx context.Context, kind, id string) error // marks deleted; the row stays until the journal is drained
	Count(ctx context.Context, kind, owner string) (int, error) // excludes phase Deleting and deleted rows (007)
	PutStatus(ctx context.Context, kind, id string, status any) error // the controller's; Rebuild never touches it
	LastApplied(ctx context.Context, id string) (*v1.Sandbox, error)
	SetLastApplied(ctx context.Context, id string, s *v1.Sandbox) error
}

type Observed interface {
	Put(ctx context.Context, environment string, s runtime.State) error
	Get(ctx context.Context, id string) (runtime.State, string, error) // state and its environment
	List(ctx context.Context, f Filter, page Page) ([]runtime.State, string, error)
	Rebuild(ctx context.Context, environment string, states []runtime.State) error // replaces that environment's rows only
}

type Values interface { // secret values; the one decrypting method has one caller, egress.Compile (018)
	Put(ctx context.Context, secretID string, plaintext []byte) (version int, err error)
	Open(ctx context.Context, secretID string) (plaintext []byte, version int, err error)
	Delete(ctx context.Context, secretID string) error
	Rewrap(ctx context.Context, oldKEK, newKEK []byte) (n int, err error)
}

type Revocations interface {
	Revoke(ctx context.Context, jti string, exp time.Time) error
	Revoked(ctx context.Context, jti string) (bool, error)
	Forget(ctx context.Context, before time.Time) (n int, err error) // rows whose exp passed
}

type Keys interface { // the registry of environment keys (021): one row per minted key, never the token
	Record(ctx context.Context, k Key) error                                  // jti, environment, subject, mintedAt, expiresAt
	Revoke(ctx context.Context, jti string, at time.Time) error               // marks the row; the earliest mark is kept
	List(ctx context.Context, environment string, p Page) ([]Key, string, error) // jti order, which is mint order
	Forget(ctx context.Context, before time.Time) (n int, err error)           // rows whose key expired
}

type Ledger interface {
	Debit(ctx context.Context, parentID string) error  // ErrBudgetExhausted at zero; atomic
	Credit(ctx context.Context, parentID string) error // the undo of 005 step 1
	Balance(ctx context.Context, parentID string) (budget, used int, err error)
}

type Journal interface {
	Append(ctx context.Context, e Event) (seq int64, err error)            // seq is per object, monotonic
	Pending(ctx context.Context, limit int) ([]Event, error)               // unacknowledged, next_attempt_at passed, one per object at most, oldest seq first
	Acknowledge(ctx context.Context, id string) error
	Defer(ctx context.Context, id string, attempts int, next time.Time) error
	Drop(ctx context.Context, id string) error
	ByObject(ctx context.Context, objectID string, page Page) ([]Event, string, error) // newest first
	Prune(ctx context.Context, before time.Time) (n int, err error)
}

type Operations interface { // the worker operation queue (021)
	Enqueue(ctx context.Context, op Operation) error
	Claim(ctx context.Context, environment, worker string, n int) ([]Operation, error) // unclaimed or claimed by a worker whose lease lapsed
	Acknowledge(ctx context.Context, opID string, result []byte) error
	Heartbeat(ctx context.Context, environment, worker string, at time.Time) error
	Workers(ctx context.Context, environment string) ([]Worker, error) // with their last heartbeat
}

type Records interface { // egress connection records (018); never the journal
	Append(ctx context.Context, sandboxID string, r Record) error
	BySandbox(ctx context.Context, sandboxID string, page Page) ([]Record, string, error) // newest first
	Prune(ctx context.Context, before time.Time) (n int, err error)
}

type Leases interface {
	Acquire(ctx context.Context, name, holder, address string, ttl time.Duration) (held bool, err error)
	Release(ctx context.Context, name, holder string) error
	Get(ctx context.Context, name string) (Lease, error)             // holder, address, and whether the term lapsed
	Holds(ctx context.Context, name, holder string) (bool, error)    // the write fence: the row for share
}
```

`Filter` here is the store's, distinct from `runtime.Filter`: `Owner`,
`Phase`, `Environment`, `Root`, `Parent`, `Labels map[string]string`,
`IDs`. `Page` is `Limit` and `Cursor`; a list returns the next
cursor or empty. `Event`, `Operation`, and `Worker` carry
the fields their tables below name.

### Desired state and status

One row per object holds the resolved JSON, the status JSON the
controller writes through `PutStatus`, the last applied desired state
for [[005-lifecycle-controller]]'s update diff, a version for
optimistic concurrency, and `deleted_at`. The API reads an object and
its version, resolves, and `Put`s with that version; a row that moved
in between is `ErrVersionConflict`, which [[008-api]] returns as 409
`version_conflict`. `(kind, owner, name)` is unique among rows with
`deleted_at` null, which is what backs `name_taken` and lets a name be
reused after delete. An environment's id is its name, so a create of a
deleted environment's name takes its row, at the version after the
deleted one's. Status carries the controller's own phases,
`Queued` and `Recovering`, which no driver reports and `Rebuild`
never removes. `Count` is the count ceiling's query
([[007-admission]]).

A sandbox's row holds two values that are credentials: the values of
`spec.env` and the gateway credential in `status.egressState`. With
`CELLA_SECRET_KEY`, the Postgres store takes both out of the row's
`data` and `status` on every write and seals them together in the
row's `sealed_key` and `sealed` columns under the envelope of secret
values below, with a data key of the row's own and the row's id as the
associated data of the value's box, so a sealed pair copied into another
row does not open there. `data` then holds the
string `"sealed"` at `spec.env`. Every release before migration 7
decodes that member as an object and refuses the row, so its
controller fails to load rather than serving the sandbox without its
environment and its credential; the marker is also what makes the
sealed columns the row's, so a row a process that does not seal wrote
after them reads as that process wrote it. A read puts both values
back, so `Desired` returns the object that was written and an API
response is what it was: the environment as the caller wrote it, the
credential stripped. A status write seals the credential it carries
beside the sealed environment. A delete drops both from the row,
sealed or not, since no read reaches a deleted row's object. Without a
key the store keeps both in the row, as earlier releases did, and
`cellad serve` logs that once at start. Once a row is sealed the key is
required: `Open` reads every sealed row's wrapped data key and refuses,
naming the count and the first row, a store with no key
(`ErrNoSecretKey`) and one whose key does not unwrap every one of
them (`ErrWrongKey`), so a replica started without the key stops at once
with that sentence rather than taking the writer lease and failing its
load. The memory store keeps desired state in the process and holds
both as written.

`SealCredentials` rewrites the rows an earlier release wrote: a live
sandbox row that holds either value in the clear is sealed, conditional
on the version it read and leaving that version as it was, so a
controller that loaded the row before writes it still; a deleted one is
cleared. Both run a page per statement. It reports how many rows it
rewrote and each it could not.
`cellad serve` runs it once it holds the writer lease and before its
controller loads, and logs both; a row it could not rewrite still reads
as it stands and is sealed by its sandbox's next write. A standby does
not run it, because the writer still serving would write the rows back
from what it loaded. During a rolling update only the writer reads
desired state, at its promotion, and the writer lease's fence refuses
every write of a writer that lost it, so an earlier release reads a
sealed row only as a standby promoted after a new writer, which refuses
the rows and exits; a process of an earlier release that starts after
migration 7 refuses the schema.

`UnsealCredentials` is the rewrite undone, paged and conditional on the
version the same way: each sealed row has both values put back into
its `data` and `status` as an earlier release wrote them, and its
sealed columns emptied. `Unseal` is the rollback around it, which
`cellad unseal` runs ([[014-release-and-installation]]): with no
replica holding the writer lease it takes the lease, unseals every
row, and migrates the schema down to the version before migration 7;
a database already below it is left alone. `Rotate`, which `cellad
rotate` runs, takes the lease the same way and rewraps every data key
under the next key.

### Observed state

One row per sandbox per environment, the driver's `State` as JSON
beside its stamped identity as columns, and the environment id.
`Rebuild` replaces the rows of one environment inside one transaction
and leaves every other environment's and every `objects` row alone;
after it, a desired sandbox with no observed counterpart is `Lost` and
the controller acts. `status.driver` and `status.isolation` come from
the environment's own status, not from this table.

### Secret values

Envelope encryption per [[018-egress-and-secrets]]: a random 32-byte
data key per secret, the value encrypted under it with AES-256-GCM,
the data key wrapped by `CELLA_SECRET_KEY` with AES-256-GCM. The row
holds the secret id, the version, the wrapped data key with its nonce,
and the ciphertext with its nonce; the two are separate columns so
`Rewrap` touches one. `Rewrap` moves the wrapped data key of every
sealed sandbox row too, so a rotation leaves no row the new key cannot
open. Each of its writes is conditional on the wrapped key it read: a
row written again in between holds a key the rotation never read, so
the rotation fails whole inside its transaction. `Open` is the only method that returns a
plaintext, and its only caller is `egress.Compile`, asserted by a test
over `go list -deps` and call sites. The memory store holds the same
ciphertext under the same KEK, so no store keeps a plaintext at rest.

### Revocations and the ledger

Revocations are `jti` and `exp`; `Forget` runs on the reaper's tick
and drops rows whose `exp` passed, environment keys included, since
they carry an `exp` ([[006-identity]]). The key registry keeps one
row per environment key the control plane minted until the key's
`exp` passes; a revocation marks the row and writes the revocation in
one transaction, and the same `Forget` tick forgets the expired rows
([[067-environment-list-ports-redirect-keys]]). The ledger is one row per
sandbox with `budget` and `used`; `Debit` is `UPDATE ... WHERE used <
budget` and reports exhaustion from the row count, so two concurrent
debits at one remaining unit yield one success, and `Credit` is its
undo.

### The journal

One row per event: `id` (`evt_`), `object_id`, `seq` per object,
`type`, `time`, `payload`, `attempts`, `next_attempt_at`, `acked_at`.
Delivery ([[009-events]]) runs on the replica holding the `journal`
lease: `Pending` returns at most one event per object, the lowest
unacknowledged `seq`, so a failing event holds the ones behind it for
that object and no other; `Defer` records the backoff; `Drop` after 24
hours of attempts. `ByObject` serves [[008-api]]'s `GET .../events`
newest first, paged by `seq`, and `After` the following feed's replay,
oldest first above a `seq`. `Store.Watch` hands a subscriber the rows
each transaction appended once it committed, in this process only.
Postgres retention is
`CELLA_JOURNAL_RETENTION` (default `720h`), applied by `Prune` on the
reaper's tick to acknowledged or dropped rows, keeping each object's
newest row so its `seq` never starts over ([[066-events-follow]]); the
memory store keeps
a ring of `CELLA_JOURNAL_CAP` per object and loses unacknowledged
events at process end, which the start-up log says.

### The scheduler's queue and capacity

The queue is the desired sandboxes whose phase is `Queued`, with their
`spec.scheduling` and their `createdAt` as the arrival; it has no table
of its own. The controller orders it on each pass of the loop that
holds the `scheduler` lease ([[057-scheduling-queue]]). A second row
per waiting sandbox would be written in step with the desired row on
every create, placement, deadline and delete, and a restart would
reconcile the two; migration 4 drops the `queue` table migration 1
created. Capacity in use is never stored: `cpu`, `memory`, and `sandboxes` are
the sum over desired sandboxes on the environment whose status phase
is `Pending`, `Starting`, `Running`, `Stopping`, or `Recovering`, and
`disk` the sum over those and `Stopped` and `Failed` as well, since a
stopped sandbox's storage stays on the substrate
([[020-scheduling-and-sets]]); a restart cannot double count.

### Operations and workers

`operations` rows are `id` (`op_`), `environment`, `sandbox_id`,
`type`, `payload`, `state` (`queued`, `claimed`, `acked`),
`claimed_by`, `claimed_at`, `attempts`, `result`. `Claim` hands a
worker unclaimed operations and ones whose claimer's heartbeat is
older than the worker lease, so a dropped connection redelivers to
whichever worker and replica is live ([[021-data-plane-workers]]).
`workers` rows are `environment`, `worker`, `replica`,
`last_heartbeat`; the environment's phase is computed from them and
written to its status by the replica holding the `environments`
lease. A worker's stream is one replica's; its claims and results are
every replica's.

### Memory

The default. Maps under one mutex, which is `Tx`. `Ready` is always
nil. Desired state is not durable, so the start-up log says recovery
is off and states the assumption that this process is the only
replica; two in-memory replicas cannot detect each other.

### Postgres

Selected by `CELLA_DB_URL`, a `postgres://` URL. Tables: `objects`,
`observed`, `secret_values`, `revocations`, `environment_keys`, `ledger`, `events`,
`egress_records`, `operations`, `workers`, `leases`. Migrations are embedded
under `migrations/` and applied at start through
`latere.ai/x/pkg/pgxmigrate.Up`, which imports no driver, so
`internal/store` blank-imports golang-migrate's `pgx/v5` driver and
hands the migrator the URL with its scheme rewritten to `pgx5://`.
Before `Up`, the store reads `schema_migrations`: a version above the
highest embedded migration is a start-up failure naming both, since
`Up` would report no change and run against a schema it does not know;
a dirty flag is a start-up failure naming the version, for the
operator to repair. `Ready` is `SELECT 1` with a 1 second budget,
inside [[002-repository-scaffold]]'s readiness budget. The pool is
sized by `CELLA_DB_MAX_CONNS` (default 4), because a replica set
shares the database's connection ceiling. Migration 7 adds the two
nullable columns a sealed sandbox row holds its values in; its down
migration refuses while any row holds sealed values, which no statement
could put back.

Indexes, one per query shape: `objects (kind, owner, name) unique where
deleted_at is null`; `objects (kind, owner, phase)` for lists and the
count; `objects (kind, environment)`; `objects (kind, root)`; a GIN
index on `objects.labels` for `?label=`; `observed (environment)`;
`events (object_id, seq)` and `events (next_attempt_at) where acked_at
is null`; `revocations (exp)`; `environment_keys (environment, jti)` and `environment_keys (expires_at)`; `egress_records (sandbox_id, at desc)`; `operations (environment, state, created_at)`;
`workers (environment, last_heartbeat)`.

### Leases

`leases` rows are `name`, `holder`, `expires_at` and `address`; `Acquire`
is a conditional upsert that records the address the holder is reached at.
Names: `writer`, `reaper`, `journal`, `scheduler`, `environments`, `autosize` ([[078-self-sizing-sandboxes]]), and
`pool:<environment>`; every TTL is 15 seconds and the holder renews at a
third of it. `writer` decides which replica opens the controller at all,
and a fenced write reads its row `for share` inside the write's own
transaction ([[076-rolling-replicas]]).

### Why two states

If the store were the only truth, a sandbox the store forgot would run
on unbilled while the control plane denied it existed. If the driver
were the only truth, a Pod evicted by a node drain would take a
tenant's environment with it and nothing would notice but the tenant.
Desired in the store and observed in the driver gives each failure a
recovery: a driver that lost an object is told to recreate it; a store
that lost its observed index rebuilds it from labels; the reaper keeps
running from labels either way.

## Not in this spec

Backups and restores of the Postgres tables
([[014-release-and-installation]]); the queue's ordering rule
([[020-scheduling-and-sets]], built by [[057-scheduling-queue]]); the worker protocol over the operations
table ([[021-data-plane-workers]]); the `v1.Object` interface
([[003-manifest-contract]]).

## Acceptance criteria

| Criterion | Test that proves it | State |
|---|---|---|
| Both stores pass one suite over every method of every interface; the memory store is exempt only from durability across a restart and the schema check | `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` over one `storetest` suite, the second in a test container | built for `Desired`, `Observed`, `Journal`, `Values` and `Leases` ([[043-postgres-store]], [[046-secret-kind]]), and for `Keys` as the suite's `Keys` case ([[067-environment-list-ports-redirect-keys]]); the seams have no accessor yet |
| Writes inside `Tx` commit together or not at all: a desired put plus a debit, and a desired put plus a count check, under a failure injected between them | the `Transactions` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore`, `TestSpawnDebitIsAtomic` | built ([[040-mesh-and-spawn]] closed the ledger half: a spawn's debit, the child's row and its record commit together) |
| `Put` with a stale version is `ErrVersionConflict`; with the current version it advances it | the `Versions` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | built ([[043-postgres-store]]) |
| `(kind, owner, name)` is unique among live rows and reusable after delete | the `Names` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | built ([[043-postgres-store]]) |
| `Rebuild` for one environment replaces only that environment's observed rows and touches no `objects` row; a desired sandbox with no observed counterpart is reported `Lost` and keeps its `Queued` or `Recovering` status | the `Observed` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | built ([[043-postgres-store]]) |
| `Count` excludes `Deleting` and deleted rows | the `Count` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | built ([[043-postgres-store]]) |
| A plaintext value is returned by `Open` alone; its only caller in the tree is the control plane's compile path; both stores hold ciphertext; `Rewrap` under a new key leaves every ciphertext byte unchanged and `Open` still works | `TestValuesAreConfined`, `TestRewrapRotatesTheKey` | built ([[043-postgres-store]], [[046-secret-kind]]); the confinement test parses every non-test file and holds `Values.Open` and `Controlled.OpenValue` to one caller each |
| `Debit` at one remaining unit under contention yields one success; `Credit` restores it | the `Ledger` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | built ([[040-mesh-and-spawn]]), with the budget carried by the debit rather than held in the row: `Debit(parentID, budget)`, `Credit`, `Used` and `Forget`, and the count under eight racing debits |
| `Pending` returns one event per object, oldest first, and holds later events behind a deferred one; `Drop` after the retry window; `ByObject` pages newest first; `Prune` respects retention | the `Journal` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | `Append`, `ByObject` and `Prune` built ([[043-postgres-store]]); `Prune` runs on the reaper's tick over `CELLA_JOURNAL_RETENTION`, `TestRetentionPrunesWhatIsDone` and `TestReapPrunesTheJournal`, and the memory journal keeps a ring of `CELLA_JOURNAL_CAP` per object, `TestTheMemoryJournalKeepsARing` ([[062-journal-retention]]); `Prune` keeps each object's newest row so its `seq` counts on, the `Sequence` case, and `After` and `Watch` serve the following feed, the `Follow` case and `TestBroadcastDropsASlowSubscriber` ([[066-events-follow]]); delivery waits for [[009-events]] |
| The queue orders by priority, fair share, arrival; capacity in use equals the sum over the named phases after a restart; no table holds the queue | `TestSchedulerHonorsQueueOrder`, `TestCapacitySurvivesARestart`, `TestTheQueueTableIsGone` | built ([[057-scheduling-queue]]), with the order read by the controller from the `Queued` rows rather than by a `Dequeue` over a table of its own |
| `Claim` redelivers an operation whose claimer's heartbeat lapsed, exactly once to a live worker | `TestOperationsRedeliver` | not built |
| A schema ahead of the binary and a dirty migration each refuse to start naming the version | `TestSchemaGuards` | built ([[043-postgres-store]]) |
| Every list and count query in the index list uses its index | `TestQueriesUseIndexes` with `EXPLAIN` | not built |
| Two holders contend for one lease; one holds; the other acquires after the TTL lapses | the `Leases` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore` | built, with renewal at a third of the term and a release on Close ([[043-postgres-store]]) |
| No package outside `internal/store` imports the Postgres driver or the migrator | `TestDriverIsConfined` | built ([[043-postgres-store]]) |
| `Open` refuses a store without the key, and one under another key, once any row is sealed, naming the count and the first row; a sealed pair copied into another row does not open there; `Rewrap` fails whole where a row it read is written before its write; `UnsealCredentials` and `Unseal` take the database to the schema before migration 7 with every value in its row, and refuse while a replica holds the writer lease; the clearing of deleted rows is paged | `TestOpenRefusesAKeyThatDoesNotOpenTheRows`, `TestASealedPairDoesNotOpenInAnotherRow`, `TestARotationThatRacesAWriteRotatesNothing`, `TestUnsealTakesTheDatabaseBack`, `TestAMaintenanceRunWaitsForNoWriter`, `TestRotateMovesTheKey`, `TestSealCredentialsReadsEveryPage`, `TestSealedCredentialsNamesItsMigration` | built |
| With `CELLA_SECRET_KEY`, no row of any table holds a sandbox's environment value or gateway credential after a create, an update, a status write and a delete, and every read by id, by name and in a list returns the object written, on both stores; an earlier release cannot decode a sealed row; a row an earlier release wrote reads as written and `SealCredentials` seals each live one and clears each deleted one once, keeping the row's version; a row written in the clear after a seal reads as written; a store without the key keeps the values in the clear, and a sealed row fails its load as one under another key does; `Rewrap` moves the sealed rows' data keys; a row the rewrite cannot open is reported and left; the down migration refuses a table holding a sealed row; `cellad serve` logs what the rewrite did and fails nothing | `TestNoRowHoldsACredential`, `TestRowsAnEarlierReleaseWroteAreRead`, `TestAWriteInTheClearAfterASealStands`, `TestAStoreWithoutAKeyKeepsTheValues`, `TestARotationRewrapsTheSealedCredentials`, `TestSealCredentialsReportsWhatItCannotSeal`, `TestTheSealedColumnsOutliveTheirValues`, the `Credentials` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore`, `TestSealCredentialsIsLoggedAndFailsNothing` | built |
