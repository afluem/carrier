---
title: carrier
layout: hextra-home
description: Outbound SMTP delivery for Go, shaped to what each mailbox provider accepts.
---

<section class="af-hero not-prose">
<div>
<span class="af-eyebrow">Open source - Go library - Apache-2.0</span>
<h1 class="af-display">Deliver mail<br><em>from your own code.</em></h1>
<p class="af-lead">carrier is the delivery engine of a mail transfer agent as a Go library. It takes each message from your queue to the receiving server over reused SMTP sessions, keeps every sending address inside what the provider accepts, and tells you why each attempt ended.</p>
<div class="af-actions">
<a class="af-button af-button--primary" href="docs/quickstart/">Quickstart</a>
<a class="af-button" href="https://github.com/afluem/carrier">View on GitHub</a>
</div>
{{< install command="go get github.com/afluem/carrier" >}}
</div>
</section>

<div class="hx:mt-16"></div>

<section class="not-prose">
<span class="af-eyebrow">Three attempts from 192.0.2.1</span>
<h2 class="af-title">A throttle is not a bounce.</h2>
<p class="af-lead">Each outcome says what happened and what the path does next.</p>

{{< receipt title="Outcomes" target="192.0.2.1" >}}
google  ana@example.com
  <span class="af-ok">delivered</span> <span class="af-dim">250 2.0.0 OK</span>

google  bia@example.com
  <span class="af-warn">deferred</span> <span class="af-dim">refused: 421 4.7.28, path paused 10 minutes</span>

yahoo  caio@example.net
  <span class="af-fail">bounced</span> <span class="af-dim">refused: 550 5.1.1 user unknown</span>
{{< /receipt >}}

</section>

<div class="hx:mt-16"></div>

{{< hextra/feature-grid >}}
  {{< hextra/feature-card
    title="Your queue, your database"
    subtitle="Two methods, Claim and Record, with contract tests. carrier keeps no storage and needs no Redis or coordinator."
  >}}
  {{< hextra/feature-card
    title="Shaped per provider"
    subtitle="Sessions and rate per sending address and provider, cut on Gmail, Yahoo and Outlook throttle replies and raised back as deliveries go clean."
  >}}
  {{< hextra/feature-card
    title="Every attempt explained"
    subtitle="A stable Reason, the reply classified by bounce, and the session trace, on every outcome."
  >}}
  {{< hextra/feature-card
    title="Operators and agents, with a preview"
    subtitle="Overrides lower or pause paths with an actor, a reason and an end. PreviewOverride shows the effect first; every change is a transition."
  >}}
  {{< hextra/feature-card
    title="Safe against hostile servers"
    subtitle="Replies capped at 64 KiB, bare CR refused, private networks refused by default, MTA-STS enforced."
  >}}
  {{< hextra/feature-card
    title="Deterministic tests"
    subtitle="A scripted SMTP server, a map resolver and a fake clock replay a throttle, a pause and a ramp without waiting."
  >}}
{{< /hextra/feature-grid >}}

<div class="hx:mt-16"></div>

<div class="hx:w-full">

{{< cards cols="3" >}}
  {{< card link="docs/quickstart" title="Quickstart" icon="lightning-bolt" subtitle="Run an Engine on your queue." >}}
  {{< card link="docs/concepts/shaping" title="Shaping" icon="academic-cap" subtitle="How a path adapts to its provider." >}}
  {{< card link="docs/guides/implementing-a-queue" title="Implementing a queue" icon="shield-check" subtitle="Claims, leases and recording." >}}
{{< /cards >}}

</div>
