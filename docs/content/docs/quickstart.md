---
title: Quickstart
weight: 2
description: Install carrier, run an Engine on a spool directory, pick a queue, and send one message by hand.
---

```bash
go get github.com/afluem/carrier
```

Go 1.26 or later.

## Run an Engine

`spoolqueue.Queue` keeps the queue in a local directory, so an Engine
runs with no database and loses nothing on a restart:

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
if err != nil {
	return err // carrier.ErrItem: no Domain, no recipient, or a recipient of another domain
}

e := &carrier.Engine{
	Queue:    q,
	Resolver: net.DefaultResolver,
	Dialer:   carrier.Dialer{HELO: "mail.example.org"},
	Route: func(ctx context.Context, it carrier.Item) (carrier.Source, error) {
		return carrier.Source{Addr: public, Local: private, HELO: "o1.mail.example.org"}, nil
	},
}
err = e.Run(ctx) // until ctx ends; give shutdown more than DataTimeout
```

An `Item` goes to the recipients of one domain, `Item.Domain`: a message
to several domains is one `Item` for each. `Add` returns what
`Item.Check` says about an item that could never be delivered, and the
Engine bounces one that reaches it another way with the reason
`invalid`. `Run` returns `ErrNoQueue` without a `Queue`, and an error
that wraps `ErrAddress` when `Dialer.HELO` cannot go in EHLO. Set
`Dialer.HELO`, or `Source.HELO`, to the reverse DNS name of the sending
address: without one EHLO sends the system host name, and the Engine
logs a warning once.

It claims the oldest due items first, at most `PerDomain` (10) of one
domain in flight, waits a minute after a deferral without `NotBefore`,
doubled up to an hour plus up to a tenth at random, and bounces an item still deferred after 5 days
([Spool queue](../guides/spool-queue/)).

## Pick a queue

| Queue | Keeps items | For |
|---|---|---|
| `spoolqueue` | in a local directory, one process | most deployments, with no database |
| `sqlqueue` | in PostgreSQL, a separate module | queueing in your own transaction, several processes on one table ([PostgreSQL queue](../guides/postgres-queue/)) |
| `memqueue` | in memory, lost on exit | tests and examples |
| your own | where you choose | another store; check it with `queuetest.Run` ([Implementing a queue](../guides/implementing-a-queue/)) |

## Handle every status

```go
func (q *queue) Record(ctx context.Context, it carrier.Item, out carrier.Outcome) error {
	switch out.Status {
	case carrier.StatusDelivered:
		// done; out.Result.Refused lists the recipients refused at RCPT
	case carrier.StatusBounced:
		// return the message to its sender; out.Err says why (a
		// *carrier.Error: compare it with nil before returning it as
		// an error)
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
- [Testing](../guides/testing/): test without mail servers or DNS, with
  a complete test to copy.
- [Coming from Postfix or KumoMTA](../guides/coming-from-postfix-or-kumomta/):
  their settings in carrier.
