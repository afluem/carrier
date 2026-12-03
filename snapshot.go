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
// restores; it changes when a field changes meaning.
const SnapshotVersion = 1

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

// NoteKind is what Restore changed in a Snapshot.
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
	// NoteOverrideDropped: Engine.Override would refuse the override now,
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
var MaxSignalPause = func() time.Duration {
	var longest time.Duration
	for _, r := range shapingRules {
		longest = max(longest, r.pause)
	}
	return longest
}()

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
	// Until is the end of a pause from a signal, zero when none.
	Until time.Time
	Last  Signal
	// Rate is the adaptive rate (messages a second); 0 starts at the
	// ceiling. RateStep is when its current clean interval began.
	Rate     float64
	RateStep time.Time
}

// Snapshot returns the state of every path, ordered by source address and
// provider, and the overrides in force, ordered by end, for the caller
// to store; OnTransition is a moment worth storing it. Restore hands it
// to an Engine after a restart.
func (e *Engine) Snapshot() Snapshot {
	overrides := e.Overrides()
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]PathState, 0, len(e.pools))
	for k, p := range e.pools {
		out = append(out, PathState{
			Source: k.source, Provider: k.provider,
			Limit: p.ctl.limit, Clean: p.ctl.clean, Until: p.ctl.until, Last: p.ctl.last,
			Rate: p.rate.rate, RateStep: p.rate.step,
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
// it, and its overrides, without a Transition: the state was reported
// when it changed. It refuses a Snapshot of another Version
// (ErrSnapshotVersion) and restores nothing then. It clamps a pause to
// MaxSignalPause from now, starts a negative limit anew and a rate that
// is not a finite number at its ceiling, and drops an override
// Engine.Override would refuse now (one that ended, ends more than
// MaxOverride from now, has no reason) or whose Key an earlier one has;
// each such change is a RestoreNote. A Provider no longer known is kept,
// since the path may come back, and limits are clamped to the current
// ceilings when used. Restore belongs before Run.
func (e *Engine) Restore(s Snapshot) ([]RestoreNote, error) {
	if s.Version != SnapshotVersion {
		return nil, fmt.Errorf("%w %d, want %d", ErrSnapshotVersion, s.Version, SnapshotVersion)
	}
	now := e.now()
	var notes []RestoreNote
	note := func(kind NoteKind, src netip.Addr, provider, override, reason string) {
		notes = append(notes, RestoreNote{Kind: kind, Source: src, Provider: provider, Override: override, Reason: reason})
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, st := range s.Paths {
		p := e.pool(poolKey{source: st.Source, provider: st.Provider})
		if st.Limit < 0 || st.Clean < 0 {
			note(NoteLimitReset, st.Source, st.Provider, "", fmt.Sprintf("limit %d, clean %d", st.Limit, st.Clean))
		}
		until := st.Until
		if last := now.Add(MaxSignalPause); until.After(last) {
			note(NotePauseClamped, st.Source, st.Provider, "", fmt.Sprintf("pause until %s, past %s", until.UTC().Format(time.RFC3339), last.UTC().Format(time.RFC3339)))
			until = last
		}
		p.ctl = controller{limit: max(0, st.Limit), clean: max(0, st.Clean), until: until, last: st.Last}
		p.rate = rateCtl{step: st.RateStep}
		switch {
		case st.Rate > 0 && !math.IsInf(st.Rate, 0):
			p.rate.rate = st.Rate
		case st.Rate != 0:
			note(NoteRateReset, st.Source, st.Provider, "", fmt.Sprintf("rate %v", st.Rate))
		}
		p.seenSet = false
	}
	keys := map[string]bool{}
	e.overrides = slices.DeleteFunc(slices.Clone(s.Overrides), func(o Override) bool {
		err := o.check(now)
		if err == nil && keys[o.Key] {
			err = fmt.Errorf("carrier: the key %q of an earlier override", o.Key)
		}
		if err != nil {
			note(NoteOverrideDropped, o.Source, o.Provider, o.ID, err.Error())
			return true
		}
		keys[o.Key] = o.Key != ""
		return false
	})
	return notes, nil
}
