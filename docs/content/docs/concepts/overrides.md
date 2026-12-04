---
title: Overrides and path state
weight: 5
description: How an operator or an agent lowers or pauses a path, previews the change, and reads each path's state and transitions.
---

## Overrides

`Engine.Override` lowers the connections or rate of the paths it names,
or pauses them, with a required reason and actor, until a time at most
`MaxOverride` (24 hours) away; it never raises a limit. It names one
path (`Source` and `Provider`), every provider of one source (no
`Provider`), every source to one provider (no `Source`) or every path
(neither), and holds paths first used after it too. A `Provider` must be
one of the Engine's providers or a path it has used, else
`ErrUnknownPath`, so a misspelled name fails instead of pausing nothing.
A rate must be a finite number of at least `MinRate`; a pause stops a
path instead.

`CancelOverride(id, actor, reason)` ends one with who and why;
`Overrides` lists them. An override with a `Key` is idempotent: the same
request again returns the override in force and changes nothing, and the
same `Key` with new fields changes it under its ID, so a retried request
makes one override. `SetOverrides(actor, list)` takes the full list of
keyed overrides from the caller's store, refuses it whole when one entry
is invalid, and adds, changes and cancels (as `actor`) to match, so
every node applies the same list.

## Preview

`PreviewOverride(o)` answers "what would this do" before anyone does it,
and changes nothing: no override, no transition, no path state. It
returns the error `Override` would return, or the `PathStatus` of each
path the Engine has used that `o` would hold, or that the override its
`Key` names holds now, as of now, with `o` in
force (in place of the override its `Key` names, under that ID; else
under `PreviewID`). The statuses show the effective limits and what
binds them (`LimitBy`, `RateBy`), the restrictions that stay (a signal's
pause in `SignalUntil`, other overrides) and when `o` ends. They are the
state the Engine would apply, not a forecast of deliveries; a path first
used later is not listed, though `o` would hold it. An agent can show
the preview to a person and apply the same `o` on approval. A concurrent
`Override`, `CancelOverride` or `SetOverrides` lands wholly before or
after a preview, never in the middle of one.

## Path state

`Engine.Paths` returns each path's state, connection limit and ceiling,
rate and rate ceiling, open and idle sessions, pause end, last signal and
overrides, and enough to predict what comes next:

- the end of the signal's pause (`SignalUntil`) apart from the
  override's (`OverrideUntil`, `PauseOverride`), so cancelling an
  override shows whether the path resumes;
- what sets the limit and the rate (`LimitBy`, `RateBy`: `ceiling`,
  `controller` or `override`, with the override's ID; `RateBy` is empty
  when the path has no rate);
- the controller's own limit and rate (`Learned`, `LearnedRate`);
- when they recover (`CleanToRaise` deliveries, `NextRateStep`).

## Transitions

`OnTransition` receives each change with the limits before and after,
its `Cause`, the signal, and the actor, override and reason behind it,
for events and reports. Every override set, changed, cancelled or
expired is a `Transition` on each path it holds that the Engine has
used, even when no limit moves; an expiry is emitted at the path's next
use or `Paths` call. An override on a path not used yet emits none, so
an audit log also records the `Override`, `SetOverrides` and
`CancelOverride` calls:

| `Cause` | When | Actor |
|---|---|---|
| `signal` | a signal lowered the limit or rate, or paused the path | none |
| `ramp` | clean deliveries raised the limit, a clean interval the rate, or a ceiling changed | none |
| `pause-ended` | a pause from a signal ended | none |
| `override-set` | an override was added | the override's |
| `override-changed` | a keyed override got new fields | the override's |
| `override-cancelled` | an override was cancelled | the canceller's |
| `override-expired` | an override reached its end | the override's |
| `path-pruned` | the path was forgotten after `PathTTL` unused | none |

The values are a contract for stored events: new ones may be added, a
value is never renamed.
