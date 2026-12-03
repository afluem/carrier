package carrier

import (
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Snapshot is what an Engine has learned and been told, enough for
// another Engine to go on from it: the state of each path and the
// overrides in force. It encodes to JSON.
type Snapshot struct {
	Paths     []PathState
	Overrides []Override
}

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
	return Snapshot{Paths: out, Overrides: overrides}
}

// Restore sets the learned state of each path in s, as Snapshot returned
// it, and its overrides, without a Transition: the state was reported
// when it changed. Limits are clamped to the path's ceilings when used, a
// rate that is not a finite number starts at the ceiling, and an
// override Engine.Override would refuse now, such as one that has ended
// or ends more than MaxOverride from now, is dropped, as is an override
// whose Key an earlier one has; a Provider no
// longer known is kept, since the path may come back. Restore belongs
// before Run.
func (e *Engine) Restore(s Snapshot) {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, st := range s.Paths {
		p := e.pool(poolKey{source: st.Source, provider: st.Provider})
		p.ctl = controller{limit: max(0, st.Limit), clean: max(0, st.Clean), until: st.Until, last: st.Last}
		p.rate = rateCtl{step: st.RateStep}
		if st.Rate > 0 && !math.IsInf(st.Rate, 0) {
			p.rate.rate = st.Rate
		}
		p.seenSet = false
	}
	keys := map[string]bool{}
	e.overrides = slices.DeleteFunc(slices.Clone(s.Overrides), func(o Override) bool {
		if o.check(now) != nil || keys[o.Key] {
			return true
		}
		keys[o.Key] = o.Key != ""
		return false
	})
}
