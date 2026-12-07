---
title: Implementing a queue
weight: 3
description: The Queue contract - claims, leases, fencing, recording, fairness and shutdown, and the tests that check it.
---

A `Queue` hands out due items (`Claim`) and stores each
[outcome](../../concepts/outcomes/) (`Record`). carrier ships three:
`spoolqueue` in a local directory ([Spool queue](../spool-queue/)),
`sqlqueue` on PostgreSQL ([PostgreSQL queue](../postgres-queue/)) and
`memqueue` in memory, the reference that shows each rule below in under
two hundred lines. Implement your own for another store, or when the
queue's rows must live in your schema.

## Leases

A transaction once started is never cut, so a queue's lease must exceed
`AttemptTimeout` plus one transaction (`DataTimeout` twice and a
`CommandTimeout` for each of MAIL, DATA and every RCPT): with the
defaults and one recipient, more than 10 minutes 30 seconds. The shipped
queues default to 15 minutes. Otherwise
another claim may take an item still in flight and deliver it again.

## Claim tokens

A process can still stall past its lease (a long pause, a partition from
the queue's store). To keep such a claimer from undoing a newer claim,
`Claim` sets `Item.Claim`, a token that changes with each claim of an
item, and the Engine hands it back to `Record`: a deferral whose token
is not the item's current claim changes nothing, while a delivery or a
bounce still ends the item. The token fences the queue only; the
receiving server knows nothing of it, so a stalled claimer that wakes in
the middle of a transaction finishes it, and only the lease bound above
prevents that.

## Batches and fairness

`Run` keeps up to `Engine.Batch` (100) items in flight and claims more
once a tenth of the batch is free, or after `Interval` (1s) with any
place free, so a slow item or a slow `Record` holds only its own place:
with 2% of items on a dead mail host that takes 60 s each and the rest
at 0.5 s, the slow ones hold about 70 of 100 places and the others
still flow through the rest. A claim that comes back short waits
`Interval`.

`Engine.PerDomain` (`DefaultPerDomain`, 10) caps the items of one
`Item.Domain` that `Run` and `Once` deliver at once, so one slow domain
cannot take every place. A claimed item over the cap is deferred with
the reason `busy` (`ErrBusy`), without a lookup or session, and
`NotBefore` one `Interval` later. The shipped queues cap a domain's
claimed items at the same default (`PerDomain` of `memqueue`,
`spoolqueue` and `sqlqueue`), and the Engine counts an item out before
`Record`, so with them it never defers an item as `busy`; set the
Engine's cap at or above the queue's, and above the `Connections` of
a path you raise, or below 0 for no cap.

Fairness between destinations is the queue's: an item waiting for a
session on a busy path (one at its connection limit, or paused down to
one connection by a signal) keeps its place in the batch for up to
`AttemptTimeout`. A claim that returns a backlog for one provider
therefore delays every other provider behind it: with `Batch` 4 and one
path at one connection and 300 ms a message, an item for an idle path
queued behind eight of its items waited 1.8 s instead of a few
milliseconds. `Claim` should cap the items of one provider, domain or
tenant it returns per call (for example a quarter of `max`); carrier
keeps no scheduler of its own, and its only deferral for being busy is
`PerDomain`'s, which sends items back to the queue and claims them
again: a queue without a cap on one domain loops a backlog of that
domain through `Claim` and `Record` once an `Interval`.

## Recording

`Run` and `Once` call `Record` up to `RecordTries` (3) times for an
outcome, each within `RecordTimeout` (10s), so `Record` must be
idempotent: the same outcome may arrive twice, such as after a commit
whose reply was lost, and a deferral stored once counts one attempt. A
delivered or bounced
outcome ends the item even when it arrives after the lease ran out and
another claim took the item, and a deferral recorded after it does not
bring the item back. When every try fails, `Engine.OnRecordError`
receives the item and its outcome, so the caller can keep it (a local
spool) and record it later; otherwise the item is claimed again once its
lease runs out, and a delivered one is delivered twice.

A `Signal` with `ScopeDomain` (Gmail naming the sending DKIM domain) is
the queue's too: `Outcome.Signal` hands it over, and only the queue can
hold that domain's items on every path and node.

## Shutdown

When ctx ends, `Run` stops claiming, waits for the items in flight to be
recorded, then closes the idle sessions, all at once, within one
`CommandTimeout` (30s). Ending ctx stops an item still
waiting for its rate or a session as `canceled`, and one whose `Admit`
returns on ctx as `admit`, but a
transaction whose `DATA` the server answered runs to its reply, with
`DataTimeout` (2 minutes) for the message and again for the reply: cutting it would leave a message the server
may have accepted recorded as uncertain. A process manager's grace
period on shutdown must therefore exceed twice `DataTimeout`. `Once` is one
claim of `Batch` items, returned when all are recorded.

## Checking a queue

`queuetest.Run` checks an implementation against this contract
(`Harness.Expire`, which ends a claim's lease now, enables the cases of
a late delivery and of a stale claim's deferral):

```go
func TestQueue(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) queuetest.Harness {
		q := newQueue(t) // an empty queue
		return queuetest.Harness{Queue: q, Add: q.Add}
	})
}
```
