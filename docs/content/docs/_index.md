---
title: Introduction
weight: 1
description: What carrier delivers, what it leaves to the program that embeds it, and who it is for.
---

A mail transfer agent takes a message from its queue to the server that
receives mail for the recipient's domain. Postfix, KumoMTA and PowerMTA
do that as servers you deploy and configure. carrier is that delivery
engine as a Go library: the queue, the storage, the API and the sending
policy stay in your program and your database.

| Question | Where |
|---|---|
| Where does this message go? | `MailHosts`, then each address in turn ([Attempts](concepts/attempts/)) |
| Did it arrive, and if not, why? | `Outcome.Status` and `Outcome.Reason` ([Outcomes](concepts/outcomes/)) |
| Will Gmail throttle this address? | The path's limits, cut on throttle replies ([Shaping](concepts/shaping/)) |
| How do I slow a provider down now? | `Engine.Override`, after `PreviewOverride` ([Overrides](concepts/overrides/)) |
| What does my queue have to do? | `Claim` and `Record` ([Implementing a queue](guides/implementing-a-queue/)) |

## Who it is for

Teams that build a sending platform or an MTA in Go and want delivery
they can read, test and run inside their own process.

## What carrier does not do

The Engine does not accept mail, store or schedule the queue, sign DKIM,
read bounces or DMARC reports, or coordinate nodes; the queue is yours,
or one of `memqueue`, `spoolqueue` and `sqlqueue`. The root module
depends on the standard library and
[bounce](https://github.com/afluem/bounce) only: no database, no Redis,
no coordinator; `sqlqueue`, its own module, adds PostgreSQL. Under a fake clock and a seeded
random source a run replays with the same results.

{{< cards >}}
  {{< card link="quickstart" title="Quickstart" icon="lightning-bolt" subtitle="Run an Engine on your queue." >}}
  {{< card link="project/guarantees" title="Guarantees and limits" icon="shield-check" subtitle="What carrier promises, and what it does not." >}}
{{< /cards >}}
