---
title: Outcomes
weight: 2
description: What every attempt returns, and the Reason values a stored event can hold.
---

Every attempt ends in one `Outcome`, which the Engine hands to
`Queue.Record`: delivered, bounced or deferred, with every session's
trace, `NotBefore` and the shaping `Signal`. Each `Outcome` also names
the `Provider` of its path, the `Reason` it came to its status and the
`Override` that held it, if one did, and encodes to JSON with the
cause's message (`Error` keeps `Err` as text).

## Reasons

| `Reason` | When |
|---|---|
| `delivered` | a server took the message |
| `refused` | a server answered with a refusal, or `Send` refused the message itself with a reply code (`ErrTooLarge`, `ErrSMTPUTF8`) |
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
| `expired` | the queue gave up on an item still deferred after its maximum age and recorded it as bounced (`GiveUpAfter` of `spoolqueue` and `sqlqueue`); the Engine never sets it |

The values are a contract for stored events: new ones may be added, a
value is never renamed.

## Status

A deferred item is due again at `NotBefore` when set; a delivered or
bounced one never again. `delivered` means a server took the message for
at least one recipient: `Result.Refused` lists the others, and those
refused for now are the caller's to queue again.

## Uncertain outcomes

A session that fails without a reply after the end of data was sent
returns `ErrUnconfirmed`: the server may have accepted the message, so
the Engine does not resend it within the attempt and sets
`Outcome.Uncertain` on the deferral. Retrying it later risks a
duplicate, as any MTA does in that window (RFC 5321 section 6.1); the
queue may hold it for a person instead. carrier does not deliver exactly
once.
