---
title: Security
weight: 2
description: How to report a vulnerability and what is in scope.
---

Please report vulnerabilities privately: open the repository's Security
tab on GitHub and choose Report a vulnerability. A private report lets a
fix ship before the details are public.

In scope:

- a receiving server or a DNS answer that makes carrier panic, grow
  memory without bound, or hold a goroutine or socket past its timeouts;
- a message or address that injects an SMTP command or a second message;
- a connection to an address `Engine.Destination` refuses;
- a message sent in clear text or to an unlisted host under an enforced
  TLS policy;
- a limit or override raised above its ceiling, or an override applied
  without its actor and reason.

The full policy is in
[SECURITY.md](https://github.com/afluem/carrier/blob/main/.github/SECURITY.md).
