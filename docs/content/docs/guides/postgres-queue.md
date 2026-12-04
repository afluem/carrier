---
title: PostgreSQL queue
weight: 2
description: sqlqueue, the durable Queue on PostgreSQL - setup, claims, recording in your transaction, expiry, and the table it keeps.
---

`sqlqueue` is a durable `Queue` on PostgreSQL 13 or later, through
`database/sql` with the driver you choose. It is its own Go module, so
carrier keeps no database dependency:

```bash
go get github.com/afluem/carrier/sqlqueue
```

## Setup

```go
db, err := sql.Open("pgx", dsn) // github.com/jackc/pgx/v5/stdlib
if err := sqlqueue.Migrate(ctx, db); err != nil {
	return err
}
q := &sqlqueue.Queue{DB: db}
e := &carrier.Engine{Queue: q, Resolver: net.DefaultResolver, Dialer: d, Route: route}
err = e.Run(ctx)
```

`Migrate` creates the table in the connection's `search_path`, under an
advisory lock, so every process may call it at start. It refuses a
schema newer than the package (`ErrSchemaVersion`).

## Queueing and recording in your transaction

`AddTx` queues an item in your transaction, so the item and your own
rows commit together. `OnRecord` runs in the transaction that stores
each outcome, before the commit: write your history or events there,
and an error rolls back both, so `Record` fails and the Engine retries
it.

```go
q := &sqlqueue.Queue{DB: db, OnRecord: func(ctx context.Context, tx *sql.Tx, it carrier.Item, out carrier.Outcome) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO deliveries (item, status, reason) VALUES ($1, $2, $3)`,
		it.ID, out.Status, out.Reason)
	return err
}}
```

`OnRecord` does not run for a deferral from a stale claim, for a
deferral already stored under the same claim (a `Record` retried after a
commit whose reply was lost), or for an outcome of an item already gone,
since none of them stores anything.

## Claims

| Field | Default | Effect |
|---|---|---|
| `Lease` | 15 minutes | how long a claimed item waits for its outcome before another claim takes it |
| `PerDomain` | 10 | items of one recipient domain claimed and not yet recorded; below 0, no cap |
| `Backoff` | one minute doubled up to an hour, plus up to a tenth at random | the wait after a deferral without `NotBefore` |
| `GiveUpAfter` | 5 days | the age after which a deferral bounces the item |

`Claim` hands out the items due longest first, with `FOR UPDATE SKIP
LOCKED`, so several processes claim from one table without sharing an
item. Each claim sets a new `Item.Claim`, and `Record` drops a deferral
whose claim is not the item's current one. `PerDomain` counts the
recipient domain, not the provider: the queue does not know the MX at
claim time. Two claims at the same moment may each fill the cap, and a
claim reads at most 8 times `max` due items, so a backlog
of one domain larger than that, at its cap, can delay other domains
until some of it is recorded.

## Expiry

A deferral of an item older than `GiveUpAfter` bounces it: `OnRecord`
receives `Status` `bounced` with `Reason` `expired`, and the `Err` of
the last attempt. Return the message to its sender there.

## The table

The schema is a contract: a column is added in a new migration and never
renamed or dropped within a major version. Delivered and bounced items
are deleted; the table holds only what is still to send.

| Column | Type | Meaning |
|---|---|---|
| `id` | `bigint` identity | `Item.ID` |
| `domain` | `text` | `Item.Domain` |
| `mail_from` | `text` | `Message.From` |
| `recipients` | `text[]` | `Message.To` |
| `raw` | `bytea` | `Message.Raw` |
| `force` | `boolean` | `Item.Force` |
| `state` | `text` | `queued`, or `sending` while claimed |
| `claims` | `bigint` | claims so far; `Item.Claim` is its decimal |
| `attempts` | `integer` | deferrals so far |
| `next_attempt_at` | `timestamptz` | when it is due, or when the lease of its claim runs out |
| `last_reason` | `text` | `Reason` of the last deferral |
| `last_error` | `text` | `Err` of the last deferral |
| `created_at` | `timestamptz` | when it was added |

The table is `carrier_queue`. Every column is `NOT NULL` except
`last_reason` and `last_error`; `id` is the primary key; `state` is
checked against `queued` and `sending`. Its indexes are
`carrier_queue_due` on `(next_attempt_at, id)` and
`carrier_queue_sending` on `(domain)` where `state = 'sending'`.
`carrier_queue_version` holds the schema version (`SchemaVersion`).
Reading the table for a dashboard is safe; writing to it outside the
package bypasses the claim rules.
