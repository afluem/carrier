---
title: Coming from Postfix or KumoMTA
weight: 6
description: How the queues, transports, shaping and operations of Postfix and KumoMTA map to carrier, and what carrier leaves to your program.
---

Postfix and KumoMTA are servers you configure. carrier is the delivery
part of one as a Go library: your program accepts the mail, then hands
each message to a `Queue` that an `Engine` delivers. This page maps
what you configure there to what you set here.

## What stays in your program

carrier delivers. It does not:

- accept mail: no SMTP server (Postfix's `smtpd`, KumoMTA's listeners);
  use a Go SMTP server library, or queue from your own API;
- sign DKIM or rewrite headers: sign before `Queue.Add`, over CRLF
  line ends, since carrier changes `Raw` only as the wire needs (a bare
  LF becomes CRLF, a final CRLF is added when missing, leading dots are
  doubled) and refuses a bare CR rather than rewrite it;
- write bounce messages (DSNs): a `bounced` outcome, and an `expired`
  one, is yours to return to the sender;
- verify DANE: MTA-STS only, through `Engine.TLSPolicy`.

## The queue

| Postfix | KumoMTA | carrier |
|---|---|---|
| `queue_directory` (`/var/spool/postfix`) | the spool | `spoolqueue.Open(dir)`, one file per item; or `sqlqueue` on PostgreSQL |
| `maximal_queue_lifetime` (5d) | `max_age` (7 days) | `GiveUpAfter` (5 days), then a `bounced` outcome with `Reason` `expired` |
| `minimal_backoff_time` (300s), `maximal_backoff_time` (4000s) | `retry_interval` (20 minutes, doubled, jittered), `max_retry_interval` (none) | `Backoff`: one minute doubled up to an hour, plus up to a tenth at random; a receiver's `NotBefore` wins |
| the `active` and `deferred` queues | scheduled and ready queues | due items and items waiting for `NotBefore`, in one queue; `Claim` hands out the due ones |
| `postsuper -h` (hold) | `kcli suspend` | an `Override` with `Pause` on the paths you name |

Postfix and KumoMTA defaults above come from `postconf -d` and
KumoMTA's [queue configuration reference](https://docs.kumomta.com/reference/kumo/make_queue_config/max_age/).

## Sources, pools and providers

A path is one sending address to one mailbox provider; every limit and
every adaptation is per path.

| Postfix | KumoMTA | carrier |
|---|---|---|
| `smtp_bind_address`, `sender_dependent_default_transport_maps` | `egress_source`, `egress_pool` and its selection | `Engine.Route` returns the item's `Source`: public `Addr`, `Local` bind address and `HELO` |
| per destination domain or next hop | `site_name` from the MX set, `mx_rollup`, `provider` blocks | the provider from the MX hosts (`DefaultProviders()`, `ProviderOf`), else the `Site` of the MX set, so hosted domains share one path |
| `smtp_destination_concurrency_limit` (20), `initial_destination_concurrency` (5) | `connection_limit` (32) | `Engine.Connections` per source and provider (5 by default, or the provider's), reached by slow start |
| `default_destination_rate_delay` | `max_message_rate` | `Engine.Rate`, messages a second per source and provider |
| `smtp_connection_cache_destinations`, `smtp_connection_reuse_count_limit` (0, no limit) | `max_deliveries_per_connection` (1024) | sessions are always reused; `Engine.MessagesPerSession`, else the provider's, else 10 |
| `smtp_tls_security_level` | `enable_tls`, `enable_mta_sts` | `Dialer.TLS` (`TLSOpportunistic`, `TLSRequired`); `Engine.TLSPolicy` returns the MTA-STS policy you fetch and cache |

The connection and per-session values of `DefaultProviders()` are taken
from KumoMTA's shaping files (policy-extras and community) and, for
Comcast and Orange, from the provider's own page, each entry with its
source
([Providers](../../reference/providers/)).

## Shaping

KumoMTA's [traffic shaping automation](https://docs.kumomta.com/userguide/trafficshaping/automation/)
matches reply text with rules you write in `shaping.toml`, then
suspends a path or changes its settings for a duration. carrier ships
the rules and the reaction:

- `Classify` reads each reply's enhanced code and provider tokens (Gmail
  `4.7.28`, Microsoft `4.7.650`, Yahoo `TSS04`), each rule with its
  source ([Shaping](../../concepts/shaping/));
- a throttle pauses the path, cuts its rate, then ramps it back up one
  step per clean interval; a connection signal lowers its connection
  limit by one;
- a signal that names the sending domain rather than the address
  (`ScopeDomain`) reaches your queue in `Outcome.Signal`, since only the
  queue can hold that domain on every path.

There is no rule file. To tune, set `Connections` and `Rate` ceilings;
automation only lowers a path below them.

## Operations

| Postfix | KumoMTA | carrier |
|---|---|---|
| `postqueue -p`, `qshape` | `kcli queue-summary`, `kcli inspect-ready-q` | `Engine.Paths()`: each path's state, limits, open sessions and the overrides that hold it |
| `postsuper -h`, then `-H` | `kcli suspend-ready-q --reason --duration` | `Engine.Override` with `Pause`, `Reason`, `Actor` and `Until`; `PreviewOverride` first; `CancelOverride` |
| lower a concurrency limit and reload | `kcli` and shaping changes | an `Override` with `Connections` or `Rate`, which ends by itself at `Until` |
| logs | log hooks, TSA records | `OnRecord` (the queue's), `OnTransition` for every change of a path |

## Several nodes

KumoMTA can share throttles between nodes through Redis, and Postfix
keeps every limit per host. carrier keeps limits per process: give each
sending address to one Engine, share budgets that cut across nodes
through `Engine.Admit`, and move an address with `SnapshotSource` then
`Restore` ([Running several nodes](../several-nodes/)).

## A minimal sender

```go
q, err := spoolqueue.Open("/var/spool/carrier")
if err != nil {
	return err
}
defer q.Close()
q.OnRecord = func(_ context.Context, it carrier.Item, out carrier.Outcome) {
	log.Printf("%s %s %s %s", it.ID, out.Status, out.Reason, out.Provider)
}
e := &carrier.Engine{
	Queue:    q,
	Resolver: net.DefaultResolver,
	Dialer:   carrier.Dialer{HELO: "o1.mail.example.org"},
	Route: func(context.Context, carrier.Item) (carrier.Source, error) {
		return carrier.Source{Addr: public, Local: local, HELO: "o1.mail.example.org"}, nil
	},
	Connections: func(_ netip.Addr, provider string) int {
		if provider == "google" {
			return 3
		}
		return 0 // the provider's, else DefaultConnections
	},
}
defer e.Close()
err = e.Run(ctx)
```

The full program, which compiles with the package's tests, is
`Example` in `spoolqueue/example_test.go`.
