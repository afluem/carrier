<img alt="Afluem" src="https://raw.githubusercontent.com/afluem/design-system/main/packages/brand/assets/mark.svg" width="48" height="48">

# carrier

Deliver mail from your own code.

carrier is the delivery engine of a mail transfer agent as a Go library.
It takes each message from a queue you implement to the receiving
server, keeps every sending address inside what the mailbox provider
accepts, and records why each attempt ended.

[Documentation](https://afluem.github.io/carrier/) |
[Quickstart](https://afluem.github.io/carrier/docs/quickstart/) |
[Go API](https://pkg.go.dev/github.com/afluem/carrier)

## Install

```
go get github.com/afluem/carrier
```

Go 1.26 or later. Depends only on the standard library and
[bounce](https://github.com/afluem/bounce).

## Use

```go
e := &carrier.Engine{
	Queue:    q, // spoolqueue on local disk, sqlqueue on PostgreSQL, memqueue for tests, or your own
	Resolver: net.DefaultResolver,
	Dialer:   carrier.Dialer{HELO: "mail.example.org"},
	Route: func(ctx context.Context, it carrier.Item) (carrier.Source, error) {
		return carrier.Source{Addr: public, Local: private, HELO: "o1.mail.example.org"}, nil
	},
}
err := e.Run(ctx)
```

Each outcome is delivered, bounced or deferred, with a stable `Reason`.
A Gmail `421 4.7.28` pauses that sending address's path to Google,
restarts it at one connection and halves its rate when you set one; the
other paths keep sending.

carrier does not accept mail, sign DKIM or coordinate nodes: the
program that embeds it does. The queue needs no database: `spoolqueue`
keeps it in a local directory, as Postfix does; `sqlqueue` keeps it in
PostgreSQL.

## Learn more

- [Outcomes](https://afluem.github.io/carrier/docs/concepts/outcomes/):
  every `Reason`, and when a delivery is uncertain.
- [Shaping](https://afluem.github.io/carrier/docs/concepts/shaping/):
  how a path adapts to its provider.
- [Spool queue](https://afluem.github.io/carrier/docs/guides/spool-queue/):
  `spoolqueue`, what survives a crash, and its throughput.
- [PostgreSQL queue](https://afluem.github.io/carrier/docs/guides/postgres-queue/):
  `sqlqueue`, its table and recording in your transaction.
- [Implementing a queue](https://afluem.github.io/carrier/docs/guides/implementing-a-queue/):
  claims, leases, recording and shutdown.
- [Coming from Postfix or KumoMTA](https://afluem.github.io/carrier/docs/guides/coming-from-postfix-or-kumomta/):
  their queues, transports and shaping in carrier.
- [Guarantees and limits](https://afluem.github.io/carrier/docs/project/guarantees/).

## License

Apache-2.0.
