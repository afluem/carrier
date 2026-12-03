<img alt="Afluem" src="https://raw.githubusercontent.com/afluem/design-system/main/packages/brand/assets/mark.svg" width="48" height="48">

# carrier

The delivery engine of a mail transfer agent, as a Go library.

carrier finds the hosts that receive mail for a domain and hands messages
to them over SMTP sessions that carry one message after another, with at
most a set number of sessions open per sending address and mailbox
provider. Every
failure comes back with its stage, the server's reply and that reply
classified by [bounce](https://github.com/afluem/bounce), so the caller
can decide between retrying, trying another host and returning the
message.

[Go API](https://pkg.go.dev/github.com/afluem/carrier)

## Install

```
go get github.com/afluem/carrier
```

Go 1.26 or later.

## Use

```go
hosts, err := carrier.MailHosts(ctx, net.DefaultResolver, "example.com")
if err != nil {
	return err // a null MX or an unknown domain is a permanent *carrier.Error
}
d := &carrier.Dialer{HELO: "o1.mail.example.org", LocalAddr: local}
s, err := d.Dial(ctx, hosts[0], addr) // addr: one address of hosts[0]
if err != nil {
	return err // a *carrier.Error with Session set: try the next address
}
defer s.Close()
res, err := s.Send(ctx, carrier.Message{From: from, To: to, Raw: raw})
```

`Send` can run again on the same session for the next message. After a
refused transaction, `Reset` readies the session; a 421 reply, which
closes the channel (RFC 5321 section 3.8), and a failure without a reply
(a timeout, a closed connection) leave it unusable (`Usable`).

What a session does:

- STARTTLS: `TLSOpportunistic` (the default) encrypts without
  authenticating (RFC 7435) and records whether the certificate verifies
  (`Verified`); `TLSRequired` fails without STARTTLS or a certificate
  valid for the host, as an MTA-STS policy in enforce mode needs; a failed
  handshake wraps `ErrTLSHandshake` and the certificate error.
- EHLO, falling back to HELO when the server refuses EHLO. A HELO name
  with a space, a control character or a non-ASCII byte is refused before
  the connection (`ErrAddress`), so it cannot inject a command.
- Replies: each reply, its continuation lines included, is read up to
  `MaxReply` (64 KiB); past it the session breaks with
  `ErrReplyTooLarge`, so a hostile server cannot grow the process's
  memory, and after the end of data the message is unconfirmed.
- The message on the wire: a bare LF becomes CRLF and a dot at the start
  of a line is doubled; a carriage return not followed by a line feed is
  refused before MAIL as a permanent `ErrBareCR` (RFC 5321 section
  2.3.8), since a receiver that ends the data on it would take a second,
  smuggled message from the same connection. Carrier does not rewrite
  it: the body may be DKIM-signed.
- `SIZE` (refuses a message over the announced size before MAIL),
  `8BITMIME` (`BODY=8BITMIME` for an 8-bit message) and `SMTPUTF8` (a
  non-ASCII address needs it).
- Per-recipient results: a refused RCPT goes into `Result.Refused` and the
  message goes to the other recipients. When every recipient is refused,
  `Send` returns the first temporary refusal, else the last, with every
  refusal still in `Result.Refused`: a 451 and a 550 defer the message.
- A trace of every line (`Dialer.Trace`), with the body shown as its
  size.

## Engine

`Engine` drives a `Queue` the caller implements: `Claim` hands out due
items, `Record` stores each `Outcome` (delivered, bounced or deferred,
with every session's trace, `NotBefore` and the shaping `Signal`). Each
`Outcome` also names the `Provider` of its path, the `Reason` it came to
its status and the `Override` that held it, if one did, and encodes to
JSON with the cause's message (`Error` keeps `Err` as text):

| `Reason` | When |
|---|---|
| `delivered` | a server took the message |
| `refused` | a server answered with a refusal |
| `session` | the session failed without a reply before the end of data |
| `unconfirmed` | no reply after the end of data (`ErrUnconfirmed`) |
| `paused-signal` | the path is paused after a throttle signal |
| `paused-override` | an override pauses the path (`Override` set) |
| `rate` | the path's rate has no room (`Override` set when an override's rate binds) |
| `route` | `Engine.Route` failed or deferred the item |
| `admit` | `Engine.Admit` failed or deferred the item |
| `dns` | MX or address lookup failed, null MX, no host of the source's family |
| `tls-policy-lookup` | `Engine.TLSPolicy` failed |
| `tls-policy` | the enforced TLS policy names no mail host (`ErrPolicyHosts`) |
| `invalid` | an address or the HELO name cannot go in a command (`ErrAddress`), or the message holds a bare CR (`ErrBareCR`) |
| `destination` | `Engine.Destination` refused every address of the mail hosts (`ErrDestination`) |
| `canceled` | the context ended the attempt |
| `timeout` | no session on the path was free within `AttemptTimeout` (`ErrAttemptTimeout`) |

The values are a contract for stored events: new ones may be added, a
value is never renamed. A
deferred item is due again at `NotBefore` when set; a delivered or bounced
one never again. A session that fails without a reply after the end of
data was sent returns `ErrUnconfirmed`: the server may have accepted the
message, so the Engine does not resend it within the attempt and sets
`Outcome.Uncertain` on the deferral. Retrying it later risks a duplicate,
as any MTA does in that window (RFC 5321 section 6.1); the queue may hold
it for a person instead. Carrier does not deliver exactly once.

An attempt connects to at most `Engine.MaxAddresses` (5) mail host
addresses and opens at most `Engine.MaxSessions` (2) new sessions that
complete the greeting and EHLO, as Postfix's `smtp_mx_address_limit` and
`smtp_mx_session_limit` do; past either it ends deferred with its last
error. A connection refused or a greeting refused does not count as a
session, and neither does a reused one. A domain that publishes dozens
of unreachable hosts therefore holds an item for a few dial timeouts,
not for `AttemptTimeout`.

An attempt waits for a session on its path at most `Engine.AttemptTimeout`
(5 minutes), measured from the start of `Deliver`; past it, the item is
deferred with the reason `timeout` and no `NotBefore`, so the queue's own
backoff decides. A transaction once started is never cut by it, since
cutting after the message was sent makes it uncertain; it runs under the
`Dialer` timeouts instead. A queue's lease must therefore exceed
`AttemptTimeout` plus one transaction (`DataTimeout` and a few
`CommandTimeout`s): with the defaults, more than 9 minutes. Otherwise
another claim may take an item still in flight and deliver it again.

A process can still stall past its lease (a long pause, a partition from
the queue's store). To keep such a claimer from undoing a newer claim,
`Claim` sets `Item.Claim`, a token that changes with each claim of an
item, and the Engine hands it back to `Record`: a deferral whose token
is not the item's current claim changes nothing, while a delivery or a
bounce still ends the item. The token fences the queue only; the
receiving server knows nothing of it, so a stalled claimer that wakes in
the middle of a transaction finishes it, and only the lease bound above
prevents that.

`Run` keeps up to `Engine.Batch` (100) items in flight and claims more
as soon as half of them are done, so a slow item or a slow `Record`
holds only its own place; a claim that comes back short waits
`Interval` (1s).

Fairness between destinations is the queue's: an item waiting for a
session on a busy path (one at its connection limit, or paused down to
one connection by a signal) keeps its place in the batch for up to
`AttemptTimeout`. A claim that returns a backlog for one provider
therefore delays every other provider behind it: with `Batch` 4 and
one path at one connection and 300 ms a message, an item for an idle
path queued behind eight of its items waited 1.8 s instead of a few
milliseconds. `Claim` should cap the items of one provider, domain or
tenant it returns per call (for example a quarter of `max`); carrier
keeps no scheduler of its own and defers nothing for being busy, which
would send items back to the queue and claim them again in a loop. When ctx ends, `Run` stops claiming, waits for the items
in flight to be recorded, then closes the sessions. Ending ctx stops an
item still waiting (for its rate, a session, `Admit`) as `canceled`, but
a transaction whose `DATA` the server answered runs to its reply under
`DataTimeout` (2 minutes): cutting it would leave a message the server
may have accepted recorded as uncertain. A process manager's grace
period on shutdown must therefore exceed `DataTimeout`. `Once` is one claim
of `Batch` items, returned when all are recorded.

`Run` and `Once` call `Record` up to `RecordTries` (3) times for an outcome, each
within `RecordTimeout` (10s), so `Record` must be idempotent: the same
outcome may arrive twice. A delivered or bounced outcome ends the item
even when it arrives after the lease ran out and another claim took the
item, and a deferral recorded after it does not bring the item back.
When every try fails, `Engine.OnRecordError` receives the item and its
outcome, so the caller can keep it (a local spool) and record it later;
otherwise the item is claimed again once its lease runs out, and a
delivered one is delivered twice.

`queuetest.Run` checks an implementation against this contract
(`Harness.Expire`, which ends a claim's lease now, enables the case of a
late delivery):

```go
func TestQueue(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) queuetest.Harness {
		q := newQueue(t) // an empty queue
		return queuetest.Harness{Queue: q, Add: q.add}
	})
}
```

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

- Each item goes to the mail hosts of its domain by preference, each
  address in turn, from the addresses of its `Source`'s family; a failed
  session tries the next address, and a reply to the message decides.
- Destinations: whoever controls a recipient domain chooses its MX
  addresses, so the Engine connects only to the addresses
  `Engine.Destination` allows, `carrier.PublicOnly` when nil. It refuses
  loopback, private (RFC 1918, `fc00::/7`), link-local (cloud metadata
  at 169.254.169.254 included), shared, documentation, reserved and
  multicast addresses, IPv6 prefixes that tunnel to IPv4, and a NAT64
  address of a refused IPv4 address; an IPv4-mapped address is judged
  as IPv4. A refused address is skipped without a connection or a
  shaping signal; when no address is left, the item is deferred with the
  reason `destination` (`ErrDestination`). The check is on the address
  the Engine dials, after the lookup, so DNS rebinding cannot change it.
  To reach a private relay, pass a function that allows it; tests on
  127.0.0.1 pass `carriertest.AnyDestination`.
- Sessions stay open between messages to the same host and address from
  the same `Source.Addr`, up to `MessagesPerSession` (10) each and
  `IdleTimeout` (30s) between them; an idle session past it is closed
  with QUIT on its path's next use or at the next sweep (`Run` once a
  minute, `Paths` and `Snapshot` on each call), whichever comes first,
  so a path used once holds no socket. A refused message (at DATA or after
  it) closes its session; a reused session that the server dropped is
  replaced once.
- `Run` ends with `Close`, which sends QUIT on every idle session and on
  each session in use as its delivery ends, without waiting for it. A
  `Deliver` after `Close` (a direct send during shutdown) still delivers,
  but keeps no session; a new `Run` keeps them again.
- Each path, a `Source.Addr` and a provider, opens at most its adaptive
  limit of sessions; a full pool closes an idle session to another host
  before opening one.
- The provider of an item is the first of `Engine.Providers`
  (`DefaultProviders` when nil) whose MX suffixes match every mail host
  of its domain, so `gmail.com` and a Google Workspace domain share the
  path to `google`. A destination no provider matches is its `Site`, its
  MX hosts sorted and joined by commas, shared by the domains hosted on
  them. `Engine.Provider` can name it instead.
- With `TLSOpportunistic`, a failed handshake is tried once more on the
  same address in clear text.
- A `Route` error defers the item without a session; wrapped by
  `DeferUntil`, it sets `Outcome.NotBefore`, such as the next day for a
  source at its warm-up limit.
- `Engine.TLSPolicy` returns a recipient domain's TLS policy, such as
  its MTA-STS policy (RFC 8461) from the caller's cache. In enforce mode
  only the hosts its MX patterns name receive the item, over
  `TLSRequired`, and an idle session that did not verify is not reused;
  when no host matches, the item is deferred with `ErrPolicyHosts`. In
  testing mode the policy only changes what is reported.
- Each `SessionLog` carries the `Policy` and its `TLSResult`, the result
  type of a TLS report (RFC 8460): `success`, `starttls-not-supported`,
  `certificate-host-mismatch`, `certificate-expired`,
  `certificate-not-trusted` or `validation-failure`. A session that
  ended before STARTTLS, the clear-text retry after a failed handshake
  and a reused session are unreported, so each connection counts once.
- `Item.Force` sends an item through the pause and rate the Engine set on
  its path after a throttle signal, as a test send asks. An Override's
  pause, rate and connection limit still apply: an operator's stop holds.

## Testing

Fuzz targets check what a hostile server or a malformed input can do:
any byte stream as replies never panics and fails as a session
`*Error`; any body either is refused (`ErrBareCR`) or reaches the server
with CRLF lines, every leading dot doubled and the same text once
unstuffed; `MailHosts`, `TLSPolicy.Matches`, `Classify` and `Restore`
keep their invariants. Their seeds run with the tests;
`go test -run '^$' -fuzz '^FuzzWireBody$' -fuzztime 30s .` runs one
longer. Benchmarks (`go test -run '^$' -bench .`) cover one path under
parallel deliveries, `Paths` with many overrides, and the rate bucket.

Package `carriertest` is the harness carrier's own tests run on, for a
program to test what it does with carrier without mail servers, DNS or
waiting:

```go
mx := carriertest.NewMX(t, func(m *carriertest.MX) {
	m.Reply = func(line string) string {
		if strings.HasPrefix(line, "RCPT") {
			return "421 4.7.28 unusual rate"
		}
		return "" // the default reply
	}
})
clk := carriertest.NewClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
var rec carriertest.Recorder
e := &carrier.Engine{
	Queue: q,
	Resolver: carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
		IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
	},
	Dialer:       carrier.Dialer{HELO: "o1.example.org", DialContext: mx.Dial},
	Destination:  carriertest.AnyDestination,
	Clock:        clk,
	OnTransition: rec.Add,
}
```

`MX.Dial` serves each session in memory, so no socket opens;
`MX.Port` serves the same script over TCP on 127.0.0.1 instead.
`Clock.Add` moves time and fires the Engine's waits; `Clock.Waiting`
says when the Engine waits. `MX.Lines`, `Messages`, `Connections` and
`Peak` report what the server saw; `Certificate` issues a test CA and a
server certificate for STARTTLS.

## Shaping

`Classify` reads a failure for its path: the enhanced status code first,
then provider tokens in the reply text (`[TSS04]`, `OFR_999`), so a
reworded reply keeps its class. Each rule names its source: the
receiver's documentation, "practice" (what other MTAs ship) or
"proposal".

| Class | Examples | What the path does |
|---|---|---|
| `throttle` | Gmail `4.7.28`, Yahoo `[TSS04]`, Outlook `4.7.650` | pauses (10 minutes for Gmail, as Google documents; 2 hours for Yahoo and Orange; 1 hour for Outlook), then restarts at one connection |
| `connection` | Outlook `4.7.652`, Orange `OFR004_104`, a 4xx greeting, a refused connect | one fewer connection |
| `deferral` | any other 4xx | one fewer connection once 20 transactions in 5 minutes are at least half deferred |
| `recipient` | `4.2.1`, `4.2.2` | nothing: the limit is the recipient's |
| `authentication` | Gmail `4.7.26` and the like | nothing: SPF, DKIM or DMARC needs fixing |

A path starts at `InitialConnections` (5, as Postfix) under its ceiling
(`Connections`) and adds one connection after as many clean deliveries as
its limit. A paused path opens no session; its items come back deferred
with `ErrPaused` and `Outcome.NotBefore`, the end of the pause, so the
queue does not stack its own backoff on top. A path can also have a message rate (`Engine.Rate`, messages a second,
none by default): a GCRA bucket with a burst of one second. An item waits
for it up to `RateWait` (1s), else comes back deferred with
`ErrRateLimited` and `NotBefore`. A throttle signal halves the rate
(`RateCut`, floor `MinRate`, one a minute) once per pause: the replies
of sessions already in flight when the pause began report the same
event and extend the pause without cutting again, so four sessions
throttled at once leave half the rate, not a sixteenth. Each clean `RampInterval`
(5 minutes) after the pause raises it by `RateStep` (x1.25) back to the
ceiling. The cut and step factors are starting values to calibrate; no
receiver documents them.

`Engine.Override` lowers the connections or rate of the paths it names,
or pauses them, with a required reason and actor, until a time at most
`MaxOverride` (24 hours) away; it never raises a limit. It names one
path (`Source` and `Provider`), every provider of one source (no
`Provider`), every source to one provider (no `Source`) or every path
(neither), and holds paths first used after it too. A `Provider` must be
one of the Engine's providers or a path it has used, else
`ErrUnknownPath`, so a misspelled name fails instead of pausing nothing.
A rate must be a finite number of at least `MinRate`; a pause stops a
path instead. `CancelOverride(id, actor, reason)` ends one with who and
why, `Overrides` lists them. These are the writes an operator or an
agent makes. An override with a `Key` is idempotent: the same request
again returns the override in force and changes nothing, and the same
`Key` with new fields changes it under its ID, so a retried request
makes one override. `SetOverrides(actor, list)` takes the full list of
keyed overrides from the caller's store, refuses it whole when one
entry is invalid, and adds, changes and cancels (as `actor`) to match,
so every node applies the same list.

`PreviewOverride(o)` answers "what would this do" before anyone does
it, and changes nothing: no override, no transition, no path state. It
returns the error `Override` would return, or the `PathStatus` of each
path the Engine has used that `o` would hold, as of now, with `o` in
force (in place of the override its `Key` names, under that ID; else
under `PreviewID`). The statuses show the effective limits and what
binds them (`LimitBy`, `RateBy`), the restrictions that stay (a signal's
pause in `SignalUntil`, other overrides) and when `o` ends. They are the
state the Engine would apply, not a forecast of deliveries; a path first
used later is not listed, though `o` would hold it. An agent can show
the preview to a person and apply the same `o` on approval.

`Engine.Paths` returns each path's state, connection limit and ceiling,
rate and rate ceiling, open and idle sessions, pause end, last signal and
overrides, and enough to predict what comes next: the end of the
signal's pause (`SignalUntil`) apart from the override's
(`OverrideUntil`, `PauseOverride`), so cancelling an override shows
whether the path resumes; what sets the limit and the rate (`LimitBy`,
`RateBy`: `ceiling`, `controller` or `override`, with the override's ID);
the controller's own limit and rate (`Learned`, `LearnedRate`); and when
they recover (`CleanToRaise` deliveries, `NextRateStep`). `OnTransition` receives each change with the limits before and
after, its `Cause`, the signal, and the actor, override and reason
behind it, for events and reports. Every override set, changed,
cancelled or expired is a `Transition` on each path it holds, even when
no limit moves, so an audit log built from `OnTransition` misses none:

| `Cause` | When | Actor |
|---|---|---|
| `signal` | a signal lowered the limit or rate, or paused the path | none |
| `ramp` | clean deliveries raised the limit, or a clean interval the rate | none |
| `pause-ended` | a pause from a signal ended | none |
| `override-set` | an override was added | the override's |
| `override-changed` | a keyed override got new fields | the override's |
| `override-cancelled` | an override was cancelled | the canceller's |
| `override-expired` | an override reached its end | the override's |
| `path-pruned` | the path was forgotten after `PathTTL` unused | none |

The values are a contract for stored events: new ones may be added, a
value is never renamed.

A path unused for `Engine.PathTTL` (default 24 hours), with no session,
signal pause or override, is forgotten: `Paths` and `Snapshot` leave it
out, a `path-pruned` transition goes back to the starting limits, and
its next use starts at `InitialConnections`. `Run` sweeps at most once a
minute, `Paths` and `Snapshot` on each call, so memory and the snapshot
stay bounded by the paths in use, not by every MX set ever seen.

`Engine.Clock` (`Now` and `After`) is the time the Engine shapes by:
limits, pauses, overrides, `AttemptTimeout`, and its waits for a rate, a
session, `Interval` and the pause between `Record` retries (100 ms, then
400 ms); session I/O deadlines and `RecordTimeout` stay on the system
clock.
`Engine.Rand` orders mail hosts of equal preference and makes override
IDs. A seeded `Rand` with a fake `Clock` replays a scenario (throttle,
pause, ramp, override) with the same transitions and IDs, without
waiting in real time.

The limits live in the Engine's process: two Engines sending from the same
address each apply their own, so a router gives each source address one
owner. What has to be shared between Engines (a budget per provider
across the instance, a hold on a sending domain) goes in
`Engine.Admit(ctx, source, provider, item)`, which the caller backs with
its own store: the Engine asks it once the item's path is known and the
path's own pause and rate let the item go, before any address lookup or
session. An error defers the item with the reason `admit` and gives the
path's rate back; `DeferUntil` sets its `NotBefore`. Nil asks nothing. Scheduling of deferred items, retries and
expiry belong to the `Queue`, and so does a signal with `ScopeDomain`
(Gmail naming the sending DKIM domain): `Outcome.Signal` hands it over,
and only the queue can hold that domain's items on every path and node.

`Engine.Snapshot` returns a `Snapshot` that encodes to JSON: its
`Version` (`SnapshotVersion`) and `At`, what each path has learned
(connection limit, pause and last signal, rate and its ramp) as
`PathState` values, and the overrides in force. `Restore` hands it to a
new Engine, so a restart keeps a pause and its backoff. It
refuses another version (`ErrSnapshotVersion`) whole and returns a
`RestoreNote` for each change it makes: a pause clamped to
`MaxSignalPause` (2 hours, the longest rule pause) from now, a negative
limit or a rate that is not a finite number started anew, an override
`Engine.Override` would refuse (one that ends more than `MaxOverride`
away, has no reason or actor) or whose `Key` an earlier one has. Limits
are clamped to the current ceilings when used. With `At` set, `Restore`
emits the `Transition`s of what changed while the node was down, as if
it had run: a pause that ended, an override that expired (with its actor
and ID), a rate step; a consumer that keeps path state from events does
not show a path paused after its pause ended. When several changes land
at once, the first expired override's transition carries the change of
limits. A snapshot without `At`, or taken after now, emits none.
`OnTransition` is a moment worth storing a snapshot.

`Restore` may also run on an Engine that is already sending: it
replaces the state of each path in the snapshot, leaves every other path
and its sessions alone, and adds the snapshot's overrides to those in
force, keeping one in force with the same ID or `Key` (a different ID
with the same `Key` is a `RestoreNote`). `SnapshotSource(addr)` is the
snapshot of one source address: its paths and the overrides that name
it, not those of every source, which each node already has from
`SetOverrides`. A source moves from node A to node B in this order, so
the address never sends from two nodes with two sets of limits:

1. The router stops giving A items from the address.
2. A finishes the items in flight from it; `Paths` shows `Open` 0 for
   its paths once the idle sessions time out (`IdleTimeout`).
3. A calls `SnapshotSource(addr)`; the caller stores it.
4. B calls `Restore` with it, while running.
5. The router gives B the address.

With `At` set, B reports what changed in between (a pause that ended)
as transitions.

## Providers

`DefaultProviders`, ceilings per source address (suffixes checked with
`dig MX` on 2026-12-02):

| Provider | MX suffixes | Connections | Messages per session | Source |
|---|---|---|---|---|
| `google` | `.google.com`, `.googlemail.com` | 5 | 50 | practice (KumoMTA) |
| `yahoo` (AOL too) | `.yahoodns.net` | 10 | 20 | practice (KumoMTA) |
| `outlook` | `.olc.protection.outlook.com` | 5 | 50 | practice (KumoMTA) |
| `microsoft365` | `.mail.protection.outlook.com`, `.mx.microsoft` | 5 | 50 | practice (KumoMTA) |
| `icloud` | `.icloud.com` | 10 | 5 | practice (KumoMTA) |
| `comcast` | `.comcast.net` | 25 | 1000 | [Xfinity](https://www.xfinity.com/support/articles/email-errors) |
| `gmx` (WEB.DE too) | `.gmx.net`, `.web.de` | 4 | 20 | practice (KumoMTA) |
| `orange` | `.orange.fr` | 2 | 100 | practice (KumoMTA) |

None sets a rate. A path's ceilings come from `Engine.Connections` and
`Engine.Rate` when they return more than 0, else from its provider, else
`DefaultConnections` and no rate; `MessagesPerSession` from its provider,
else `Engine.MessagesPerSession`.

## Status

Before 1.0. Planned next: DANE (TLSA) policies.

## License

Apache-2.0.
