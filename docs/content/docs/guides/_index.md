---
title: Guides
weight: 4
description: Pick and implement a queue, run several nodes, test without mail servers, and move from Postfix or KumoMTA.
---

{{< cards >}}
  {{< card link="spool-queue" title="Spool queue" subtitle="A durable queue in a local directory, no database." >}}
  {{< card link="postgres-queue" title="PostgreSQL queue" subtitle="sqlqueue, its table and recording in your transaction." >}}
  {{< card link="implementing-a-queue" title="Implementing a queue" subtitle="Claims, leases, recording, fairness and shutdown." >}}
  {{< card link="several-nodes" title="Running several nodes" subtitle="One owner per address, snapshots and handover." >}}
  {{< card link="testing" title="Testing" subtitle="A scripted SMTP server, a map resolver and a fake clock." >}}
  {{< card link="coming-from-postfix-or-kumomta" title="Coming from Postfix or KumoMTA" subtitle="Their queues, transports, shaping and operations in carrier." >}}
{{< /cards >}}
