---
title: Quickstart
weight: 2
description: Install carrier, run an Engine on the in-memory queue, move to your own queue, and send one message by hand.
---

```bash
go get github.com/afluem/carrier
```

Go 1.26 or later.

## Run an Engine

`memqueue.Queue` is a `Queue` in memory, so an Engine runs with no
database:

```go
q := &memqueue.Queue{OnRecord: func(it carrier.Item, out carrier.Outcome) {
	log.Println(it.ID, out.Status, out.Reason) // runs in parallel
}}
q.Add(carrier.Item{Domain: "example.com", Message: carrier.Message{From: from, To: to, Raw: raw}})

e := &carrier.Engine{
	Queue:    q,
	Resolver: net.DefaultResolver,
	Dialer:   carrier.Dialer{HELO: "mail.example.org"},
	Route: func(ctx context.Context, it carrier.Item) (carrier.Source, error) {
		return carrier.Source{Addr: public, Local: private, HELO: "o1.mail.example.org"}, nil
	},
}
err := e.Run(ctx) // until ctx ends; give shutdown more than DataTimeout
```

It claims the oldest due items first, at most `PerDomain` (10) of one
domain in flight, and waits a minute after a deferral, doubled up to an
hour. It loses every item when the process ends.

## Use a durable queue

For production, `sqlqueue.Queue` keeps the items in PostgreSQL
([PostgreSQL queue](../guides/postgres-queue/)). On another store,
implement `Queue`: `Claim` returns due items, `Record` stores each
outcome. Check it with `queuetest.Run`
([Implementing a queue](../guides/implementing-a-queue/)).

## Handle every status

```go
func (q *queue) Record(ctx context.Context, it carrier.Item, out carrier.Outcome) error {
	switch out.Status {
	case carrier.StatusDelivered:
		// done; out.Result.Refused lists recipients refused for now
	case carrier.StatusBounced:
		// return the message to its sender; out.Err says why
	case carrier.StatusDeferred:
		// due again at out.NotBefore, else your backoff;
		// out.Uncertain: the server may already have it
	}
	return q.store(ctx, it, out) // idempotent: the same outcome may come twice
}
```

## Send one message by hand

```go
hosts, err := carrier.MailHosts(ctx, net.DefaultResolver, "example.com")
if err != nil {
	return err
}
d := &carrier.Dialer{HELO: "o1.mail.example.org"}
s, err := d.Dial(ctx, hosts[0], addr) // addr: one address of hosts[0]
if err != nil {
	return err
}
defer s.Close()
res, err := s.Send(ctx, carrier.Message{From: from, To: to, Raw: raw})
```

## Next

- [Outcomes](../concepts/outcomes/): every `Reason`.
- [Shaping](../concepts/shaping/): how a path adapts to its provider.
- [Testing](../guides/testing/): test without mail servers or DNS.
