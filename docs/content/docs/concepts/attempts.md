---
title: Attempts
weight: 3
description: How one item goes to the mail hosts of its domain - addresses, sessions, destinations, TLS policies and caps.
---

`Run` claims items and hands each one to `Deliver`: one attempt per
claim.

```go
e := &carrier.Engine{
	Queue:    q,
	Resolver: net.DefaultResolver,
	Dialer:   carrier.Dialer{HELO: "mail.example.org"},
	Route: func(ctx context.Context, it carrier.Item) (carrier.Source, error) {
		return carrier.Source{Addr: public, Local: private, HELO: "o1.mail.example.org"}, nil
	},
}
err := e.Run(ctx)
```

## Hosts and addresses

- Each item goes to the mail hosts of its domain by preference, each
  address in turn, from the addresses of its `Source`'s family; a failed
  session tries the next address, and a reply to the message decides.
- A `Route` error defers the item without a session; wrapped by
  `DeferUntil`, it sets `Outcome.NotBefore`, such as the next day for a
  source at its warm-up limit.
- The provider of an item is the first of `Engine.Providers`
  (`DefaultProviders()` when nil) whose MX suffixes match every mail host
  of its domain, so `gmail.com` and a Google Workspace domain share the
  path to `google`. A destination no provider matches is its `Site`, its
  MX hosts sorted and joined by commas, shared by the domains hosted on
  them. `Engine.Provider` can name it instead.

## Destinations

Whoever controls a recipient domain chooses its MX addresses, so the
Engine connects only to the addresses `Engine.Destination` allows,
`carrier.PublicOnly` when nil. It refuses loopback, private (RFC 1918,
`fc00::/7`), link-local (cloud metadata at 169.254.169.254 included),
shared, documentation, reserved and multicast addresses, IPv6 prefixes
that tunnel to IPv4, and a NAT64 address of a refused IPv4 address; an
IPv4-mapped address is judged as IPv4. A refused address is skipped
without a connection or a shaping signal; when no address is left, the
item is deferred with the reason `destination` (`ErrDestination`). The
check is on the address the Engine dials, after the lookup, so DNS
rebinding cannot change it. To reach a private relay, pass a function
that allows it; tests on 127.0.0.1 pass `carriertest.AnyDestination`.

## Sessions

- Sessions stay open between messages to the same host and address from
  the same `Source.Addr`, up to `MessagesPerSession` each (the
  provider's value, else 10) and
  `IdleTimeout` (30s) between them; an idle session past it is closed
  with QUIT on its path's next use or at the next sweep (`Run` and
  `Once` at most once a minute, `Paths` and `Snapshot` on each call),
  whichever comes first, so a path used once holds no socket. Every QUIT
  goes out in the background, a session spent after its last message
  included, so neither an outcome nor `Paths` and `Snapshot` wait on a
  server that does not answer it. A refused message (at DATA or
  after it) closes its session; a reused session that the server dropped
  is replaced once.
- Each path, a `Source.Addr` and a provider, opens at most its adaptive
  limit of sessions; a full pool closes its oldest idle session, to
  another host or address, before opening one.
- `Run` ends with `Close`, which sends QUIT on every idle session at
  once and returns when they and the sessions already closing are
  closed, within one `CommandTimeout` even when no server answers; each session in use ends as its delivery
  ends, and `Close` does not wait for it. A
  `Deliver` after `Close` (a direct send during shutdown) still
  delivers, but keeps no session; a new `Run` keeps them again.
- `Item.Force` sends an item through the pause and the rate cut the
  Engine set on its path after a throttle signal, as a test send asks.
  The path's rate ceiling still applies, and so does an Override's
  pause, rate and connection limit still apply: an operator's stop holds.

## TLS policies

`Engine.TLSPolicy` returns a recipient domain's TLS policy, such as its
MTA-STS policy (RFC 8461) from the caller's cache. In enforce mode only
the hosts its MX patterns name receive the item, over `TLSRequired`
(names compared without ASCII case, as DNS does, so a non-ASCII
character never folds into a pattern's letter), and
an idle session that did not verify is not reused; when no host matches,
the item is deferred with `ErrPolicyHosts`. In testing mode the policy
only changes what is reported. With `TLSOpportunistic`, a failed
handshake is tried once more on the same address in clear text.

Each `SessionLog` carries the `Policy` and its `TLSResult` for a TLS
report (RFC 8460): `success`, or the result type of a failure,
`starttls-not-supported`, `certificate-host-mismatch`,
`certificate-expired`, `certificate-not-trusted` or `validation-failure`.
A session whose setup failed for another reason, the clear-text retry
after a failed handshake and a reused session are unreported, so each
connection counts once.

## Limits of one attempt

An attempt connects to at most `Engine.MaxAddresses` (5) mail host
addresses and opens at most `Engine.MaxSessions` (2) new sessions that
complete the greeting and EHLO, as Postfix's `smtp_mx_address_limit` and
`smtp_mx_session_limit` do (Postfix also leaves out a session whose TLS
handshake fails); past either it ends deferred with its last
error. A connection refused or a greeting refused does not count as a
session, and neither does a reused one. A domain that publishes dozens
of unreachable hosts therefore holds an item for a few dial timeouts,
not for `AttemptTimeout`.

An attempt waits for a session on its path at most
`Engine.AttemptTimeout` (5 minutes), measured from the start of
`Deliver`; past it, the item is deferred with the reason `timeout` and no
`NotBefore`, so the queue's own backoff decides. A transaction once
started is never cut by it, since cutting after the message was sent
makes it uncertain; it runs under the `Dialer` timeouts instead.
