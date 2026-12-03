---
title: Providers
weight: 2
description: DefaultProviders - MX suffixes, connection ceilings and messages per session, with their sources.
---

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
