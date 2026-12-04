---
title: Running several nodes
weight: 4
description: One owner per sending address, shared budgets through Admit, and moving an address between nodes.
---

## Ownership

The limits live in the Engine's process: two Engines sending from the
same address each apply their own, so a router gives each source address
one owner. What has to be shared between Engines (a budget per provider
across the instance, a hold on a sending domain) goes in
`Engine.Admit(ctx, source, provider, item)`, which the caller backs with
its own store: the Engine asks it once the item's path is known and the
path's own pause and rate let the item go, before any address lookup or
session. An error defers the item with the reason `admit` and gives the
path's rate back; `DeferUntil` sets its `NotBefore`. Nil asks nothing.
Scheduling of deferred items, retries and expiry belong to the `Queue`.

## Snapshots

`Engine.Snapshot` returns a `Snapshot` that encodes to JSON: its
`Version` (`SnapshotVersion`) and `At`, what each path has learned
(connection limit, pause and last signal, rate and its ramp) as
`PathState` values, and the overrides in force. `Restore` hands it to a
new Engine, so a restart keeps a pause, the connection limit and the cut rate that
came with it.

`Restore` refuses another version (`ErrSnapshotVersion`) whole, such as
a version 1 snapshot, whose `PathState` named `SignalUntil` `Until` and
`RateSince` `RateStep`; the path then learns again from its first
deliveries. It returns a `RestoreNote` for each change it makes: a pause clamped to
`MaxSignalPause` (2 hours, the longest rule pause) from now, a negative
limit or clean count, or a rate that is negative or not a finite number,
started anew, an override `Engine.Override` would refuse for its fields
(one that ends more than `MaxOverride` away, has no reason or actor; an
unknown `Provider` is kept) or whose `Key` an earlier one has. Limits
are clamped to the current ceilings when used.

With `At` set, `Restore` emits the `Transition`s of what changed while
the node was down, as if it had run: a pause that ended, an override
that expired (with its actor and ID), a rate step; a consumer that keeps
path state from events does not show a path paused after its pause
ended. When several changes land at once, the first expired override's
transition carries the change of limits. A snapshot without `At`, or
taken after now, emits none. `OnTransition` is a moment worth storing a
snapshot.

## Moving an address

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
