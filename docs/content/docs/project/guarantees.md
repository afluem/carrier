---
title: Guarantees and limits
weight: 1
description: What carrier promises about loss, duplicates, shutdown, hostile servers and limits, and what it leaves to you.
---

## What carrier promises

- No outcome is dropped silently: each attempt is recorded, and a
  `Record` that keeps failing goes to `OnRecordError`.
- Shutdown never cuts a transaction whose `DATA` the server answered; it
  runs to its reply, with `DataTimeout` (2 minutes) for the message and
  again for the reply.
- A hostile receiving server cannot grow memory past `MaxReply`
  (64 KiB) per reply, receive a smuggled second message (a bare CR is
  refused), or pull connections to private networks (non-public
  addresses are refused by default).
- One attempt dials at most `MaxAddresses` addresses and opens at most
  `MaxSessions` new sessions.
- Automation and operators only lower limits, never above the ceilings
  you set. Each override carries an actor, a reason and an end, and
  every change is a `Transition`.
- The string values that land in stored outcomes, transitions and
  snapshots are contracts: `Outcome.Reason`, `Transition.Cause`,
  `Bound`, `Class`, `Scope`, `State`, `NoteKind` and `Signal.Rule`.
  New values may appear, none is renamed.

## What it does not promise

- Exactly once: a connection lost after the end of data leaves the
  outcome `Uncertain`, and a retry may deliver twice, as with any MTA.
- Limits across processes: each Engine applies its own. Give each
  sending address one owner; share budgets through `Engine.Admit`
  ([Running several nodes](../../guides/several-nodes/)).
- Fairness between destinations: the order `Queue.Claim` returns items
  decides it ([Batches and fairness](../../guides/implementing-a-queue/#batches-and-fairness)).
- DANE (TLSA) policies: planned, not yet supported.

The API may change between minor versions before 1.0.
