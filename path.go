package carrier

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afluem/bounce"
)

// refund gives back the spent part of the path's rate that admit took
// for an item that did not go.
func (e *Engine) refund(key poolKey, spent time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.pool(key)
	p.rate.tat = p.rate.tat.Add(-spent)
}

// admit waits for room in the path's rate, each wait up to RateWait. A paused path
// returns ErrPaused, a rate with no room within RateWait ErrRateLimited,
// both with the time worth trying again. A forced item obeys only the
// overrides' pause, and the rate ceiling lowered by an override.
func (e *Engine) admit(ctx context.Context, key poolKey, force bool) (time.Time, time.Duration, error) {
	for {
		e.mu.Lock()
		p := e.pool(key)
		now := e.now()
		l, ts := e.refresh(p, key, now)
		until, rate := l.until, l.rate
		if force {
			until, rate = l.forced()
		}
		var wait time.Duration
		if until.IsZero() {
			wait = take(&p.rate.tat, now, rate)
		}
		e.mu.Unlock()
		e.emit(key, ts)
		switch {
		case !until.IsZero():
			return until, 0, pausedError(until, l.binding(until, 0))
		case wait == 0:
			return time.Time{}, spacing(rate), nil
		case wait > RateWait:
			return now.Add(wait), 0, &Error{Stage: bounce.StageConnect, Temporary: true, Err: &rateError{wait: wait, override: l.binding(time.Time{}, rate)}}
		}
		select {
		case <-e.after(wait):
		case <-ctx.Done():
			return time.Time{}, 0, &Error{Stage: bounce.StageConnect, Temporary: true, Err: ctx.Err()}
		}
	}
}

// refresh computes the limits of p, held under e.mu, and the transition
// from the limits it last reported, if they changed.
func (e *Engine) refresh(p *pool, key poolKey, now time.Time) (limits, []Transition) {
	held := e.overridesOf(key, now)
	l := p.limits(now, e.ceiling(key), e.rateCeiling(key), held)
	seen, seenSet, before := p.seen, p.seenSet, p.held
	p.seen, p.seenSet, p.held = l, true, held
	if !seenSet {
		return l, nil
	}
	var out []Transition
	for _, o := range before {
		if o.Until.After(now) || slices.ContainsFunc(held, func(x Override) bool { return x.ID == o.ID }) {
			continue
		}
		from := l
		if len(out) == 0 {
			from = seen
		}
		t := from.diff(l, now)
		t.Cause, t.Actor, t.Override, t.Reason = CauseOverrideExpired, o.Actor, o.ID, o.Reason
		out = append(out, t)
	}
	if t, changed := seen.transition(l, now); len(out) == 0 && changed {
		t.Cause = CauseRamp
		if seen.state == StatePaused && l.state != StatePaused {
			t.Cause = CausePauseEnded
		}
		out = append(out, t)
	}
	return l, out
}

// observe feeds the result of a transaction or a failed connection to the
// path's controllers and wakes the sessions waiting for it. A throttle
// signal cuts the rate once per pause: the replies of sessions that were
// in flight when the pause began report the same event, not a new one.
func (e *Engine) observe(key poolKey, delivered bool, err *Error) {
	e.mu.Lock()
	p := e.pool(key)
	now := e.now()
	_, before := e.refresh(p, key, now)
	paused := now.Before(p.ctl.until)
	sig := p.ctl.observe(now, e.ceiling(key), delivered, err)
	if sig.Class == ClassThrottle && !paused {
		p.rate.cut(now, p.ctl.until, e.rateCeiling(key))
	}
	l, ts := e.refresh(p, key, now)
	for i := range ts {
		if ts[i].NewLimit < ts[i].OldLimit || l.state == StatePaused {
			ts[i].Cause, ts[i].Signal = CauseSignal, sig
			if err != nil {
				ts[i].Enhanced = err.Reply.Enhanced
			}
		}
	}
	if len(ts) > 0 {
		p.signal()
	}
	e.mu.Unlock()
	e.emit(key, before)
	e.emit(key, ts)
}

// paused reports the end of the path's pause, if it is paused.
func (e *Engine) paused(key poolKey) (time.Time, bool) {
	e.mu.Lock()
	l, ts := e.refresh(e.pool(key), key, e.now())
	e.mu.Unlock()
	e.emit(key, ts)
	return l.until, l.state == StatePaused
}

func (e *Engine) emit(key poolKey, ts []Transition) {
	if e.OnTransition == nil {
		return
	}
	for _, t := range ts {
		t.Source, t.Provider = key.source, key.provider
		e.OnTransition(t)
	}
}

// Paths returns the shaping state of every path the Engine has used and
// not forgotten (PathTTL), ordered by source address and provider.
func (e *Engine) Paths() []PathStatus {
	e.sweep(true)
	e.mu.Lock()
	keys := make([]poolKey, 0, len(e.pools))
	for k := range e.pools {
		keys = append(keys, k)
	}
	e.mu.Unlock()
	slices.SortFunc(keys, func(a, b poolKey) int {
		if c := a.source.Compare(b.source); c != 0 {
			return c
		}
		return strings.Compare(a.provider, b.provider)
	})
	out := make([]PathStatus, 0, len(keys))
	for _, k := range keys {
		e.mu.Lock()
		p, ok := e.pools[k]
		if !ok {
			e.mu.Unlock()
			continue
		}
		now := e.now()
		l, ts := e.refresh(p, k, now)
		st := status(p, k, now, l, e.overridesOf(k, now))
		e.mu.Unlock()
		e.emit(k, ts)
		out = append(out, st)
	}
	return out
}

// status is the PathStatus of p under l and the overrides held, held
// under e.mu.
func status(p *pool, k poolKey, now time.Time, l limits, held []Override) PathStatus {
	st := PathStatus{
		Source: k.source, Provider: k.provider, State: l.state,
		Limit: l.conns, Ceiling: l.ceiling, Rate: l.rate, RateCeiling: l.ceilRat,
		Open: p.open, Idle: len(p.idle), Until: l.until, Last: p.ctl.last,
		Overrides:     held,
		OverrideUntil: l.hold, PauseOverride: l.holdID,
		LimitOverride: l.connID, Learned: l.learned, Clean: p.ctl.clean,
		RateOverride: l.rateBindID, LearnedRate: l.learnedRate,
	}
	st.LimitBy, st.RateBy = l.bounds()
	if now.Before(p.ctl.until) {
		st.SignalUntil = p.ctl.until
	}
	if l.learned < l.ceiling {
		st.CleanToRaise = max(1, l.learned-p.ctl.clean)
	}
	if l.learnedRate < l.ceilRat {
		st.NextRateStep = p.rate.step.Add(RampInterval)
	}
	return st
}

func pausedError(until time.Time, override string) *Error {
	return &Error{Stage: bounce.StageConnect, Temporary: true, Err: &pauseError{until: until, override: override}}
}

// pauseError is ErrPaused with its end and the override behind it, if
// one is.
type pauseError struct {
	until    time.Time
	override string
}

func (p *pauseError) Error() string {
	return fmt.Sprintf("%v until %s", ErrPaused, p.until.UTC().Format(time.RFC3339))
}

func (p *pauseError) Is(target error) bool { return target == ErrPaused }

// rateError is ErrRateLimited with the wait and the override behind the
// rate, if one is.
type rateError struct {
	wait     time.Duration
	override string
}

func (r *rateError) Error() string {
	return fmt.Sprintf("%v for %s", ErrRateLimited, r.wait.Round(time.Millisecond))
}

func (r *rateError) Is(target error) bool { return target == ErrRateLimited }
