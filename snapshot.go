package carrier

import (
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// PathState is what a path has learned, enough for another Engine to go
// on from it: its connection limit, pause and last signal, its rate, and
// its overrides. Sessions and the deferral window are not part of it.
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
	Rate      float64
	RateStep  time.Time
	Overrides []Override
}

// Snapshot returns the state of every path, ordered by source address and
// provider, for the caller to store; OnTransition is a moment worth
// storing it. Restore hands it to an Engine after a restart.
func (e *Engine) Snapshot() []PathState {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]PathState, 0, len(e.pools))
	for k, p := range e.pools {
		out = append(out, PathState{
			Source: k.source, Provider: k.provider,
			Limit: p.ctl.limit, Clean: p.ctl.clean, Until: p.ctl.until, Last: p.ctl.last,
			Rate: p.rate.rate, RateStep: p.rate.step,
			Overrides: slices.Clone(p.overrides),
		})
	}
	slices.SortFunc(out, func(a, b PathState) int {
		if c := a.Source.Compare(b.Source); c != 0 {
			return c
		}
		return strings.Compare(a.Provider, b.Provider)
	})
	return out
}

// Restore sets the learned state of each path in states, as Snapshot
// returned it, without a Transition: the state was reported when it
// changed. Limits are clamped to the path's ceilings when used, a rate
// that is not a finite number starts at the ceiling, and an override
// Engine.Override would refuse now, such as one that has ended or ends
// more than MaxOverride from now, is dropped. Restore belongs before Run.
func (e *Engine) Restore(states []PathState) {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range states {
		p := e.pool(poolKey{source: s.Source, provider: s.Provider})
		p.ctl = controller{limit: max(0, s.Limit), clean: max(0, s.Clean), until: s.Until, last: s.Last}
		p.rate = rateCtl{step: s.RateStep}
		if s.Rate > 0 && !math.IsInf(s.Rate, 0) {
			p.rate.rate = s.Rate
		}
		p.overrides = slices.DeleteFunc(slices.Clone(s.Overrides), func(o Override) bool {
			return o.check(now) != nil
		})
		p.seenSet = false
	}
}
