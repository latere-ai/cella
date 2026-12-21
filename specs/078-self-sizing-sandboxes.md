---
title: "Self-sizing sandboxes: a ceiling in place of a fixed size, a workspace that grows before it fills, memory raised in place or at a move, CPU bounded by the ceiling, and the status and events that record each change"
status: in-progress
track: core
depends_on:
  - specs/003-manifest-contract.md
  - specs/004-runtime-contract.md
  - specs/005-lifecycle-controller.md
  - specs/009-events.md
  - specs/010-state.md
  - specs/.archive/035-podman-driver.md
  - specs/.archive/036-k8s-driver.md
  - specs/.archive/047-admission-client.md
affects: [manifest/v1/, manifest/, autosize/, runtime/, runtime/k8s/, runtime/podman/, controller/, internal/events/, internal/store/, internal/config/, internal/api/, cmd/cellad/, api/openapi.yaml, client/, test/conformance/, deploy/, docs/, CHANGELOG.md]
effort: large
created: 2026-09-30
updated: 2026-10-11
author: changkun
---

# Self-sizing sandboxes

## Overview

A sandbox takes one size at create: `resources.cpu`, `.memory` and
`.disk`, defaulting to 1, 1Gi and 5Gi. A client that cannot know what
its workload will need picks wrong both ways. Asking too much reserves
capacity the workload never uses, which packs nodes loosely and costs
whoever pays for it. Asking too little fails the workload at the worst
time: a full workspace or an out-of-memory kill in the third hour of an
agent's task, with the work that led there lost from memory.

This spec lets a manifest name a ceiling instead. With `resources.max`
set, the sandbox starts at `resources` and is sized inside the ceiling
by what the workload uses: the workspace claim grows before it fills,
memory grows when the working set nears its limit or the kernel kills a
process for memory, and CPU runs up to the ceiling whenever the node has
it idle. The workspace is a claim that outlives the workload's process
and its Pod, so the one growth that needs a restart, moving to a node
with room, keeps every file.

## Current state

`resources` is fixed after create unless the driver declares `Resize`,
and no driver does: the Kubernetes driver declares `Files`, `Pool`,
`Mesh`, `Attach`, `Dial`, and the display and egress capabilities. It
sets each limit from `resources` and each request as a fraction of the
limit (`CPURequestRatio`, `MemoryRequestRatio`), and claims the
workspace at `resources.disk` from its configured storage class.
Nothing reads how full the workspace is, and nothing reads how much
memory the workload uses.

What running out of memory does today depends on what the kernel kills.
The Pod's restart policy is `Never`, so a kill that ends the workload
container ends the sandbox: it is `Failed` with reason `OOMKilled`, and
a start of a failed sandbox is refused. On a node whose kubelet kills
the whole container cgroup together, which is its default on cgroup v2,
any process over the limit ends the sandbox this way. On a node that
kills one process (cgroup v1, or a kubelet set to `singleProcessOOMKill`),
a child over the limit dies alone: the container keeps running, the
client's command exits 137, and a retry meets the same limit.

Kubernetes resizes a running container's CPU and memory in place
through the Pod's `resize` subresource, on by default since 1.33, and
expands a bound claim online when its storage class sets
`allowVolumeExpansion`. Podman updates a running container's memory
limit in place.

Built: CPU and memory on the Kubernetes driver, end to end. The manifest
fields with their refusals, `capabilities.autosize`, the driver's half
(`Resources.CPULimit`, `Change.Resources`, `State.Resources` and
`State.Resize`, `MemoryReader`), the `autosize` package with every figure
of the table below, the controller's reading loop under the `autosize`
lease with the three memory signals, the raise in place and the move,
`status.resources`, `.usage` and `.moves`, the `MemoryAtCeiling` and
`MemoryUnplaced` conditions, the start at the size held where no larger
one could be placed, the two events, `CELLA_AUTOSIZE_INTERVAL`, the two optional
rules of the base Role, and the conformance case. The cluster tests ran
against a single-node kind cluster on Kubernetes 1.37 with a
metrics-server.

Open: the workspace's growth, so `max.disk` is refused everywhere
because no driver declares `autosize.disk`; the Podman driver, which
declares none of the three flags; and `Resize`, with the questions under
Not in this spec.

## Design

### The fields

| Field | Type | Default | Mutable | Rule |
|---|---|---|---|---|
| `resources.cpu`, `.memory`, `.disk` | quantity | `Defaults` | `.cpu` and `.memory` with `Resize`, which no driver declares yet; `.disk` no | unchanged: the size the sandbox starts at, and with `max` its floor |
| `resources.max.cpu`, `.memory`, `.disk` (added) | quantity | absent: fixed at `resources` | yes, with `Autosize` | each at least its `resources` value (`invalid_field`), at most the environment's `Ceilings` (`ceiling_exceeded`); a resource with no `max` stays fixed |

```yaml
resources:
  cpu: 500m
  memory: 1Gi
  disk: 5Gi
  max:
    cpu: "2"
    memory: 6Gi
    disk: 50Gi
```

Every refusal names the one field, `spec.resources.max.cpu`,
`.memory` or `.disk`. A manifest with no `max` resolves, renders and
runs exactly as it did before this spec, on every driver.

An admission step ([[047-admission-client]]) may set or narrow `max`
the way it narrows any field: a hosted platform gives each workload the
ceiling the person's plan allows, and the client names no size at all.
What the step returns passes the rules above after it, so a ceiling it
adds is held to `resources`, to `Ceilings` and to the capability. The
step reads the capability from the environment its request carries.

On an update, raising `max` takes effect at the next reading. Lowering
`max.memory` or `max.disk` below the size the sandbox has now, or
removing it while the sandbox is above `resources`, refuses the update
as `ceiling_exceeded`, since a claim cannot shrink and a running
process's memory cannot be taken back. `max.cpu` moves freely down to
`resources.cpu`: CPU is compressible, and the limit follows the field.

A spawned child's ceiling is held to its parent's by the boundary check
of [[003-manifest-contract]]: each `max` is at most the parent's `max`
for that resource, or the parent's `resources` value where the parent
has none. An environment's pool is a fixed shape: `spec.pool.resources`
takes no `max` (`invalid_field`), and a manifest with `max` matches no
pool entry and is created on the slow path.

`status.resources` (added) is the size the sandbox has now, `{cpu,
memory, disk}`: the CPU limit, the memory limit and the workspace
claim, in quantity syntax. `status.usage` (added) is the last reading,
`{memory, readAt}`, the working set in bytes and when it was sampled;
`disk` joins it with the workspace's growth. `status.moves` (added)
counts the moves below. All three are absent without `resources.max`.
`spec.resources` stays what the client asked for; only status changes.
The reading is held by the control plane and written with the
sandbox's next status write, so a reading costs no write of its own.

Against an environment's declared capacity
([[020-scheduling-and-sets]]) a sandbox counts at the CPU it is
guaranteed, `resources.cpu`, and at the memory it holds now. Growth is
bounded by `max` and is not refused for capacity.

### An installation default for memory

A client that cannot know what a workload needs often names no size at
all, and each such sandbox then reserves the driver's fixed default
whether it uses it or not. An operator can give those sandboxes a small
start and a ceiling instead, so they size themselves.

| Variable | Default | Rule |
|---|---|---|
| `CELLA_DEFAULT_MEMORY` | unset | the memory a sandbox starts at; a quantity above zero |
| `CELLA_DEFAULT_MAX_MEMORY` | unset | the memory it may grow to; a quantity at least the start |

The two are set together or not at all, and a value that does not parse,
is not above zero, or leaves the ceiling below the start is a start-up
problem listed with the others. Unset, nothing changes.

Resolve applies them to a sandbox that names neither `resources.memory`
nor `resources.max.memory`, before the server's `Ceilings` are read, so the
ceiling refuses a default above it at the field the default filled.

- A sandbox that names a memory keeps exactly that size, with or without
  a ceiling of its own.
- A sandbox that names only `max.memory` starts at the default start, or
  at its ceiling where that is lower.
- An environment whose driver does not size memory is left alone and gets
  the fixed default. The ceiling would be refused there as unsupported, and
  a small start with no room to grow would strand the workload.
- An update is not defaulted again. A body that leaves memory out keeps the
  start and ceiling the sandbox holds when it has a ceiling, so a change
  of the operator's defaults reaches only sandboxes created after it.
- A child that names no memory is held to its parent's bound, so the
  installation's ceiling never makes a spawn exceed its parent.

### The capability

`autosize` is a member of the driver's capabilities, an object of three
flags, one per resource:

```json
{"autosize": {"cpu": true, "memory": true, "disk": false}}
```

It is `Capabilities.Autosize` in `manifest/v1` and so
`status.capabilities.autosize` of an environment. A manifest whose
`max` names a resource whose flag is false is `capability_unsupported`
at that field's path.

| Driver | `cpu` | `memory` | `disk` |
|---|---|---|---|
| Kubernetes | always | when the API server serves the `pods/resize` subresource and the metrics API, and the driver's service account may patch the first and read the second | when the workspace's storage class sets `allowVolumeExpansion` |
| Podman | always | always, through a container update | never: a local volume takes no size |
| others | never | never | never |

The Kubernetes driver checks each condition at `Preflight`, through
discovery and an access review, and declares only what holds. The two
accesses are not required: a service account without them starts as
before and declares no memory autosize. What `Preflight` found missing is
looked for again every minute (`DefaultSizingRecheck`) for as long as the
server runs, because the metrics API is served by a Pod that moves with
its node and is often absent for a minute while cellad starts. A look
only raises a declaration, never lowers one, and the environment takes
the new capabilities on its next observation. The `remote` driver declares
none of the three, because no frame of the worker stream carries a
reading or a size.

### The driver's half

The policy below is the controller's, decided once for every driver. A
driver supplies the mechanisms ([[004-runtime-contract]]):

| Addition | Meaning |
|---|---|
| `Resources.CPULimit` | the most CPU the sandbox may use; empty is `Resources.CPU` |
| `Change.Resources` | the sizes the sandbox is to hold: applied in place where the substrate changes a running sandbox, recorded for the next start otherwise; a disk change is `ErrUnsupported`; a driver that changes no size refuses the field |
| `State.Resources` | the sizes the sandbox holds now, as the substrate reports them |
| `State.Resize` | a size asked for and not held: the sizes, a reason (`InProgress`, `Deferred`, `Infeasible`, or `Restart` where only a restart applies it) and the substrate's message |
| `MemoryReader` | `MemoryUsage(ctx, id)`, the workload's working set and its sample time; `MemoryKills(ctx, id)`, how many processes of the workload the kernel has killed for memory, with the identity of the workload instance the count belongs to |

The Kubernetes driver keeps the sizes in the record on the workspace
claim, the one a start renders the Pod from, so a start takes the last
size with no store behind it.

### CPU

CPU is compressible: a workload short of it slows and never fails. So
CPU takes no steps. A sandbox with `max.cpu` runs with its limit at
`max.cpu` and its request at `resources.cpu` times the request ratio.
The workload is guaranteed its request and bursts to the ceiling when
the node has CPU idle. `status.resources.cpu` is the limit. An update
of `max.cpu` reaches a running sandbox in place where the cluster
serves `pods/resize`, and at its next start otherwise.

### Disk

The controller reads the workspace's used and total bytes every
`CELLA_AUTOSIZE_INTERVAL` while the sandbox runs, by `statfs` on the
workspace path through the driver's exec path, the one a client's
command takes. It never reads the workspace's contents.

| Reading | Action |
|---|---|
| used at or above `autosize.DiskGrowAt` of the claim, and the claim below `max.disk` | expand the claim to the lesser of `max.disk` and the claim plus the greater of half the claim and `autosize.DiskStepMin`; the filesystem grows online, and `status.resources.disk` is the claim's new capacity once the storage reports it |
| used at or above `autosize.CeilingWarnAt` of `max.disk`, with the claim at `max.disk` | emit `sandbox.at_ceiling` once for this crossing |

A claim never shrinks. An expansion the storage refuses leaves the
claim at its size, sets the condition `WorkspaceResized` `False` with
the storage's reason, and is retried at the next reading. The
additional volumes of `volumes[]` keep their own `Volume.spec.size`
([[019-volumes]]).

### Memory

The controller reads every running sandbox that has `max.memory` once
per `CELLA_AUTOSIZE_INTERVAL`, under the `autosize` lease so one
replica reads. Three signals say the workload needs more:

| Signal | Meaning | Source |
|---|---|---|
| the working set at or above `autosize.MemoryGrowAt` of the limit at `autosize.MemoryGrowReadings` readings in a row | the workload is about to run out | the metrics API's sample for the workload container; a sample read twice is one reading |
| the driver reports the workload ended `Failed` with reason `OOMKilled` | it ran out, and the kill took the container | the driver's own read of the sandbox; what a reader of the sandbox is given for it is `Starting`, below |
| the count of processes the kernel killed for memory rose since the last reading | a child ran out and the container lives on | the `oom_kill` and `oom_group_kill` counters of the workload's cgroup |

The third signal is the common one for a shell that runs a package
install or a browser where the node kills one process at a time: the
child dies, the shell that started it survives, the container never
terminates, and a burst that ends in a kill within seconds shows as no
two readings near the limit. The count is read inside the sandbox
through the driver's exec path, as the sandbox's own user, from
`memory.events` of cgroup v2 or `memory.oom_control` of cgroup v1,
which are the kernel's files and none of the workload's. On Kubernetes
no other source carries it within the driver's namespace: the metrics
API serves usage alone, the Pod's status says nothing of a kill the
container survived, and the kubelet's own counter is served from a
node endpoint that needs access across the cluster. The count belongs
to one workload instance. The first reading of an instance, after a
start, a move or a change of the replica that reads, is the baseline
and raises nothing by itself, and one reading that finds the count
higher raises memory by one step however many kills it counted.

The interval is too slow for a client that retries a killed command
at once, and reading the count more often would cost one command in
every sandbox every few seconds, each a stream through the API server
and a process in the container. The end of the client's own command is
the moment that matters and costs nothing when no command fails. So a
command that ends with exit code 137, the code of a process a signal
ended, or whose stream breaks, has the sandbox's state and its kill
count read before its exit is reported, and a raise that reading
decides is asked of the driver before the client reads the exit. A
command that ends with any other non-zero code asks the loop for the
same reading and its exit does not wait: a parent that reports its
killed child in its own way is caught a moment later. A command that
exits zero costs nothing, and neither does one in a sandbox with no
memory ceiling. A sandbox that has just started is read the same way,
so its baseline is taken before its first interval ends. A kill no
command reports, a child of a command that goes on, or one in a
terminal session, is found at the next interval.

Measured on a single-node cluster, from the start of a command that
allocates past the limit: where the node kills one process, over two
runs, the command ended after 0.3 to 0.4 seconds with the raise already
asked for, and the new limit was applied and recorded at 1.3 to 1.4
seconds; where the node kills the whole container, over thirteen runs,
the command ended after 0.3 to 0.5 seconds and the sandbox was running
again at the larger size at 3.3 to 5.5 seconds in twelve of them and at
28.8 seconds in one, whose cause was not found and in which every read
of the sandbox meanwhile answered `Running` or `Starting`.

On any signal, with the limit below `max.memory`, the next size is the
greater of the limit times `autosize.MemoryStepFactor` and the limit
plus `autosize.MemoryStepMin`, rounded up to `autosize.MemoryQuantum`,
and then held to `max.memory`. From 256Mi under a ceiling of 1Gi that
is 768Mi and then 1Gi. The request follows as the limit times the
request ratio.

1. **In place.** The driver records the size and patches the Pod's
   `resize` subresource. Memory's resize policy is `NotRequired`, the
   default, so the process keeps running. Where the node has the room,
   the kubelet applies it and the sandbox is resized with nothing lost.
   The controller waits a few seconds for the kubelet's verdict, so a
   raise that lands is recorded at once; one still being applied is
   read again at the next interval.
2. **By a move.** Where the kubelet reports the resize deferred or
   infeasible, or the cluster refuses the patch, the node lacks the
   room. The controller moves the sandbox: it stops it and starts it
   again at the new size, so the driver deletes the Pod and creates it
   from the recorded size, the scheduler places it on a node with room,
   and a cluster autoscaler adds a node when none has it. The workspace
   claim moves with it where its storage attaches on another node, so
   the files are all there; the processes start again. A move waits
   for a moment with no exec, attach, dial or archive transfer open, so
   no client's command is cut. After an `OOMKilled` the processes have
   already died and the move goes at once. A move is a restart, recorded
   as `moved: true` on its event, and `status.moves` counts it.

A move runs beside the loop, one sandbox at a time each, with the
controller's lock released as a create's driver call is: a start, a
stop and the deadline rules leave a moving sandbox alone, and a delete
is taken at any time, with what the move made removed when it ends. A
move whose Pod is not ready within the driver's ready timeout is
undone: the sandbox is put back at its previous size and started
there, and its memory is not raised again for `autosize.MoveBackoff`.

#### What a reader sees

A client that finds a sandbox `Failed` replaces it, because a failed
sandbox is one nothing will start again, and replacing it discards the
workspace. A sandbox the control plane is starting again at a larger
size must therefore never read as `Failed`, nor as `Stopped`, which a
client answers with a start of its own. It reads `Starting` with reason
`MemoryRaised` ([[005-lifecycle-controller]]), a phase that already
means on its way up, from the kill or from the stop of a move until it
runs again:

| Case | What the driver reports | What every reader is given |
|---|---|---|
| a raise in place | `Running` throughout | `Running` throughout |
| a kill that took the container, with room under `max.memory` | `Failed` `OOMKilled`, then no workload while the ended one is removed, then `Pending` or `Starting`, then `Running` | `Running`, `Starting` `MemoryRaised`, `Running` |
| a move for a raise the node cannot hold | `Running`, `Stopping`, no workload, `Pending` or `Starting`, `Running` | `Running`, `Starting` `MemoryRaised`, `Running` |
| a kill inside `autosize.MoveBackoff`, after a move that found no room | `Failed` `OOMKilled`, then no workload, then `Pending` or `Starting`, then `Running` at the size it held | `Running`, `Starting` `MemoryNotRaised`, `Running` |
| a kill after `autosize.SameSizeRestarts` such starts in a row | `Failed` `OOMKilled` | `Failed` `OOMKilled` |
| a kill at the ceiling, or with no ceiling | `Failed` `OOMKilled` | `Failed` `OOMKilled` |

What guarantees it is where the phase is made. A sandbox's phase is not
stored and served: every API answer, a read of one sandbox and each row
of a list, is the stored object with the driver's state read over it at
that moment, in one function, `present`. That function gives `Starting`,
with the reason that says at which size the sandbox is being started,
in place of what the driver reports in three cases and no other:

1. The driver reports `Failed` with `OOMKilled`, the manifest names a
   memory ceiling above the size the sandbox holds, and the driver
   sizes memory. What becomes of such a sandbox is one decision,
   `fate`, made by the loop that acts and by every read that presents
   the sandbox with the same call, so a sandbox reads as starting
   exactly when the loop is going to start it and as `Failed` exactly
   when nothing will. Outside `autosize.MoveBackoff` it is started at
   the next size and reads `Starting` `MemoryRaised`. Inside it, after
   a move that found no room, it is started at the size it holds and
   reads `Starting` `MemoryNotRaised`, unless it has been started so
   `autosize.SameSizeRestarts` times in a row or the stored
   `MemoryUnplaced` condition says the control plane gave up, where it
   reads `Failed`. The decision is computed from the read: it holds in
   the instants before the loop has read the sandbox, and a read that
   finds the kill first asks the loop for its reading at once.
2. A start by the control plane is in flight, a move or a start at the
   size the sandbox holds, and the driver does not report the sandbox
   `Running`. The mark is set, and `Starting` with its reason written
   to the store, before the workload is touched, and cleared after what
   the start left is written, so the removal of the old workload, the
   time the driver holds none and the start of the new one are all
   inside it.
3. The stored status says `Starting` with `MemoryRaised` or
   `MemoryNotRaised`, which only such a start writes and every end of
   one replaces, the driver reports the workload `Stopping` or holds
   none, and the sandbox is not inside `autosize.MoveBackoff`: a
   control plane stopped, or handed its lease on, in the middle of the
   start. The first reading that finds no workload finishes it, counted
   as a move only where it was one. Where the move was cut after its start,
   the driver's own `Pending`, `Starting` and `Running` are what a
   reader is given, and the first reading that finds the sandbox
   `Running` counts the move and writes what the driver reports, so the
   stored status does not go on saying a move is in flight.

Nothing else turns a driver's state into a status. The reaper records
that a workload ended through `present` too, so it writes no end of a
sandbox on its way back ([[005-lifecycle-controller]]). The create's own
first read is written through `present`, so a workload killed before it
was first read writes no `sandbox.failed`; and the sizing code that
writes a move's outcome writes `Running`, or after a move that was undone what the driver then
reports, which is the sandbox running at its previous size.
Where the workload was killed again before the move's last read, it
writes what `fate` then says: `Starting` `MemoryRaised` after a move
that held, with room under the ceiling still, since the loop moves
that sandbox again; `Starting` `MemoryNotRaised` after a move that was
undone, since the loop starts it at the size it holds; and `Starting`
with no reason where nothing starts it again, at the ceiling or after an
undone move that could not start it, which the reaper's next pass writes
as the end it is, with its `sandbox.failed` or `sandbox.stopped`. The stored status matters because a read
that cannot reach the driver answers with it. No `sandbox.failed`,
`sandbox.stopped` or `sandbox.started` is recorded for a restart for
size. A start, a stop
and a command on a sandbox that reads `Starting` are `phase_conflict`.

The driver's own `State` still says `Failed` `OOMKilled`: it is the
signal the restart acts on, and no reader is given a driver's state but
through the controller. The decision that a sandbox is being started
again is the controller's, since it rests on the manifest's ceiling,
which a driver does not hold, and stating it there holds it for every
driver that comes to size memory.

A kill inside `autosize.MoveBackoff`, after a move that found no room,
does not leave the sandbox down until the backoff ends. On a small
cluster no room for the next size is the usual case and not the rare
one, and a client whose every command fails for the whole backoff is
no better served than one that reads `Failed`. The control plane starts
the sandbox again at once at the size it holds, itself, with no act of
a client: the start a stop and a start make, from the specification
the driver recorded, on the same workspace. A reader sees `Running`,
`Starting` with reason `MemoryNotRaised`, and `Running`. The reason is
its own because the memory is not raised, and `MemoryRaised` would say
it was. Nothing is recorded as a move, a change of size, a failure, a
stop or a start. The raise is asked for again after the backoff, by
the usual signals: a kill past it is answered by a move, and a working
set past the grow line by a raise in place.

Two figures bound it, so a workload that is killed at every start is
not started again without end. Two such starts of one
sandbox are at least `autosize.SameSizeRestartBackoff` apart: a kill
that comes sooner reads `Starting` `MemoryNotRaised` until the backoff
has passed, and the first reading after it makes the start. And the
start is made `autosize.SameSizeRestarts` times in a row: the kill
after the last of them leaves the sandbox `Failed` with `OOMKilled`,
which is a client's to decide, by a start that runs it again at that
size or by a delete ([[005-lifecycle-controller]]). The count begins
again with every move that finds no room, with a raise that is given,
with a client's start, and with an update of the amount or the
ceiling. A start the driver cannot make is counted like one whose
workload is killed.

A sandbox given up on stays `Failed` until a client acts, past the end
of the backoff and across a restart of the control plane: what says so
is the stored condition below, with reason `RestartsExhausted`, and
`fate` reads it before anything else. The count and the two backoffs
are the process's own and are not stored. A control plane that
restarts therefore asks for the raise at the next kill, and counts its
starts at the same size from none, which costs at most
`autosize.SameSizeRestarts` more starts and one more move.

What a client sees of a raise that found no room is the condition
`MemoryUnplaced`, the controller's, stored with the sandbox:

| Status | Reason | When | Message |
|---|---|---|---|
| `True` | `NoRoom` | a move to a larger size was undone because no node took it | the size that found no room and the size the sandbox keeps |
| `True` | `RestartsExhausted` | the sandbox was started at the size it holds `autosize.SameSizeRestarts` times in a row and killed again | the same two sizes, and that a start runs it again |
| `False` | `MemoryRaised` | a later raise was given, in place or by a move | that the sandbox was given the memory it needed |

It is absent on a sandbox no raise ever failed for, and removed with
the ceiling. A client's start, or an update of the amount or the
ceiling, takes `RestartsExhausted` back to `NoRoom`. It is a condition
and not an event because it is a state a client reads when it meets
the sandbox, not an instant it must have been listening for, and
because it adds no type to the feed of [[009-events]]:
`sandbox.at_ceiling` does not fit, since the sandbox is not at its
ceiling. A start at the size held is not a move and
`status.moves` does not count it.

A move that was undone twice over, no room at the larger size and a
start at the previous one that also failed, leaves the sandbox
`Stopped`, which a client's start brings back with its workspace; so
does a start at the size held that left the driver with no workload.

After a whole-container kill every process of the sandbox is gone, not
only the command that was killed, and so is every file outside the
workspace; the workspace is kept. On a single-node cluster whose node
kills the whole container, a reader of the sandbox every 10
milliseconds across the kill and the restart was given `Running` and
`Starting` `MemoryRaised` and nothing else, a process left in the
background and a file under `/tmp` were gone afterward, and the file in
the workspace was there. A sandbox killed at its ceiling is `Failed`,
and either of two acts of a client brings it back with its workspace
([[005-lifecycle-controller]]): a start, which runs it again at the
size it holds, and an update that raises `max.memory`, which gives it
room, so that it reads `Starting` `MemoryRaised` from that update on
and is started at the next size. A start of a sandbox that reads
`Starting` `MemoryRaised` is `phase_conflict`: that start is the
control plane's and is being made.

Memory never shrinks while the sandbox runs. A start after a stop
takes the last size, so a workload that needed 4Gi yesterday starts at
4Gi today rather than being killed again on its way there; recovery of
a lost sandbox takes `status.resources` the same way. An update of
`spec.resources.memory` sets the size explicitly and resets that
memory.

With the limit at `max.memory`, a working set at or above
`autosize.CeilingWarnAt` of it, or a kill for memory, sets the
condition `MemoryAtCeiling` `True` and emits `sandbox.at_ceiling` once
for the crossing; the condition returns to `False` when a reading
falls below the line, and the next crossing emits again. The condition
is stored, so a restart of the control plane does not repeat the
event. A sandbox killed for memory at its ceiling is `Failed` with
`OOMKilled`, as it is without `max`, and the control plane neither
moves nor resizes it: a client starts it at the size it holds, or
raises the ceiling. Such an update is the sandbox's start: where the
record says `Failed` it is held to the owner's count as a start is,
refused with `quota_exceeded` and nothing changed where the owner has no
slot left, and it records `sandbox.started`.

### Events

| Type | When | Data |
|---|---|---|
| `sandbox.resized` (added) | a size change applied | `{resource, from, to, reason, moved}`: `resource` is `disk` or `memory`; `from` and `to` are quantities as `status.resources` writes them; `reason` is `usage`, `oom` or `update`; `moved` is true when the change took a move |
| `sandbox.at_ceiling` (added) | usage passed `autosize.CeilingWarnAt` of `max`, or a process was killed for memory, with no room left to grow | `{resource, used, max}`: `used` in bytes as `status.usage` reports it, `max` the ceiling as the manifest wrote it |

`reason` is `oom` after either kill signal, so a client whose command
exited 137 reads on the sandbox's feed that it was killed for memory
and that the sandbox has been given more. A change of `max.cpu` is an
update and is recorded as `sandbox.updated`.

A meter that charges for a sandbox's size reads `sandbox.resized` and
`status.resources`, the size held and for how long. What a size costs
is the operator's to set.

### Limits and constants

| Name | Value | Meaning |
|---|---|---|
| `CELLA_AUTOSIZE_INTERVAL` | `1m` | how often a running sandbox's usage is read; between `1s` and `1h` |
| `autosize.DiskGrowAt` | 0.80 | the fraction of the claim used that expands it |
| `autosize.DiskStepMin` | 5Gi | the smallest expansion |
| `autosize.MemoryGrowAt` | 0.85 | the fraction of the limit that raises memory |
| `autosize.MemoryGrowReadings` | 2 | how many readings in a row at that fraction raise it |
| `autosize.MemoryStepFactor` | 1.5 | the growth factor of a memory step |
| `autosize.MemoryStepMin` | 512Mi | the smallest memory step |
| `autosize.MemoryQuantum` | 256Mi | a memory size is a multiple of this, or the ceiling |
| `autosize.CeilingWarnAt` | 0.95 | the fraction of `max` that emits `sandbox.at_ceiling` |
| `autosize.MoveBackoff` | `10m` | how long memory is left alone after a move that found no room |
| `autosize.SameSizeRestarts` | 3 | how many times in a row a sandbox killed for memory inside `MoveBackoff` is started again at the size it holds, before the next kill leaves it `Failed` |
| `autosize.SameSizeRestartBackoff` | `15s` | the least time between two such starts of one sandbox |

Every check, schema and message that names one of these reads the
constant.

### Security

A workload can drive its own sandbox to the ceiling by filling the disk
or allocating memory: that is what the ceiling is for, and the
ceiling, not the workload, decides the most it can hold. The usage
readings run through the same exec path, as the same user, as a
client's command, and read the kernel's own files and no file of the
workload's. They stamp no activity, so a reading never holds an idle
sandbox open. A move keeps the sandbox's identity, secrets, egress
boundary and mesh membership, since it is the same object with a new
Pod.

## Not in this spec

What a size costs and who pays: a hosted platform's metering reads the
events and status above. Choosing a ceiling from a person's plan or
wallet: the platform's admission step. Growing the additional volumes
of `volumes[]`. Shrinking a workspace, which Kubernetes claims do not
support. CPU steps, which a compressible resource does not need.

Declaring `Resize`. The mechanism an explicit update of
`spec.resources` needs is this spec's `Change.Resources`, and the
controller applies such an update through it where a driver declares
the capability. No driver declares it yet, because three questions are
open: whether an update that raises a size is held to the environment's
declared capacity, and with which refusal; what becomes of an explicit
update the node defers, a wait or a move; and how a lowered memory
reaches a running sandbox, which the cluster takes in place from 1.34
only.

Marking the killed command itself. The exit record of an exec is its
exit code in three wire forms ([[008-api]]), and none carries a cause.
The cause is on the feed, as `sandbox.resized` with `reason: oom`.

## Acceptance criteria

| Criterion | Test that proves it | State |
|---|---|---|
| `max` below `resources`, above a ceiling, or on a resource the driver does not autosize is refused with the field's path; lowering `max` below the current size is refused | `TestResolveAutosizeFields`, `TestCeilingOnUpdate` | built, with the floor read after defaulting as `TestACeilingIsHeldToTheDefaultedAmount`, a child's ceiling inside its parent's as `TestAChildsCeilingIsInsideItsParents`, the pool's refusal as `TestAPoolTakesNoCeiling`, the native environment's as `TestNativeRefusesACeiling`, and over HTTP against any server as conformance case `case078Ceiling` |
| A manifest with no `max` resolves and renders as before, and its status carries none of the three members | `TestNoCeilingResolvesAsBefore`, `TestCPUAtTheCeiling`, `TestASandboxWithACeilingRunsAtItAndReportsItsSize` | built: the golden corpus of the manifests without a ceiling is unchanged |
| A `max` an admission step adds is validated and kept | `TestAdmissionSetsTheCeiling`, `TestAdmissionMayAddACeiling` | built, through the admission client and the whole of `Resolve`, with an endpoint that ignores the capability refused as `TestAnEndpointThatIgnoresTheCapabilityIsRefused` |
| A sandbox with `max.cpu` runs with its CPU limit at the ceiling and its request at `resources.cpu` times the ratio | `k8s.TestCPUAtTheCeiling` | built, and on a cluster as the first assertion of `TestClusterMemoryGrowsInPlace`; an update of `max.cpu` reaches the driver as `TestAnUpdateOfTheCPUCeilingReachesTheDriver` |
| A workspace filled past `DiskGrowAt` is expanded by the step, never past `max.disk`, the files intact, and `status.resources.disk` reports the new capacity | `k8s.TestWorkspaceGrowsBeforeItFills` on kind with an expandable CSI class | not built |
| An expansion the storage refuses sets `WorkspaceResized` false and is retried | `TestRefusedExpansionRetries` | not built |
| A working set past `MemoryGrowAt` at two readings raises memory in place, the process still running | `k8s.TestMemoryGrowsInPlace`, `TestClusterMemoryGrowsInPlace` on kind, `TestMemoryIsRaisedAfterReadingsInARow` | built: over the client double, and against a real kubelet on a kind cluster, where a process holding 112Mi of 128Mi was raised to 768Mi in place with the same Pod, no container restart, the process still running and the container's cgroup at the new limit |
| A resize the node cannot hold moves the sandbox once no session is open, keeps the workspace, and records `moved: true` | `k8s.TestDeferredResizeMoves`, `TestADeferredRaiseMovesOnceNoSessionIsOpen`, `TestEverySessionKindHoldsAMove` | built over the client double, with the kubelet's deferred and infeasible verdicts written by the test. Not run against a real kubelet: on one node a resize the node defers is a Pod the scheduler cannot place either, and a move across nodes needs storage that attaches on a second node, which the kind cluster's node-bound storage class is not |
| A sandbox being started again at a larger size reads `Starting` with reason `MemoryRaised` from the kill, or from a move's stop, until it runs again, and never `Failed`, `Stopped` or not found, to readers that read it continuously; at its ceiling or with no ceiling it reads `Failed` | `TestReadersNeverSeeAKilledSandboxFail`, `TestReadersNeverSeeAMoveStop`, `TestAKilledSandboxWithRoomReadsStarting`, `k8s.TestAKilledSandboxNeverReadsFailed`, `k8s.TestAMovedSandboxNeverReadsStopped`, `TestAKilledSandboxUnderACeilingNeverAnswersFailed` over HTTP, `TestClusterAKilledSandboxNeverReadsFailed` on kind | built: at the controller with the windows held open while readers cross them, over the Kubernetes driver and a client double, through the API's read and list, and on a cluster whose node kills the whole container; each of the first six fails with the presentation removed |
| No failed record is written for a workload killed before its first read, nor a failed status for one killed again as a move starts it; a move cut short by a restart of the control plane is finished; a move that was undone reads what the driver reports | `TestAKillBeforeTheFirstReadIsNoFailedRecord`, `TestAWorkloadKilledAgainAsAMoveStartsItIsRecordedAsStarting`, `TestAMoveCutShortIsFinished`, `TestAMoveThatWasUndoneReadsWhatTheDriverReports` | built |
| A kill inside the backoff of a move that found no room is answered within one reading by a start at the size the sandbox holds: readers see `Running`, `Starting` `MemoryNotRaised`, `Running` and never `Failed`; nothing is recorded as a move, a failure, a stop or a start; and the raise is asked for again past the backoff | `TestAMoveThatWasUndoneReadsWhatTheDriverReports`, `TestAMoveThatFindsNoRoomIsUndone`, `k8s.TestAKillWithNoRoomForMoreIsStartedAgainAtItsSize`, `TestClusterAKillWithNoRoomForMoreIsStartedAgainAtItsSize` on kind | built: at the controller, over the Kubernetes driver and a client double whose cluster leaves a Pod above 512Mi unscheduled, and on a single-node cluster filled until 128Mi fits and 768Mi does not. There the move was undone 25 seconds after the first kill, 20 of them the wait for a Pod nobody scheduled; the second kill had the sandbox running again at 128Mi in 3.5 seconds; a reader every 10 milliseconds saw `Running`, `Starting` `MemoryRaised` and `Starting` `MemoryNotRaised` and nothing else; and the file in the workspace was there after five kills |
| Starts at the size held are `SameSizeRestartBackoff` apart and made `SameSizeRestarts` times in a row; the kill after the last leaves the sandbox `Failed` `OOMKilled` with `MemoryUnplaced` `RestartsExhausted`, past the backoff and in a control plane that remembers nothing, until a client's start, which is taken and begins the count again; a start the driver cannot make is counted, and one cut short by a restart of the control plane is finished as no move | `TestAWorkloadKilledAtEveryStartIsLeftFailed`, `TestAStartAtTheSameSizeWaitsOutItsBackoff`, `TestAStartAtTheSameSizeThatFails`, `TestAStartAtTheSameSizeCutShortIsFinished`, `k8s.TestAKillWithNoRoomForMoreIsStartedAgainAtItsSize`, `TestClusterAKillWithNoRoomForMoreIsStartedAgainAtItsSize` on kind | built |
| A move that finds no room leaves `MemoryUnplaced` `True` `NoRoom` naming the size asked, and a raise that is given sets it `False` | `TestAMoveThatWasUndoneReadsWhatTheDriverReports`, `k8s.TestAKillWithNoRoomForMoreIsStartedAgainAtItsSize` | built |
| A sandbox killed at its ceiling is brought back with its workspace by a start, at the size it holds, and by raising `max.memory`, at the next size; a start of one the control plane is starting at a larger size is `phase_conflict` | `TestAKillAtOrUnderAMemoryCeilingAndAStart`, `TestRaisingTheCeilingStartsAKilledSandboxAgain`, `TestAKilledSandboxUnderACeilingNeverAnswersFailed` | built |
| After an `OOMKilled`, the sandbox moves at once to the larger size | `k8s.TestOOMKillGrowsMemory`, `TestClusterOOMKillGrowsMemory` on kind, `TestAKillThatTookTheContainerMovesAtOnce` | built: over the client double, and on a kind cluster, where a main process that needs 200Mi under 128Mi was killed, the Pod ended `OOMKilled`, and the sandbox ran again at 768Mi with the file its first start wrote. At its ceiling it stays `Failed` and nothing restarts it |
| A child killed for memory in a container that lives on raises memory by one step, in place, and the first count of an instance raises nothing | `TestAChildKilledForMemoryGrowsTheSandbox`, `TestClusterAChildKilledForMemoryGrowsTheSandbox` on kind, `TestAChildKilledForMemoryRaisesOneStep`, `TestAFailedCommandIsReadBeforeItsExitIsReported` | built: over the client double with the exec stream answering the kernel's file, and on a kind cluster in both of the node's modes. With the kubelet set to kill one process, the command ended 137, the shell lived, the limit was raised in place and the same command then succeeded; with the kubelet's default, the kill took the container and the sandbox was restarted at the larger size |
| A start after a stop takes `status.resources`; an update of `spec.resources.memory` resets it | `TestStartTakesTheLastSize`, `TestAStartAndARecoveryTakeTheSizeHeld`, `TestRecoveryAndCapacityReadTheSizeHeld`, `TestAnUpdateOfTheAmountResetsTheSize` | built at the driver, whose record on the claim a start renders, and at the controller, whose create and recovery ask for the size held. The reset by an update is built at both and reached through the API by no driver yet, because none declares `Resize` |
| Usage past `CeilingWarnAt` at the ceiling emits one `sandbox.at_ceiling` per crossing | `TestAtCeilingOncePerCrossing` | built, with the condition stored so a restarted control plane does not repeat the event, and a raised ceiling clearing it as `TestRaisingTheCeilingMakesRoomAgain` |
| A move that finds no room is undone and the sandbox left alone for `MoveBackoff`; a raise the cluster refuses is given again and then moved | `TestAMoveThatFindsNoRoomIsUndone`, `TestARaiseTheClusterRefusesIsGivenAgainAndThenMoved`, `TestADeleteDuringAMoveRemovesWhatTheMoveMade` | built |
| A change of size and its record commit together in every store, and the two records carry the data the table states | `TestBridgeWritesASizeWithItsRecord`, the `Sizes` case of `TestSuiteHoldsTheMemoryAdapter` and `TestPostgresStore`, `TestAResizeCommitsWithItsRecord`, `TestRecordShapes` | built |
| Every figure of the constants table is the constant, in the spec and on the pages | `TestTheSpecsTableIsTheConstants`, `TestThePagesStateTheConstants`, `TestNextMemory`, `TestASmallStartReachesItsCeilingInTwoSteps` | built |
| Podman raises a running container's memory in place and declares no disk autosize | `podman.TestMemoryUpdateInPlace` | not built: the Podman driver declares none of the three flags and refuses a change of size, held by the driver suite's `SizeChangeIsHonoredOrRefused` |
| The Kubernetes driver declares each autosize flag only when its condition holds | `k8s.TestAutosizeCapabilities` | built for `cpu` and `memory`, with the two accesses optional at `Preflight` and in the base Role, `TestRoleMatchesTheDriversVerbs`; `disk` is never declared |
| A sandbox that names no memory size takes the installation's small start and ceiling where its environment sizes memory, and every other case resolves as before | `TestASandboxThatNamesNoMemoryStartsSmallAndGrows`, `TestNoSizingDefaultsResolvesAsBefore`, `TestAnUpdateKeepsTheMemoryTheSandboxHolds`, `TestTheServersCeilingHoldsTheDefaults`, `TestAChildTakesNoMoreThanItsParentHolds`, `TestDefaultMemorySizing` | built |
| A Kubernetes driver that found memory autosize unavailable at `Preflight` declares it once the cluster serves it, never lowers a declaration, and its environment follows | `k8s.TestMemoryAutosizeIsCheckedAgain`, `k8s.TestARecheckNeverLowersADeclaration`, `k8s.TestNoRecheckOnceMemoryIsDeclared`, `TestAnEnvironmentFollowsADriverThatDeclaresMemorySizingLater` | built |
