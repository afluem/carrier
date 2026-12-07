---
title: Go API
weight: 1
description: The public API of carrier, memqueue, spoolqueue, sqlqueue, carriertest and queuetest.
---

The full documentation is on
[pkg.go.dev](https://pkg.go.dev/github.com/afluem/carrier).

## carrier

| Symbol | Purpose |
|---|---|
| `Engine` | Claims items from a `Queue`, delivers them and records each outcome: `Run`, `Once`, `Deliver`, `Close` |
| `Queue`, `Item`, `Item.Check`, `Outcome`, `Status`, `Reason` | The queue contract, what makes an item deliverable and what each attempt returns |
| `Engine.Paths`, `PathStatus`, `State`, `Bound` | The state of each path |
| `Engine.Override`, `PreviewOverride`, `SetOverrides`, `CancelOverride`, `Overrides`, `Override` | Lower or pause paths, with an actor, a reason and an end |
| `Transition`, `Cause` | Each change of a path, for `OnTransition` |
| `Engine.Snapshot`, `SnapshotSource`, `Restore`, `Snapshot`, `PathState`, `RestoreNote` | Keep path state across restarts and nodes |
| `Classify`, `Signal`, `Class`, `Scope` | What a failure says about its path |
| `Provider`, `DefaultProviders()`, `ProviderOf`, `Site` | Mailbox providers by MX suffix |
| `MailHosts`, `Resolver` | The mail hosts of a domain |
| `Dialer`, `Session`, `Message`, `Result`, `Refusal`, `TLSMode`, `TLSState`, `Verify` | One SMTP session |
| `TLSPolicy`, `PolicyType`, `TLSResult` | MTA-STS enforcement and TLS report results |
| `PublicOnly` | The default destination policy |
| `Source`, `DeferUntil`, `Clock` | Routing, deferral and time |
| `Error`, `Reply`, `Refuse` | Every failure, with its stage and classified reply |

## Errors

Sentinel values for `errors.Is`. A delivery failure wraps one in an
`*Error` with its stage: `ErrAddress`, `ErrBareCR`, `ErrTooLarge`, `ErrSMTPUTF8`,
`ErrNoStartTLS`, `ErrTLSHandshake`, `ErrReplyTooLarge`, `ErrClosed`,
`ErrUnconfirmed`, `ErrPolicyHosts`, `ErrDestination`, `ErrPaused`,
`ErrRateLimited`, `ErrAttemptTimeout`, `ErrItem`, `ErrBusy`. `Item.Check` and the `Add`
of `memqueue` and `spoolqueue` return `ErrItem`; `Run` and `Once` return
`ErrNoQueue`, or `ErrAddress` for a `Dialer.HELO` that cannot go in EHLO. `Engine.Override`,
`PreviewOverride` and `SetOverrides` return `ErrUnknownPath`; `Restore` returns `ErrSnapshotVersion`.

## memqueue

- `memqueue.Queue`: a `carrier.Queue` in memory, for development, tests
  and examples. `Add` stores an item, or refuses it with
  `carrier.ErrItem`, `Len` counts them; `Lease`,
  `Backoff`, `PerDomain` and `Now` tune it; `OnRecord` receives each
  outcome. Not durable.

## spoolqueue

- `spoolqueue.Open`, `Queue`: a durable `carrier.Queue` in a local
  directory ([Spool queue](../../guides/spool-queue/)). `Add` stores an
  item, or refuses it with `carrier.ErrItem`, `Len` counts them, `Close` waits for the calls under way and
  releases the directory, after which `Add`, `Claim` and `Record` return
  `ErrClosed`; `Lease`,
  `PerDomain`, `Backoff`, `GiveUpAfter` and `Now` tune it; `OnRecord`
  receives each outcome once it is on disk.
- `ErrLocked`, `ErrClosed`, `FormatVersion`.

## sqlqueue

A separate module, `github.com/afluem/carrier/sqlqueue`
([PostgreSQL queue](../../guides/postgres-queue/)).

- `sqlqueue.Queue`: a `carrier.Queue` on PostgreSQL. `Add` and `AddTx`
  store an item, without `Item.Check`: the Engine bounces one that
  fails it; `Lease`, `PerDomain`, `Backoff`, `GiveUpAfter` and
  `Now` tune it (without `Now`, due times, leases and ages follow the
  database's `now()`, one clock for every node); `OnRecord` runs in the
  recording transaction.
- `sqlqueue.Migrate`, `SchemaVersion`, `ErrSchemaVersion`: the table and
  its version.

## carriertest and queuetest

- `carriertest.NewMX`: a scripted SMTP server, in memory (`MX.Dial`) or
  on 127.0.0.1 (`MX.Port`); `StartMX` starts one without a
  `testing.TB`, for an example or a dry run.
- `carriertest.Resolver`, `NotFound`: a resolver from maps.
- `carriertest.NewClock`: a fake `Clock`.
- `carriertest.Recorder`: an `OnTransition` that keeps transitions.
- `carriertest.Certificate`: a test CA and server certificate.
- `carriertest.AnyDestination`: a destination policy that allows
  every address, 127.0.0.1 included.
- `queuetest.Run`: the contract tests for any `Queue`.
