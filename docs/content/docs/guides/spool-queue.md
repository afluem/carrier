---
title: Spool queue
weight: 1
description: spoolqueue, the durable Queue in a local directory - no database, what survives a crash, throughput, and the file format.
---

`spoolqueue` keeps the queue in a directory, as Postfix and KumoMTA keep
theirs on local disk: no database, only the standard library, and every
item survives a restart.

```go
q, err := spoolqueue.Open("/var/spool/carrier")
if err != nil {
	return err
}
defer q.Close()
q.OnRecord = func(_ context.Context, it carrier.Item, out carrier.Outcome) {
	log.Println(it.ID, out.Status, out.Reason) // runs in parallel
}
_, err = q.Add(ctx, carrier.Item{Domain: "example.com", Message: carrier.Message{From: from, To: to, Raw: raw}})
e := &carrier.Engine{Queue: q, Resolver: net.DefaultResolver, Dialer: d, Route: route}
err = e.Run(ctx)
```

## What survives a crash

- `Add` returns once the item is on disk (`fsync` of the file and of
  the directory), so an item it accepted is never lost.
- `Record` returns once the outcome is on disk: a delivered or bounced
  item is deleted, a deferral rewrites the item's state.
- A claim lives in memory only: after a crash, the items that were in
  flight are due again at the next `Open`. A message the server took
  before the crash and whose outcome was not recorded is sent again, as
  in any MTA.
- `Open` removes the temporary files of a write a crash interrupted and
  renames an unreadable item file with the suffix `.corrupt`, out of the
  queue.
- `Claim` hands out the items it can read and names the others in its
  error: a file gone since `Open` takes its item out of the queue, a file
  without a state line becomes `.corrupt`, and any other read error frees
  the item for a later claim.

One process owns a spool: a second `Open` of the directory returns
`ErrLocked`. Run one spool per node; carrier's limits are per process
anyway ([Running several nodes](../several-nodes/)).

## Claims

`spoolqueue` claims as `sqlqueue` does: due longest first, at most
`PerDomain` (10) items of one domain in flight, a `Lease` of 15 minutes,
a new `Item.Claim` per claim, a `Backoff` of one minute doubled up to an
hour plus up to a tenth at random, and a deferral older than
`GiveUpAfter` (5 days) bounced with `Reason` `expired`. The index of
items is in memory: `Open` reads every item's state line, so memory
grows with the queue's length (about 380 bytes an item), not with the
size of its messages.

The index keeps each domain's items in a heap by due time and the
domains in a heap by their earliest item, so a claim costs the items it
hands out, not the queue's length, and a domain at its `PerDomain` cap
is passed over once, not item by item. `BenchmarkClaimAtScale` claims
100 items in about 1 ms from 10,000 or 1,000,000 items, all due, 1% due,
or 99% in one domain at its cap; that millisecond is reading the 100
files, outside the queue's lock.

`Open` reads the state lines with 8 readers at once: a spool of one
million items (3.8 GB) opens in about 16.5 seconds on an APFS SSD, against
about 115 seconds one file at a time, and no item goes out until it
returns. A cold page cache adds the disk's read time.

## Throughput

Each message costs three `fsync` calls (writing it, and deleting it),
so the disk sets the rate. Measured with `BenchmarkAddClaimDeliver`
(add, claim, deliver one small message) and
`BenchmarkAddClaimDeliverParallel` (add and deliver with no claim, 4
goroutines per CPU: 72 on the 18 CPUs measured), with
`go test -run '^$' -bench BenchmarkAddClaimDeliver ./spoolqueue/`:

| Disk | One at a time | In parallel |
|---|---|---|
| macOS, APFS SSD (`F_FULLFSYNC`) | 11.4 ms, about 90 per second | 5.7 ms, about 176 per second |
| Linux container, overlay on SSD | 0.6 ms, about 1,700 per second | 0.1 ms, about 9,600 per second |

macOS flushes the drive's cache on every `fsync`, so it is a
development platform here, not a production one. Above these rates, use
`sqlqueue` or your own `Queue`.

## The files

Each item is one file `<id>.msg` in the directory: a JSON line with the
item's state, then the message as given to `Add`. The directory also
holds the file `lock`, and `Open` deletes every file whose name starts
with `tmp-`; other files are left alone.

| Field | Meaning |
|---|---|
| `version` | `FormatVersion` (1); `Open` sets aside a file with another as `.corrupt` |
| `domain`, `from`, `to`, `force` | `Item.Domain`, `Message.From`, `Message.To`, `Item.Force` |
| `created` | when it was added |
| `due` | when it is due |
| `attempts` | deferrals so far |
| `last_reason`, `last_error` | `Reason` and `Err` of the last deferral |

`force`, `last_reason` and `last_error` are left out when empty; times
are RFC 3339.

The format is a contract: a field is added without bumping `version`,
and a change that an older reader would misread bumps it.
