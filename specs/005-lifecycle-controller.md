---
title: "Lifecycle controller: desired to observed, the phase machine, create and update, the reaper, recovery, cascade"
status: in-progress
track: core
depends_on:
  - specs/003-manifest-contract.md
  - specs/004-runtime-contract.md
affects: [controller/, internal/config/]
effort: large
created: 2026-09-12
updated: 2026-10-18
author: changkun
---

# Lifecycle controller

## Overview

The controller makes observed state match desired state: it turns a
resolved manifest into calls on a `Driver` and keeps the sandbox in
the state the manifest asks for until the manifest says it should end.
It owns the phase machine, the ordered create with its undo, the
update path that keeps the boundary from widening mid-change, the
reaper that stops idle sandboxes and deletes expired ones, recovery
of a sandbox the data plane lost, the workload token's re-mint, and
the cascade over a spawn tree. Placement, pools, queues, and sets are
the scheduler's, in [[020-scheduling-and-sets]], which lives in the
same package. `controller` is exported: a platform importing it gets
the same lifecycle `cellad` runs, against any conforming driver, and
supplies the collaborators through interfaces `controller` declares,
since it imports nothing under `internal/` ([[001-architecture]]).

## Current state

[[026-direct-control-plane]] implements synchronous native create, inspect, list, start, stop, and delete with durable intent. [[037-lifecycle-enforcement]] implements the reaper's deadline rules, the `Lease` and `Clock` seams, and `Touch`. [[043-postgres-store]] implements the `lost` rule, `Recovering`, the recreation from desired state and the grace without a durable store, over the store and the observed index of [[010-state]]. [[084-image-volumes]] implements step 4 for the mounts of `spec.volumes`: the binding under the controller's lock before the row is written, with `volume_busy` for an attach the access table excludes; a placed sandbox waiting while a volume it is bound to is filled and failing `CreateFailed` with `VolumesAttached` `False` on one that failed; the mounts in the `CreateSpec`; recovery that remounts them and fails `VolumeMissing` on a volume gone, failed or lost; and a delete that releases the volumes, deleting one that does not retain with its last sandbox. `Change.Volumes` is not built. [[045-workload-tokens]] implements the `token` rule over the `Tokens` seam, the mint at step 5 of the create order with its undo, the re-mint at recovery with the previous `jti` revoked, and the revocation a delete writes. [[058-preemption]] implements the preemption edges: the scheduler stops a victim through its driver and writes `Running` to `Queued` with `Scheduled Preempted` in one write, since the driver's stop is synchronous and a crash between a `Stopped` and a `Queued` write would leave the victim outside every queue; a preempted sandbox leaves `Queued` by a `Start` of the object its driver kept rather than through `Pending` and a create, and while it waits the `autoDelete` rule is not asked of it. [[072-create-answers-at-once]] answers a create once step 2 has written it, `Pending`, and finishes steps 3 onward in the scheduler loop of [[020-scheduling-and-sets]], with the driver's create and the first read outside the controller's lock, a status write carrying the boundary and the identity before the driver call, `ErrAlreadyExists` taken as this sandbox's own object, and a placed sandbox a restart left realized by the loop's first pass; a pool adoption stays on the request. [[078-self-sizing-sandboxes]] adds the sizing loop under the `autosize` lease, which reads every running sandbox with a ceiling once per `CELLA_AUTOSIZE_INTERVAL`, raises its memory through `Driver.Update` with `Change.Resources`, restarts it at the larger size with the controller's lock released where the node cannot hold the raise, starts it again at the size it holds where a kill follows a move that found no room, presents it as `Starting` with reason `MemoryRaised` or `MemoryNotRaised` on every read from the kill or the move's stop until it runs again, and gives an update's changed CPU ceiling to the driver, which is the first field an update carries to a driver. A start is taken from `Stopped` and from `Failed` where the runtime holds the workspace, under the count ceiling of [[080-running-sandbox-count]], and refused for a sandbox the control plane failed itself. Reconciliation of the other fields of an update and the cascade remain to build.

Design provenance: The reaper's rules come from the hosted platform, where
they have run for months; the phase machine, the ordered create with
undo, recovery from desired state, and the cascade are written down
here for the first time.

## Design

### Phases

```mermaid
stateDiagram-v2
  [*] --> Pending: apply accepted (API)
  Pending --> Queued: queued environment, no capacity (scheduler)
  Queued --> Pending: capacity granted (scheduler)
  Queued --> Failed: startDeadline, reason StartDeadline (scheduler)
  Pending --> Failed: create failed, reason CreateFailed or NoCapacity (controller, scheduler)
  Pending --> Starting: driver has the object (watch)
  Pending --> Stopped: main process exited 0 before the sandbox was first read, reason Exited (reaper)
  Pending --> Failed: main process exited non-zero or killed before the sandbox was first read, reason Exited or OOMKilled (reaper)
  Starting --> Running: Ready condition true (watch)
  Starting --> Failed: terminal error, reason DriverFailed (watch)
  Starting --> Lost: object gone, or its driver reports it Lost (reaper)
  Running --> Stopped: main process exited 0, reason Exited (reaper)
  Running --> Failed: main process exited non-zero or killed, reason Exited or OOMKilled (reaper)
  Running --> Stopping: Stop (API), autoStop (reaper), preemption (scheduler)
  Stopping --> Stopped: (watch)
  Stopped --> Starting: Start (API)
  Stopped --> Queued: requeue after preemption, Scheduled Preempted (scheduler)
  Queued --> Starting: a preempted sandbox placed again, Start (scheduler)
  Queued --> Stopped: a preempted sandbox placed again whose workload ended before it was read (scheduler)
  Running --> Deleting: Delete (API), expired (reaper), parent deleted (cascade)
  Stopped --> Deleting: Delete (API), autoDelete or expired (reaper), parent deleted (cascade)
  Pending --> Deleting: Delete (API), parent deleted (cascade)
  Queued --> Deleting: Delete (API), parent deleted (cascade)
  Starting --> Deleting: Delete (API), parent deleted (cascade)
  Failed --> Deleting: Delete (API), expired (reaper), parent deleted (cascade)
  Running --> Starting: killed for memory with room under resources.max.memory, or moved to a node with room, reason MemoryRaised (autosize)
  Running --> Starting: killed for memory where no larger size could be placed, started again at the size held, reason MemoryNotRaised (autosize)
  Failed --> Starting: Start, where the runtime holds the workspace (API)
  Failed --> Starting: Update raises resources.max.memory of a sandbox killed for memory at it, reason MemoryRaised (API, autosize)
  Recovering --> Deleting: Delete (API), parent deleted (cascade)
  Running --> Lost: object gone, or its driver reports it Lost (reaper)
  Stopped --> Lost: object gone, or its driver reports it Lost (reaper)
  Lost --> Recovering: desired state durable, environment Ready (reaper)
  Lost --> Deleting: not durable, grace passed, environment Ready (reaper)
  Recovering --> Starting: recreated (controller)
  Recovering --> Pending: recreated, not started yet (controller)
  Recovering --> Stopped: recreated, and its workload ended before it was read (controller)
  Recovering --> Failed: attempts exhausted or volume missing, reason RecoveryExhausted or VolumeMissing (controller)
  Deleting --> [*]: (watch)
```

Every edge names its trigger and its owner. `Delete` is accepted in
every phase and moves the sandbox to `Deleting` at once, which is
what [[008-api]] returns.

`Failed` is terminal until a client acts: nothing the control plane
does on its own leaves it, and a client that reads `Failed` knows the
sandbox will not come back by itself. Three acts leave it. A delete
removes the sandbox and its workspace. A start runs the workload again
on the workspace, where there is one. An update that raises the memory
ceiling of a sandbox killed for memory at it gives it room, and the
control plane starts it at the next size
([[078-self-sizing-sandboxes]]).

A failure is one of two kinds, and which it is decides whether a start
is taken. They are told apart by who reported the failure:

| The failure | Reason | The workspace | `Start` |
|---|---|---|---|
| the workload ran and ended: its main process exited non-zero | `Exited` from the native runtime, `Error` from Kubernetes, none from Podman, each with `status.exitCode` | held by the runtime | taken |
| the workload was killed for memory, with no memory ceiling or at it | `OOMKilled` | held by the runtime | taken |
| the runtime ended the workload for a reason of its own, such as a node that evicted the Pod | the runtime's own word, such as `Evicted` | held by the runtime | taken |
| the create made nothing, or was undone | `CreateFailed` | none: the create's undo removed what it made, and ended the identity and the boundary it had minted | `phase_conflict` |
| a direct environment had no room | `NoCapacity` | none: no runtime was asked | `phase_conflict` |
| a queued sandbox was never placed | `StartDeadline` | none: no runtime was asked | `phase_conflict` |
| the runtime lost the sandbox and recovery gave up | `RecoveryExhausted` | none the runtime reports | `phase_conflict` |
| the runtime lost the sandbox and recovery found one of its volumes gone | `VolumeMissing` | none the runtime reports | `phase_conflict` |

The rule in the controller is the general one, of which the table is
the cases: a start of a `Failed` sandbox is taken when the runtime's
own read finds the sandbox, which is what holding its workspace means,
and the stored status is not one of the five the control plane writes
itself. The reason a runtime gives is not consulted, so a reason this
table does not list, from a runtime that holds the sandbox, starts.
The stored reason is consulted for the five because the undo of a
create ends the sandbox's identity and its boundary, and no object a
runtime happened to keep under the id is a sandbox to run without
them. `VolumeMissing` is refused by the rule although recovery does
not write it yet, since recovery reattaches no volume
([[043-postgres-store]]). The refusal is `phase_conflict` with the
reason in the developer detail.

A start of a `Failed` sandbox is the start of a `Stopped` one in
everything else. It is held to the owner's count ceiling, since a
failed sandbox takes no slot and a running one does
([[080-running-sandbox-count]]). The runtime builds the workload from
the specification it recorded at the create, at the size the sandbox
last held, on the same workspace: on Kubernetes the Pod that ended is
removed and a new one made on the same claim. The workspace is kept,
every file of it; every process is gone, and so is every file outside
the workspace, as after a stop and a start. It is one start: a
workload that ends again leaves the sandbox `Failed` again, and
nothing starts it a second time but another call. The driver suite
holds every runtime to this in `StartAfterFailureKeepsTheWorkspace`
([[004-runtime-contract]]).

A sandbox the control plane is starting again for its memory is never
`Failed`, and never `Stopped` ([[078-self-sizing-sandboxes]]): a client
that met `Failed` there would act on a sandbox that is already coming
back, and a start of it is `phase_conflict` because the start is being
made. Its driver reports the workload killed for memory, or absent
while the start replaces it, and the controller presents it as
`Starting` wherever a driver's read becomes a sandbox's status: the
read behind every API answer, and the status it stores. The reason
says at which size: `MemoryRaised` where it is started at a larger one,
and `MemoryNotRaised` where no larger size
could be placed a moment ago and it is started at the size it holds,
so that a kill there does not leave it down. The presentation is
computed from the read itself by the decision the sizing loop acts on,
so it holds from the kill on, before the loop has read the sandbox,
and until it runs again. A sandbox killed for memory is `Failed` with
reason `OOMKilled` where the control plane will not start it: with no
room left under its ceiling, with no ceiling, or after it was started
at the size it holds as often as that spec allows and killed again. A
client's start brings it back at the size it holds.
`Stop` keeps the managed workspace and every attached volume; nothing
is lost until `Delete`. `Queued` and `Recovering` are the
controller's; a driver never reports them. Every terminal transition
emits one event of [[009-events]] with a reason from that spec's one
enum, whoever wrote it.

### The contract

```go
// Reconcile brings one sandbox's observed state to its desired state
// and returns the status the API stores and serves. It is idempotent:
// a call that finds its work done returns the current status.
func (c *Controller) Reconcile(ctx context.Context, desired *v1.Sandbox) (*v1.SandboxStatus, error)

type Options struct {
	Store     Store      // desired and observed state, the ledger, leases; controller's own interface over 010
	Drivers   Drivers    // the Driver for an environment id, and the environment's phase (021)
	Tokens    Tokens     // Mint(ctx, sandbox) (token, jti, exp, error); Revoke(ctx, jti) (006)
	Egress    Egress     // Compile; Send(ctx, environment, Map) waits for an acknowledgement; Purge(ctx, environment, principal) (018)
	Secrets   Secrets    // Secret objects by id for Compile, values included, from the store (010)
	Events    Events     // Emit(ctx, Event) (009)
	Scheduler Scheduler  // Place(ctx, desired) (Placement, error); Release(ctx, id) (020)
	Clock     Clock      // Now and a ticker, so the suite runs under a fake clock
	Lease     Lease      // Acquire(ctx, name, ttl) (held bool, error); the memory store's is always held (010)

	ReapInterval     time.Duration // CELLA_REAP_INTERVAL, default 30s
	LostGrace        time.Duration // CELLA_LOST_GRACE, default 10m
	RecoveryAttempts int           // CELLA_RECOVERY_ATTEMPTS, default 5
	TouchInterval    time.Duration // CELLA_TOUCH_INTERVAL, how often one sandbox's activity reaches the driver, default 1m
}
```

Every interface is declared in `controller` and implemented in
`internal/`; the suite implements each with a fake.

### Create

On a `desired` with no observed counterpart and no create in flight,
in this order, each step undone in reverse when a later one fails, so
a failed create leaves no map, no attachment, no live token, and no
running workload:

1. Write desired state; when `Parent` is set, debit the parent's spawn
   budget in the same store transaction ([[022-mesh-and-spawn]]), and
   refuse with `spawn_budget_exhausted` when it is spent. Undo: the
   desired state is marked `Failed` with the reason; the debit is
   credited back.
2. `Scheduler.Place`: now, from a pool entry, or `Queued`
   ([[020-scheduling-and-sets]]). A queued sandbox stops here and
   resumes at step 3 when capacity is granted.
3. `Egress.Compile` over the manifest and its `Secret` objects: mints
   the placeholders and produces the map ([[018-egress-and-secrets]]).
   `Egress.Send` puts the map on the environment's sync stream and
   waits for one gateway's acknowledgment ([[018-egress-and-secrets]]).
   Undo: `Purge`, a purge message on the same stream.
4. Attach every volume, the workspace volume first
   ([[019-volumes]]). Undo: detach in reverse. The mounts of
   `spec.volumes` are bound at step 1, under the lock and before the
   row is written, so a create an attach excludes is refused
   `volume_busy` with nothing written; a sandbox bound to a volume
   still being filled waits here, placed, until the fill settles.
5. `Tokens.Mint`. Undo: `Revoke` the `jti`.
6. Derive the `CreateSpec`: a total function of the resolved manifest,
   the compiled map's placeholders (into `Env`), the gateway address
   and CA, the token, the mesh id, the parent, and the volume ids. The
   derivation has a table test per field of [[003-manifest-contract]]
   and is the one place the manifest's vocabulary meets the driver's.
7. `Driver.Create`, or `Update` with `Adopt` for a pool entry, which is
   built and takes the entry's id as the sandbox's own
   ([[038-environment-pools]]). The
   driver applies the network rule before it starts the workload
   ([[004-runtime-contract]]). Undo: `Delete` the object if it exists.

Every step is idempotent against the driver's stamped identity: a
`Create` that finds `cella.latere.ai/id` already stamped adopts the
object rather than making a second one, so a crash between step 7 and
the observed write is repaired by the next reconcile. `Pending` is
written at step 1 and `Failed` with `CreateFailed` when the undo runs.

The create answers once steps 1 and 2 are written, with the sandbox
`Pending`, and the scheduler loop runs steps 3 onward for every sandbox
that is `Pending` with no `Scheduled` condition `True`: one a create
placed at once, one the loop placed from its queue, and one a process
that stopped left placed. The boundary push and the mint run under the
controller's lock and are written, as `sandbox.status`, before the
driver's create; the driver's create and the first read run with the
lock released, and the result is written onto the row as it stands after
them, so a delete, an apply or a spawn made meanwhile is kept. A create
that adopts a pool entry runs steps 3 onward on the request, because the
fallback of a lost adoption takes a new id, which is possible only before
the caller has read one. A refusal that needs no step past 2, a gateway
none is connected to hold the boundary among them, is refused on the
request with nothing written. See [[072-create-answers-at-once]].

### Update

On a `desired` that differs from the one the control plane holds, the
controller computes the `Change` from the diff of mutable fields and
applies it so that at no instant is the effective boundary wider than
both the old and the new manifest. The boundary is enforced twice, by
the gateway's map and by the driver's rule, and the effective boundary
is their intersection, so any order keeps the property; the order
used is map then driver: `Egress.Compile` and `Send`, then
`Driver.Update` with `Change.Egress`, `Change.Labels`,
`Change.Annotations`, `Change.Lifecycle`, `Change.Tier`,
`Change.Resources`. `Change.Volumes` carries the full desired list and
is sent only while the sandbox is `Stopped` ([[019-volumes]]); an
update that changes volumes on a `Running` sandbox is refused at the
API with `phase_conflict`. A secret's value update re-pushes the map
without a driver call; a secret's delete re-pushes without the entry
and writes the name into `status.secrets.notInjectable`
([[018-egress-and-secrets]]).

### The reaper

One loop on one replica, under `Lease` named `reaper` with a 15 second
TTL where the store provides one ([[010-state]]), one tick per
`ReapInterval`. On each tick, for every environment whose phase is
`Ready` ([[021-data-plane-workers]]), it reads `List` from the driver
and, treating an error as no list rather than an empty one, applies the
rules, first match wins, for every sandbox. Every input is read from
the driver's stamped identity ([[004-runtime-contract]]), so the loop
runs from the substrate alone after a restart without a durable store;
a value of `never` disables its rule.

| Rule | Condition | Action |
|---|---|---|
| expired | `now >= expiresAt` | Delete, reason `Expired` |
| autoDelete | `Stopped` and `now >= stoppedAt + autoDelete` | Delete, reason `AutoDelete` |
| autoStop | `Running` and `now >= lastActivityAt + autoStop` | Stop, reason `AutoStop` |
| lost | `Lost` | when desired state is durable, `Recovering`; otherwise, after `LostGrace`, `Deleting` with reason `Lost` |
| token | a live sandbox whose token has passed two thirds of its lifetime | `Tokens.Mint`, `Driver.Update` with `Change.Token`, `Tokens.Revoke` of the previous `jti`, in one act ([[006-identity]]) |

A `Failed` sandbox is kept as these rules always kept it, so that it
is there for the start that brings it back: `expired` deletes it when
its `ttl` has passed, as it deletes a sandbox in any phase; `autoDelete`
counts from a stop and is not asked of a failed sandbox; and `autoStop`
is asked of a running one alone. A failed sandbox nobody starts is
therefore removed by its `ttl` and by nothing else but a delete.

A sandbox no deadline rule claims, whose workload its driver reports
ended while the record still says `Running` or `Starting`, or says
`Pending` because the create's first read did not find it, is written
as the driver reports it: `Stopped` or `Failed`, with the exit code and
the driver's reason, or `Exited` where the driver names none, and one
`sandbox.stopped` or `sandbox.failed`. The write is what gives back the
owner's slot and the environment's capacity, and it wakes the scheduler
for what waits behind them. The sandbox is read again under the
controller's lock first, and is written only where a reader of it is
told that it ended: one the control plane is starting again for its
memory has not ([[078-self-sizing-sandboxes]]), and a preemption whose
write was lost is left for the scheduler's next pass to finish
([[020-scheduling-and-sets]]). A start of the sandbox afterwards is the
start of any stopped or failed one, and its token is renewed meanwhile
as a stopped sandbox's is.

A pool entry is asked of no rule at all. It carries no owner and no
deadline, so none of them could fire on it, and its lifecycle belongs to the
refill loop that made it ([[020-scheduling-and-sets]],
[[038-environment-pools]]). An entry has no desired row to be compared
against, so the lost rule never sees one either.

For an environment that is not `Ready`, nothing is listed and no rule
runs: its sandboxes hold whatever phase they had, `Lost` included, and
the grace does not count, so a merely unreachable worker never has its
intent deleted. When the environment returns to `Ready`, the next tick
lists it, and every desired sandbox its driver does not hold is
`Lost` and enters the lost rule from that tick.

A sandbox its driver lists and reports `Lost` itself is lost in the
same way: its workspace claim is there and the volume behind it is gone.
It takes the same rule, the same grace and the same recovery.
`sandbox.lost` ends what a meter counts, so in both cases the sandbox is
read again under the controller's lock first, and a read that fails, or
that finds it in any other phase, writes nothing.

A process that is gone does not make its sandbox lost. A main process
that ended with the server that ran it, which the native and the local
driver meet, is reported `Failed` with reason `Lost`: the end is
recorded as any other, the files stay, and a start runs the command
again on them.

Activity: the API's exec, attach, input, and file handlers call
`Controller.Touch(id)`, which coalesces per sandbox and calls
`Driver.Touch` at most once per `TouchInterval`, so a busy terminal
does not write the substrate per keystroke. An exec calls it at its
start and every 30 seconds until the command ends, in both of its POST
forms and over the exec socket: a running command is activity. An
attached terminal is active on its input alone, so one left open and
idle still stops. Stamped only at its start, a command that
ran past the sandbox's `autoStop` had the reaper stop the sandbox under
it (2026-10-13, a ten-minute browser download stopped eight times).

### Recovery

`Recovering` is the controller's: the desired state exists, the
observed does not, and the environment is `Ready`. The controller
recreates the sandbox by the create order from step 3, with the same
id, name, labels, and annotations, a newly minted token with the
previous `jti` revoked, the map re-pushed, and every volume
reattached. The managed workspace and every `Volume` that still exists keep their
files; where the driver could not keep the managed workspace of a lost
object, it is empty again and `WorkspaceReady` says `Recreated`. A volume that no longer exists ends
recovery in `Failed` with `VolumesAttached: False` naming it and
reason `VolumeMissing`. Whatever the driver still holds of a sandbox it
reports `Lost`, the managed workspace included, is deleted before the
create, which would otherwise adopt it as the sandbox already made; a
delete the driver refuses is a failed attempt. Attempts back off from
30 seconds doubling to 8 minutes; after `RecoveryAttempts` the sandbox is `Failed` with
reason `RecoveryExhausted`. Success emits `sandbox.recovered` with
what was kept. Without a durable store, desired state dies with the
process, and a lost sandbox passes through `Deleting` after the grace
with reason `Lost`; the start-up log says the control plane runs
without recovery.

### Cascade

Deleting a sandbox deletes its descendants first, deepest generation
first, then the sandbox, each with reason `Parent` on the descendants
and the request's reason on the root, so no descendant outlives its
parent and no parent is gone while a child still runs. A child is
always on the parent's environment ([[003-manifest-contract]], rule
8). Deleting a set deletes its replicas ([[020-scheduling-and-sets]]).
Every delete detaches the sandbox's volumes; a volume with `retain:
false` and no other attachment is deleted with its last sandbox, and
a volume with `retain: true` is never deleted by the controller
([[019-volumes]]). The map is purged and the token's `jti` revoked at
`Deleting`, before the driver's `Delete` returns.

### Watching

The controller consumes `Watch` from every `Ready` environment's
driver. `added` and `modified` update the observed state and move the
phase as the diagram says; `deleted` completes `Deleting` or, for a
sandbox the controller did not delete, marks it `Lost`; `lost` marks
`Lost`; `relist`, and a closed channel, trigger a `List` and
`Store.Observed.Rebuild` for that environment and then a new `Watch`,
so no transition is missed for longer than one relist.

## Not in this spec

The HTTP handlers that call `Reconcile` and `Touch` ([[008-api]]); the
store behind `Store` ([[010-state]]); the token's shape
([[006-identity]]); placement, pools, queues, preemption, and sets
([[020-scheduling-and-sets]]); the environment's phase
([[021-data-plane-workers]]).

## Acceptance criteria

| Criterion | Test that proves it | State |
|---|---|---|
| Every edge of the diagram is exercised by its named trigger and owner; every phase of [[003-manifest-contract]] is reachable; every non-terminal phase has a `Delete` edge | `TestPhaseMachine`, table-driven from the diagram, and `TestEveryPhaseHasADeleteEdge` | not built |
| Every field of the manifest maps to the `CreateSpec` field the derivation table names, placeholders included | `TestCreateSpecDerivation`, table-driven | not built |
| Each of the seven create steps failing in turn leaves no map, no attachment, no unrevoked `jti`, and no object, and the sandbox `Failed` with `CreateFailed` | `TestCreateOrderFailsClosed`, one case per step, asserting the purge, the detach, and the revocation | not built |
| A `Create` that crashes before the observed write is adopted, not duplicated, on the next reconcile | `TestTheLoopRealizesWhatARestartLeft` | built ([[072-create-answers-at-once]]): the loop's first pass over a placed sandbox a stopped process left takes the driver's object on `ErrAlreadyExists`, projects a new identity into it and revokes the one the first process minted, and creates one where there is none |
| A spawn debits the budget in the same transaction as the desired write; two concurrent spawns against a budget of one yield one child and one `spawn_budget_exhausted` | `TestSpawnDebitIsAtomic` | built ([[040-mesh-and-spawn]]): the debit, the child's row and its record commit together, a refused spawn leaves no object and takes no name, and `status.spawn.used` tracks the ledger |
| A narrowing update and an owner's widening update each keep the effective boundary within both manifests at every instant, observed through fake gateway and driver | `TestUpdateNeverWidensMidChange` | not built |
| `Change.Volumes` is sent only while `Stopped`; a secret update re-pushes; a secret delete re-pushes and writes `notInjectable` | `TestUpdatePaths` | not built |
| A start of a `Failed` sandbox whose runtime holds its workspace runs the workload again on it, whatever reason the runtime gave, and the started sandbox carries nothing of the failure; a start of one the control plane failed itself, or that its runtime no longer holds, is `phase_conflict` naming why, and reaches no runtime | `TestAFailedSandboxStartsAgain`, `TestAFailureTheControlPlaneRecordedIsNotStarted`, `TestAFailedSandboxIsStartedAgainWithItsWorkspace` and `TestAStartOfASandboxThatNeverRanIsRefused` over HTTP, `k8s.TestAFailedSandboxIsStartedOnItsClaim` and `k8s.TestAStartOfAFailedCreateOnTheClusterIsRefused` on a client double, `TestClusterAFailedSandboxIsStartedWithItsWorkspace` on kind | built. On a single-node cluster, for a main process that exited non-zero and for a container killed for memory with no ceiling, the sandbox read `Failed` and stayed so, and a start had it `Running` on the same claim in 1.0 to 1.3 seconds with the file written before the failure read back and the one under `/tmp` gone |
| A main process that ends by itself is recorded by the next pass as its driver reports it, with one record however many passes follow; the owner's slot and the capacity are given back, what waits behind is placed, and the sandbox can be started again. No end is recorded that the control plane is undoing, or that is no longer so when the sandbox is read again | `TestAWorkloadThatEndedIsRecorded`, `TestAWorkloadThatEndedBeforeItsFirstReadIsRecorded`, `TestAnEndDuringACreateIsTheCreatesToRecord`, `TestAStartIsNotEndedByTheEndItBeganFrom`, `TestTheQueueBehindAWorkloadThatEndedMoves`, `TestAnEndTheControlPlaneUndoesIsNotRecorded`, `TestAnEndIsReadAgainBeforeItIsWritten`, `TestAPreemptionWhoseWriteWasLostIsFinished`, `TestAFailedSandboxKeepsAnIdentityItCanStartWith` | built |
| A server that refuses the start of a sandbox whose main process failed, starts it on an empty workspace, or answers the start and runs nothing fails the suite | conformance case `case005StartAfterFailure`, `TestTheStartAfterFailureCaseReadsEveryAnswer` | built |
| A start of a failed sandbox is held to the owner's count ceiling, is one start however the workload then ends, and is refused while the control plane is starting the sandbox at a larger size itself | `TestAStartOfAFailedSandboxIsHeldToTheCountCeiling`, `TestAStartOfAFailedSandboxIsOneStart`, `TestAKillAtOrUnderAMemoryCeilingAndAStart` | built |
| A failed sandbox is deleted by its `ttl` and is asked of neither `autoDelete` nor `autoStop` | `TestReaperRules` | built |
| Each reaper rule fires at its second and not one before under a fake clock; `never` disables it; a sandbox matching two rules gets the first | `TestReaperRules`, one case per rule and one per tie | built for expired, autoDelete and autoStop ([[037-lifecycle-enforcement]]), and end to end over the native driver as `TestReaperEndToEndOverNative`, which reads the `AutoStop` stop and the `AutoDelete` delete from the act record rather than polling for a state that lasts one `autoDelete` ([[068-reaper-end-to-end-observation]]), for lost ([[043-postgres-store]]) and for token ([[045-workload-tokens]]), whose rule is asked only of a sandbox no deadline rule claimed; a pool entry is asked of none of them, with `TestReaperLeavesPoolEntries` driving one that carries a deadline ([[038-environment-pools]]) |
| The reaper does not run on a replica without the lease | `TestReaperNeedsTheLease` | built ([[037-lifecycle-enforcement]]) |
| For an environment that is `Offline`, nothing is listed, no rule runs, and `Lost` does not count the grace; when it returns, lost sandboxes recover | `TestTheReaperHoldsOnAnEnvironmentBelowReady` | built for the first half as `TestTheReaperHoldsOnAnEnvironmentBelowReady`, over a reaper that now passes per environment ([[054-environments-desired-state]]); the `Lost` grace and the recovery on return are not built |
| An errored `List` is not an empty one: the lost rule reports nothing | `TestListErrorIsNotEmpty` | built ([[043-postgres-store]]) |
| A token past two thirds of its life is re-minted, re-projected, and the old `jti` revoked in one act | `TestTokenReprojection` under a fake clock | built ([[045-workload-tokens]]); a token whose expiry is already its sandbox's is not rotated, because a re-mint cannot extend it |
| `Touch` reaches the driver at most once per interval per sandbox | `TestTouchCoalesces` | built ([[037-lifecycle-enforcement]]) |
| A running command holds its sandbox active until it ends, in both exec forms and over the exec socket, and stamps nothing after | `TestARunningCommandHoldsItsSandboxActive`, `TestACommandOverTheExecSocketHoldsItsSandboxActive` | built |
| A `Lost` sandbox with Postgres recovers with the same id, a new token, the old `jti` revoked, and its volumes' files; a managed workspace the driver lost is `Recreated`; a missing volume is `Failed VolumeMissing`; exhausted attempts are `Failed RecoveryExhausted` with the stated backoff | `TestRecoveryRecreates`, `TestRecoveryAdopts`, `TestRecoveryExhausts`, `TestRecoveryMintsAndRevokes`, `TestRecoveryFailsAVolumeMissing` | built for the id, name, labels, annotations and lifecycle, and for the exhausted attempts with their backoff ([[043-postgres-store]]), and for the new token with the previous `jti` revoked ([[045-workload-tokens]]); the workspace and the volumes wait for [[019-volumes]]; the remount of its volumes and `Failed VolumeMissing` on a volume gone, failed or lost by [[084-image-volumes]] as `TestRecoveryFailsAVolumeMissing` |
| Without a durable store a lost sandbox is `Deleting` after the grace with reason `Lost` | `TestLostGraceReaps` | built ([[043-postgres-store]]) |
| A sandbox its driver lists and reports `Lost` is recorded `Lost` once, and is deleted after the grace or recovered as one the driver does not hold; one that is no longer `Lost` when it is read again, or cannot be read, is left alone | `TestASandboxReportedLostIsReapedAfterTheGrace`, `TestASandboxReportedLostIsRecovered`, `TestALostSandboxTheDriverKeepsBacksOff`, `TestASandboxBrieflyReportedLostIsLeftAlone` | built |
| A main process that ended with the server that ran it leaves its sandbox `Failed` with reason `Lost`, recorded once as `sandbox.failed`, with a database and without one; no grace deletes it or makes it again, its files stay, and a start runs the command on them | `TestAMainProcessLostWithItsServerKeepsItsFiles` over the native driver, `TestAMainProcessACrashEndedStartsAgainOnItsFiles` | built |
| Deleting a root deletes descendants deepest first with reason `Parent`, then the root; volumes are detached, `retain: false` volumes with no other attachment deleted, `retain: true` kept; the map is purged and the `jti` revoked | `TestCascade` | built ([[040-mesh-and-spawn]]) for the deepest-first order, the `Parent` reason on every descendant and the tree's removal; the map purge and the `jti` revocation are not asserted on the cascade path, and the volume rules are held on the single delete by `TestRetainAndDelete` ([[084-image-volumes]]) |
| Each `Event` type has its phase effect; `relist` and a closed channel rebuild the environment's observed state and resume | `TestWatchEvents`, `TestWatchResumesAfterRelist` | not built |
| `controller` imports nothing under `internal/` | `TestControllerImports` | not built |
