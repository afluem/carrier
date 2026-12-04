package carrier

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// SnapshotVersion is the Version of the Snapshot this package writes and
// restores; it changes when a field changes meaning or name. Version 2
// renamed PathState.Until to SignalUntil and RateStep to RateSince.
const SnapshotVersion = 2

// ErrSnapshotVersion: Restore got a Snapshot of another version, which it
// cannot read safely.
var ErrSnapshotVersion = errors.New("carrier: unknown snapshot version")

// Snapshot is what an Engine has learned and been told, enough for
// another Engine to go on from it: the state of each path and the
// overrides in force, taken At a time. It encodes to JSON.
type Snapshot struct {
	Version   int
	At        time.Time
	Paths     []PathState
	Overrides []Override
}

// NoteKind is what Restore changed in a Snapshot. The values are a contract
// for stored events: a new one may be added, a value is never renamed.
type NoteKind string

// What Restore changes.
const (
	// NotePauseClamped: a pause ended later than the longest pause a
	// signal sets (MaxSignalPause) from now, and now ends there.
	NotePauseClamped NoteKind = "pause-clamped"
	// NoteLimitReset: a negative connection limit or clean count starts
	// anew.
	NoteLimitReset NoteKind = "limit-reset"
	// NoteRateReset: a rate that is not a finite number of at least 0
	// starts at its ceiling.
	NoteRateReset NoteKind = "rate-reset"
	// NoteOverrideDropped: the override fails a check of Engine.Override
	// other than the known Provider (reason, actor, effect, rate, end),
	// or an earlier one has its Key.
	NoteOverrideDropped NoteKind = "override-dropped"
)

// RestoreNote is one change Restore made to the Snapshot it got: the
// path, or the override by ID, and why.
type RestoreNote struct {
	Kind     NoteKind
	Source   netip.Addr
	Provider string
	Override string
	Reason   string
}

// MaxSignalPause is the longest pause a shaping rule sets.
const MaxSignalPause = 2 * time.Hour

// PathState is what a path has learned: its connection limit, pause and
// last signal, and its rate. Sessions and the deferral window are not
// part of it.
type PathState struct {
	Source   netip.Addr
	Provider string
	// Limit is the adaptive connection limit; 0 starts the path anew.
	Limit int
	// Clean counts deliveries since the limit last rose.
	Clean int
	// SignalUntil is the end of a pause from a signal, zero when none.
	SignalUntil time.Time
	Last        Signal
	// Rate is the adaptive rate (messages a second); 0 starts at the
	// ceiling. RateSince is when its current clean interval began.
	Rate      float64
	RateSince time.Time
}

// Snapshot returns the state of every path not forgotten (PathTTL),
// ordered by source address and provider, and the overrides in force,
// ordered by end, for the caller to store; OnTransition is a moment worth storing it. Restore hands it
// to an Engine after a restart.
func (e *Engine) Snapshot() Snapshot {
	return e.snapshot(func(netip.Addr) bool { return true })
}

// SnapshotSource is Snapshot of the paths that leave from source and of
// the overrides that name it (not those of every source, unless source
// is the zero Addr, which is how they are stored), for a source that
// moves to another Engine.
func (e *Engine) SnapshotSource(source netip.Addr) Snapshot {
	return e.snapshot(func(a netip.Addr) bool { return a == source })
}

func (e *Engine) snapshot(keep func(netip.Addr) bool) Snapshot {
	e.sweep(true)
	overrides := slices.DeleteFunc(e.Overrides(), func(o Override) bool { return !keep(o.Source) })
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]PathState, 0, len(e.pools))
	for k, p := range e.pools {
		if !keep(k.source) {
			continue
		}
		out = append(out, PathState{
			Source: k.source, Provider: k.provider,
			Limit: p.ctl.limit, Clean: p.ctl.clean, SignalUntil: p.ctl.until, Last: p.ctl.last,
			Rate: p.rate.rate, RateSince: p.rate.step,
		})
	}
	slices.SortFunc(out, func(a, b PathState) int {
		if c := a.Source.Compare(b.Source); c != 0 {
			return c
		}
		return strings.Compare(a.Provider, b.Provider)
	})
	return Snapshot{Version: SnapshotVersion, At: e.now(), Paths: out, Overrides: overrides}
}

// Restore sets the learned state of each path in s, as Snapshot returned
// it, and its overrides. It refuses a Snapshot of another Version
// (ErrSnapshotVersion) and restores nothing then. It clamps a pause to
// MaxSignalPause from now, starts a negative limit or clean count anew
// and a rate that is negative or not a finite number at its ceiling, and
// drops an override Engine.Override would refuse now (one that ends more
// than MaxOverride from now, has no reason or actor) or whose Key an
// earlier one has; each such change is a RestoreNote, except an override
// that ended between s.At and now, which is replayed as expired without
// one. A Provider no longer known is kept,
// since the path may come back, and limits are clamped to the current
// ceilings when used. With s.At set and not after now, Restore emits
// the Transitions between At and now, as if the Engine had run: a pause
// that ended, an override that expired, a step of the rate; without At
// it emits none. Restore may run while the Engine runs: it replaces the
// state of each path in s and leaves the others, and adds the overrides
// of s to those in force, keeping one in force with the same ID or Key.
func (e *Engine) Restore(s Snapshot) ([]RestoreNote, error) {
	if s.Version != SnapshotVersion {
		return nil, fmt.Errorf("%w %d, want %d", ErrSnapshotVersion, s.Version, SnapshotVersion)
	}
	now := e.now()
	replay := !s.At.IsZero() && !s.At.After(now)
	var notes []RestoreNote
	note := func(kind NoteKind, src netip.Addr, provider, override, reason string) {
		notes = append(notes, RestoreNote{Kind: kind, Source: src, Provider: provider, Override: override, Reason: reason})
	}
	e.omu.Lock()
	defer e.omu.Unlock()
	e.mu.Lock()
	keys, ids := map[string]bool{}, map[string]bool{}
	for _, o := range e.overrides {
		keys[o.Key], ids[o.ID] = o.Key != "", true
	}
	e.mu.Unlock()
	var then []Override
	kept := slices.DeleteFunc(slices.Clone(s.Overrides), func(o Override) bool {
		err := o.check(now)
		if ids[o.ID] {
			if err == nil {
				then = append(then, o)
			}
			return true
		}
		if err == nil && keys[o.Key] {
			err = fmt.Errorf("carrier: the key %q of an earlier override or one in force", o.Key)
		}
		ended := replay && !o.Until.After(now) && o.check(s.At) == nil
		if err == nil || ended {
			then = append(then, o)
		}
		if err != nil {
			if !ended {
				note(NoteOverrideDropped, o.Source, o.Provider, o.ID, err.Error())
			}
			return true
		}
		keys[o.Key], ids[o.ID] = o.Key != "", true
		return false
	})
	type step struct {
		key poolKey
		ts  []Transition
	}
	var steps []step
	e.mu.Lock()
	e.overrides = append(e.overrides, kept...)
	for _, st := range s.Paths {
		key := poolKey{source: st.Source, provider: st.Provider}
		p := e.pool(key)
		if st.Limit < 0 || st.Clean < 0 {
			note(NoteLimitReset, st.Source, st.Provider, "", fmt.Sprintf("limit %d, clean %d", st.Limit, st.Clean))
		}
		until := st.SignalUntil
		if last := now.Add(MaxSignalPause); until.After(last) {
			note(NotePauseClamped, st.Source, st.Provider, "", fmt.Sprintf("pause until %s, past %s", until.UTC().Format(time.RFC3339), last.UTC().Format(time.RFC3339)))
			until = last
		}
		p.ctl = controller{limit: max(0, st.Limit), clean: max(0, st.Clean), until: until, last: st.Last}
		p.rate = rateCtl{step: st.RateSince}
		switch {
		case st.Rate > 0 && !math.IsInf(st.Rate, 0):
			p.rate.rate = st.Rate
		case st.Rate != 0:
			note(NoteRateReset, st.Source, st.Provider, "", fmt.Sprintf("rate %v", st.Rate))
		}
		p.seenSet = false
		if !replay {
			continue
		}
		var held []Override
		for _, o := range then {
			if o.holds(key) {
				held = append(held, o)
			}
		}
		p.seen = p.limits(s.At, e.ceiling(key), e.rateCeiling(key), held)
		p.seenSet, p.held = true, held
		if _, ts := e.refresh(p, key, now); len(ts) > 0 {
			steps = append(steps, step{key: key, ts: ts})
		}
	}
	e.mu.Unlock()
	for _, st := range steps {
		e.emit(st.key, st.ts)
	}
	return notes, nil
}
