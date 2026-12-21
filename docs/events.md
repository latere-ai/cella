# Following events

Every change to an object and every operation on a sandbox is one record:
what happened, to which object, who asked, and when. `GET /v1/events`
reads them two ways. A page is one object's history, newest first. A
following feed stays open and hands you each record as it happens, so a
client that waits for a sandbox to start, or a console that shows your
sandboxes changing, does not poll.

## One object's history

```sh
curl -s -H "Authorization: Bearer $TOKEN" \
  "$CELLA/v1/events?object=$SANDBOX&limit=50"
```

`object` is a sandbox's id or name, a secret's or a volume's id, or an
environment's name, and its records are yours to read when the object is. `limit` is 1
to 200, and 50 when absent.

The answer is `{"items": [...], "next": "..."}`, newest first. Each record
carries `seq`, which counts that object's records from 1 without a gap.
Pass `next` back as `cursor` for the next older page; an empty `next` is
the end.

## Following one object

```sh
curl -sN -H "Authorization: Bearer $TOKEN" \
  "$CELLA/v1/events?object=$SANDBOX&follow=1&cursor=$SEQ"
```

`cursor` is the newest `seq` you already hold. The feed sends every record
after it, oldest first, then each new record as it is committed, and stays
open. Nothing is sent twice and nothing is skipped between what you read
before and what the feed sends. Without `cursor` the feed starts from now.
`cursor=0` replays everything the server still keeps.

A page's `next` points backwards, so resume from `items[0].seq`, the
newest record of the page you read, and not from `next`.

The feed ends after the object's delete record (`sandbox.deleted`,
`secret.deleted`, `volume.deleted` or `environment.deleted`).

### Waiting for a sandbox to start

Read one page, then follow from its newest record, and stop at the record
you are waiting for:

```sh
SEQ=$(curl -s -H "Authorization: Bearer $TOKEN" \
  "$CELLA/v1/events?object=$SANDBOX&limit=1" | jq '.items[0].seq')
curl -sN -H "Authorization: Bearer $TOKEN" \
  "$CELLA/v1/events?object=$SANDBOX&follow=1&cursor=$SEQ" |
  jq -c --unbuffered 'select(.type == "sandbox.started" or .type == "sandbox.failed")' |
  head -n 1
```

Following from the page's newest record rather than from now closes the
window between the read and the follow: a start that happened in between
is in the feed.

## Following everything you can see

```sh
curl -sN -H "Authorization: Bearer $TOKEN" "$CELLA/v1/events?follow=1"
```

Without `object`, the feed carries every record you are allowed to read,
of every object, from the moment it opens. It is filtered one record at a
time the way listing your sandboxes is: under the built-in policy you see
your own sandboxes and secrets. A sandbox's own token sees that sandbox's
records; it follows a child by naming the child with `object`.

This feed has no `cursor`, because `seq` counts within one object and
there is no order across objects to resume from. To rebuild a view after a
reconnect, list what you have again and then follow.

On an installation that runs
[more than one replica](kubernetes.md#running-more-than-one-replica) of
the server, every feed is served by the writer, which the other replicas
forward to and which commits every record, so this feed carries every
record there too.

## What a feed looks like

`Content-Type: application/x-ndjson`, one line at a time:

| Line | Meaning |
|---|---|
| a JSON object with `id`, `seq` and `type` | one record, exactly as a page carries it |
| an empty line | nothing happened for 15 seconds; the feed is still open |
| a JSON object with an `error` member | the feed ended on a failure; it is the last line |

## What a record says

A record carries `id`, `seq`, `type`, `time`, the `object` it is about
with its kind, id, name, owner and labels, the `subject` that acted, the
`requestId` of the request that caused it, and `data` of a fixed shape per
type. A `sandbox.exec` carries the `exitCode` of a command that ended, or
`-1` when its caller left first and it was ended with them. `data` never
holds the command of an `exec`, a file's content, an environment value,
a secret's value or a token. `sandbox.created` does carry the
manifest's `command` and `args`, so pass a credential through a `Secret`
rather than on a sandbox's command line. These are the types:

| Object | Types |
|---|---|
| Sandbox | `sandbox.created`, `sandbox.updated`, `sandbox.started`, `sandbox.stopped`, `sandbox.failed`, `sandbox.lost`, `sandbox.recovering`, `sandbox.recovered`, `sandbox.deleted`, `sandbox.resized` and `sandbox.at_ceiling` for a sandbox [sized inside a ceiling](manifest.md#sizing-inside-a-ceiling), `sandbox.host_pending` when the worker serving it holds its create while the host decides ([workers](workers.md#what-the-host-decides)), and `sandbox.spawned`, on the parent, when it creates a child |
| An operation on a sandbox | `sandbox.exec`, `sandbox.files`, `sandbox.dial`, `sandbox.screenshot`, `sandbox.input`, `sandbox.screen` |
| Secret | `secret.created`, `secret.updated`, `secret.deleted` |
| Volume | `volume.created`, `volume.updated`, `volume.attached` and `volume.detached`, with the sandbox in context and `mode`, `volume.failed`, with a `reason`, and `volume.deleted` |
| Environment | `environment.created`, `environment.updated`, `environment.registered`, `environment.offline`, `environment.keyed`, `environment.key_revoked`, `environment.deleted`, and `environment.worker_replaced` when a registration meets a live worker holding the same key on an environment at its worker limit, with `previous` and `next`, each `{driver, isolation, host}`, and `outcome`, `replaced` or `refused` ([workers](workers.md#apply-the-environment)) |

`sandbox.started`, `sandbox.stopped`, `sandbox.failed`, `sandbox.lost` and
`sandbox.deleted` carry a `reason`, such as `Request`, `AutoStop`,
`CreateFailed`, `HostRefused`, `HostTimeout`, `NoCapacity` or `Preempted`. A gateway substituting a
secret's value moves its `status.lastUsedAt` and writes no record. A start
of a [failed sandbox](manifest.md#recovering-a-failed-sandbox) records
`sandbox.started`, as a start of a stopped one does.

A main process that ends by itself leaves one record too: `sandbox.stopped`
when it exited with 0, and `sandbox.failed` when it exited with another code
or was killed. The `reason` is `Exited`, or `DriverFailed` when the runtime
has a word of its own for the end, which `status.reason` keeps, and
`status.exitCode` is the code where there is one. The record is written when
the lifecycle rules next run, within 30 seconds unless `CELLA_REAP_INTERVAL`
says otherwise.

The two records of a sandbox sized inside a ceiling carry their own `data`:

| Type | When | `data` |
|---|---|---|
| `sandbox.resized` | the sandbox's memory changed | `{"resource": "memory", "from": "256Mi", "to": "768Mi", "reason": "oom", "moved": false}`. `reason` is `usage` when its workload was using nearly all it had, `oom` when the kernel killed a process for memory, and `update` when a manifest set the size. `moved` is `true` when the change restarted the sandbox on a node with room |
| `sandbox.at_ceiling` | its memory is at `spec.resources.max.memory` and its workload uses 95% or more of it, or lost a process to the limit | `{"resource": "memory", "used": 1030792151, "max": "1Gi"}`, with `used` in bytes. Recorded once each time this begins, not once a reading |

A sandbox restarted at a larger size, after a kill that took all of it or
for a node with room, has `sandbox.resized` with `moved` `true` and no
`sandbox.failed`, `sandbox.stopped` or `sandbox.started` around it: the
restart is the control plane's and the sandbox never left the caller's
hands. A meter that counts running time from `sandbox.started` to
`sandbox.stopped` or `sandbox.failed` counts such a sandbox as running
across it. Killed where nothing starts it again, as at its ceiling, it has
one `sandbox.failed`, and an update that then raises the ceiling starts it
and records `sandbox.started`.

A meter that charges for the size a sandbox holds reads `sandbox.resized`,
which says what the size was and what it became, and `status.resources`. A
client whose command ended with exit code 137 reads `sandbox.resized` with
`reason` `oom` to learn that the command was killed for memory and that
the sandbox has since been given more.

## When a feed ends

| What you see | Why | What to do |
|---|---|---|
| the connection closes with no error line | the server is shutting down or restarting, or one replica is handing off to another | reconnect with the newest `seq` you hold |
| 503 `control_plane_unavailable` | no replica took the request while one handed off to another | retry shortly |
| `unauthenticated` as the last line | your token expired while the feed was open | get a fresh token and reconnect with the newest `seq` you hold |
| 410 `cursor_expired`, or it as the last line | the server no longer keeps the records after your position | read a page again and continue from its newest record; the records in between are gone |
| `cursor_expired` as the last line of the feed of every object | your reader fell behind and a record was dropped | list what you have again and follow |
| 429 `rate_limited` | the server holds as many feeds open as it serves | wait and retry |
| 400 `invalid_field` on `cursor` | the cursor is not a number, is above the object's newest `seq`, or was sent without `object` | send the newest `seq` you hold, with `object` |

## How long records are kept

Records older than `CELLA_JOURNAL_RETENTION` (default 30 days) are
removed once they are delivered. Without a database, each object also
keeps at most its newest `CELLA_JOURNAL_CAP` records (default 1000), and
the records do not survive a restart: every object's `seq` starts again
at 1, and a cursor above an object's newest `seq` is refused. Each
object's newest record is always kept, so while the server runs a `seq`
you hold names the same record.

## Behind a proxy

A proxy or load balancer in front of the server must pass the feed through
as it arrives and must not close it while it is idle:

- turn response buffering off for `/v1/events`. The server sends
  `X-Accel-Buffering: no`, which nginx honors; other proxies need their
  own setting.
- allow an idle read of more than 15 seconds, the interval of the empty
  lines. Most defaults, 60 seconds, are enough.
