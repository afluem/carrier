---
title: Shaping
weight: 4
description: How each path adapts its connections and rate to what the provider replies.
---

A path is one sending address (`Source.Addr`) and one mailbox provider.
Each path has a connection limit and an optional message rate, adapted
to the provider's replies.

## Classes

`Classify` reads a failure for its path with an ordered list of rules,
each matching an enhanced status code or a provider token in the reply
text (`[TSS04]`, `OFR_999`); the first rule that matches decides, so a
reworded reply keeps its class. The codes are read as Google uses them,
whichever server sends them. Each rule names its source: the
receiver's documentation, "practice" (what other MTAs ship) or
"proposal".

| Class | Examples | What the path does |
|---|---|---|
| `throttle` | Gmail `4.7.28`, Yahoo `[TSS04]`, Outlook `4.7.650`, `RP-001` and `RP-002` | pauses (10 minutes for Gmail, as Google documents; 2 hours for Yahoo and Orange; 1 hour for Outlook), then restarts at one connection |
| `connection` | Outlook `4.7.652` and [`RP-003`](https://substrate.office.com/ip-domain-management-snds/postmaster/troubleshooting), Orange `OFR002_104`, a 4xx greeting, a refused connect | one fewer connection |
| `deferral` | any other 4xx reply after EHLO | one fewer connection once 20 transactions in 5 minutes are at least half deferred |
| `recipient` | `4.2.1`, `4.2.2` | nothing: the limit is the recipient's |
| `authentication` | Gmail `4.7.26` and the like | nothing: SPF, DKIM, DMARC or TLS needs fixing |

## Connections

A path starts at `InitialConnections` (5, as Postfix) under its ceiling
(`Connections`) and adds one connection after as many clean deliveries
as its limit. A paused path opens no session; its items come back
deferred with `ErrPaused` and `Outcome.NotBefore`, the end of the pause,
so the queue does not stack its own backoff on top.

## Rate

A path can also have a message rate (`Engine.Rate`, messages a second,
none by default): a GCRA bucket with a burst of one second. An item
waits for it up to `RateWait` (1s), else comes back deferred with
`ErrRateLimited` and `NotBefore`. A throttle signal halves the rate
(`RateCut`, floor `MinRate`, one a minute) once per pause: the replies
of sessions already in flight when the pause began report the same
event and extend the pause without cutting again, so four sessions
throttled at once leave half the rate, not a sixteenth. Each clean
`RampInterval` (5 minutes) after the pause raises it by `RateStep`
(x1.25) back to the ceiling. The cut and step factors are starting
values to calibrate; no receiver documents them.

The ceilings of each provider are in [Providers](../../reference/providers/).

## Unused paths

A path unused for `Engine.PathTTL` (default 24 hours), with no session,
signal pause or override, is forgotten: `Paths` and `Snapshot` leave it
out, a `path-pruned` transition goes back to the starting limits, and
its next use starts at `InitialConnections`. `Run` and `Once` sweep at most once
a minute, `Paths` and `Snapshot` on each call, so memory and the snapshot
stay bounded by the paths in use, not by every MX set ever seen.

## Time and replay

`Engine.Clock` (`Now` and `After`) is the time the Engine shapes by:
limits, pauses, overrides, `AttemptTimeout`, and its waits for a rate, a
session, `Interval` and the pause between `Record` retries (100 ms, then
400 ms); session I/O deadlines and `RecordTimeout` stay on the system
clock. `Engine.Rand` orders mail hosts of equal preference and makes
override IDs. A seeded `Rand` with a fake `Clock` replays a scenario
(throttle, pause, ramp, override) with the same transitions and IDs,
without waiting in real time.
