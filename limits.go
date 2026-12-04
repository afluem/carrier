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

// Rate shaping defaults.
const (
	// RateCut is what a throttle signal multiplies a path's rate by.
	RateCut = 0.5
	// RateStep is what a clean RampInterval multiplies a cut rate by, up
	// to the path's ceiling.
	RateStep = 1.25
	// RampInterval is the clean interval between two steps of the rate.
	RampInterval = 5 * time.Minute
	// MinRate is the floor of a cut rate: one message a minute.
	MinRate = 1.0 / 60
	// RateWait is the longest single wait for a path's rate: an item whose
	// wait would be longer is deferred with ErrRateLimited and
	// Outcome.NotBefore. An item that loses its turn to another waits
	// again, so its total wait can pass RateWait.
	RateWait = time.Second
	// MaxOverride is the longest an Override lasts.
	MaxOverride = 24 * time.Hour
)

// ErrRateLimited: the path's rate has no room for the item now;
// Outcome.NotBefore says when it has.
var ErrRateLimited = errors.New("carrier: the path's rate is exhausted")

// rateCtl is the adaptive message rate of one path under its ceiling, and
// its GCRA state: a burst of one second of messages, then one message
// per 1/rate.
type rateCtl struct {
	rate float64
	step time.Time
	tat  time.Time
}

// current ramps a cut rate by RateStep per clean RampInterval and returns
// it, with the rate before; 0 means no limit.
func (r *rateCtl) current(now time.Time, ceiling float64) (before, after float64) {
	if ceiling <= 0 {
		return 0, 0
	}
	if r.rate == 0 || r.rate > ceiling {
		r.rate, r.step = ceiling, now
	}
	before = r.rate
	for r.rate < ceiling && now.Sub(r.step) >= RampInterval {
		r.rate = min(ceiling, r.rate*RateStep)
		r.step = r.step.Add(RampInterval)
	}
	if r.rate >= ceiling {
		r.step = now
	}
	return before, r.rate
}

// cut lowers the rate by RateCut and starts the next clean interval at
// from, the end of the pause that came with the cut.
func (r *rateCtl) cut(now, from time.Time, ceiling float64) (before, after float64) {
	before, _ = r.current(now, ceiling)
	if ceiling <= 0 {
		return 0, 0
	}
	r.rate = max(MinRate, r.rate*RateCut)
	r.step = from
	return before, r.rate
}

// spacing is the time one message takes of rate, 0 for no rate.
func spacing(rate float64) time.Duration {
	if rate <= 0 {
		return 0
	}
	return time.Duration(float64(time.Second) / max(rate, MinRate))
}

// take spends one message of rate at now, or returns how long until one
// is free without spending it.
func take(tat *time.Time, now time.Time, rate float64) time.Duration {
	if rate <= 0 {
		return 0
	}
	interval := spacing(rate)
	rate = max(rate, MinRate)
	tolerance := time.Duration(float64(interval) * (max(1, rate) - 1))
	if tat.Before(now) {
		*tat = now
	}
	if at := tat.Add(-tolerance); now.Before(at) {
		return at.Sub(now)
	}
	*tat = tat.Add(interval)
	return 0
}

// Override lowers a path's limits, or pauses it, until it expires. It
// never raises a limit above what the Engine's ceilings and controller
// allow.
type Override struct {
	// ID is set by Engine.Override.
	ID string
	// Key, when set, is the caller's name for the override, unique among
	// those in force: Engine.Override with the Key of one in force returns
	// it, changed to o's fields if they differ, so a retried request makes
	// one override. SetOverrides matches by Key.
	Key string
	// Source and Provider name the paths the override holds: the zero
	// Source is every source address, an empty Provider every provider,
	// paths first used after the override included. A Provider must be
	// one of the Engine's providers or a path it has used.
	Source   netip.Addr
	Provider string
	// Connections, when above 0, caps the path's sessions.
	Connections int
	// Rate, when above 0, caps the path's messages a second; it is at
	// least MinRate, and Pause stops the path instead.
	Rate float64
	// Pause stops the path.
	Pause bool
	// Reason says why, and Actor who asked: an operator, an agent, an API
	// key.
	Reason string
	Actor  string
	// Until is when the override ends, at most MaxOverride from now.
	Until time.Time
}

// ErrUnknownPath: an override names a provider that is neither one of the
// Engine's providers nor a path it has used, so it would hold nothing.
var ErrUnknownPath = errors.New("carrier: no such provider or path")

// Override applies o to the paths it names and returns it with its ID. It
// refuses an override without an actor or a reason, without an effect, with a rate
// that is not a number or below MinRate, that does not end within
// MaxOverride, or whose Provider is unknown (ErrUnknownPath).
func (e *Engine) Override(o Override) (Override, error) {
	if err := e.admissible(o); err != nil {
		return Override{}, err
	}
	e.omu.Lock()
	defer e.omu.Unlock()
	return e.set(o), nil
}

// PreviewID is the ID PreviewOverride gives an override that is not in
// force yet, so PathStatus can name it where it binds.
const PreviewID = "preview"

// PreviewOverride returns what Override(o) would do, changing nothing:
// the error Override would return, else the status of each path the
// Engine has used that o would hold (or that the override with o's Key
// holds now), as of now, with o in force in place of that one. o keeps
// the ID of the override its Key names, else PreviewID. The statuses say
// which limits bind and until when (LimitBy, RateBy, Until,
// OverrideUntil), which restrictions stay (a signal pause, other
// overrides) and when o ends; they forecast no delivery. A path first
// used after the preview is not in it, though o would hold it. A
// concurrent Override, CancelOverride or SetOverrides lands wholly before
// or after a preview, never in the middle of one.
func (e *Engine) PreviewOverride(o Override) ([]PathStatus, error) {
	e.omu.Lock()
	defer e.omu.Unlock()
	if err := e.admissible(o); err != nil {
		return nil, err
	}
	old, keyed := e.keyed(o.Key)
	o.ID = PreviewID
	if keyed {
		o.ID = old.ID
	}
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	keys := make([]poolKey, 0, len(e.pools))
	for k := range e.pools {
		if o.holds(k) || (keyed && old.holds(k)) {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b poolKey) int {
		if c := a.source.Compare(b.source); c != 0 {
			return c
		}
		return strings.Compare(a.provider, b.provider)
	})
	out := make([]PathStatus, 0, len(keys))
	for _, k := range keys {
		var held []Override
		for _, x := range e.overrides {
			if x.Until.After(now) && x.holds(k) && !(keyed && x.ID == old.ID) {
				held = append(held, x)
			}
		}
		if o.holds(k) {
			held = append(held, o)
		}
		cp := *e.pools[k]
		out = append(out, status(&cp, k, now, cp.limits(now, e.ceiling(k), e.rateCeiling(k), held), held))
	}
	return out, nil
}

// admissible returns why Engine.Override would refuse o, or nil.
func (e *Engine) admissible(o Override) error {
	if err := o.check(e.now()); err != nil {
		return err
	}
	if o.Provider != "" && !e.knownPath(o.Provider) {
		return fmt.Errorf("%w: %q", ErrUnknownPath, o.Provider)
	}
	return nil
}

// set adds o, or changes the override in force with its Key, under
// e.omu, and returns it with its ID.
func (e *Engine) set(o Override) Override {
	if old, ok := e.keyed(o.Key); ok {
		if old.same(o) {
			return old
		}
		o.ID = old.ID
		e.change(func(k poolKey) bool { return old.holds(k) || o.holds(k) }, o, CauseOverrideChanged, o.Actor, o.Reason, func() {
			e.overrides = slices.DeleteFunc(e.overrides, func(x Override) bool { return x.ID == o.ID })
			e.overrides = append(e.overrides, o)
		})
		return o
	}
	o.ID = e.newID()
	e.change(o.holds, o, CauseOverrideSet, o.Actor, o.Reason, func() { e.overrides = append(e.overrides, o) })
	return o
}

// same reports whether x asks for what o is, its ID aside, so a
// retried request changes nothing and emits nothing.
func (o Override) same(x Override) bool {
	return o.Key == x.Key && o.Source == x.Source && o.Provider == x.Provider && o.Connections == x.Connections &&
		o.Rate == x.Rate && o.Pause == x.Pause && o.Reason == x.Reason && o.Actor == x.Actor && o.Until.Equal(x.Until)
}

// keyed returns the override in force with key, if key is set.
func (e *Engine) keyed(key string) (Override, bool) {
	if key == "" {
		return Override{}, false
	}
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, o := range e.overrides {
		if o.Key == key && o.Until.After(now) {
			return o, true
		}
	}
	return Override{}, false
}

// SetOverrides makes the overrides in force that have a Key exactly
// those of want: it adds the new keys, changes those whose fields differ
// and cancels, as actor's, the keys missing from want, each with its
// transitions; an override without a Key is left alone. It refuses the
// whole list, applying none, without an actor, or when an entry lacks a
// Key, repeats one, or Override would refuse it. It returns want with
// their IDs, so the caller's store can be the source of truth that every
// node applies.
func (e *Engine) SetOverrides(actor string, want []Override) ([]Override, error) {
	if actor == "" {
		return nil, errors.New("carrier: SetOverrides needs an actor")
	}
	seen := map[string]bool{}
	for _, o := range want {
		switch {
		case o.Key == "":
			return nil, errors.New("carrier: SetOverrides needs a Key on every override")
		case seen[o.Key]:
			return nil, fmt.Errorf("carrier: SetOverrides got the key %q twice", o.Key)
		}
		seen[o.Key] = true
		if err := e.admissible(o); err != nil {
			return nil, fmt.Errorf("override %q: %w", o.Key, err)
		}
	}
	e.omu.Lock()
	defer e.omu.Unlock()
	for _, o := range e.Overrides() {
		if o.Key != "" && !seen[o.Key] {
			e.cancel(o, actor, "removed from the list of overrides")
		}
	}
	out := make([]Override, 0, len(want))
	for _, o := range want {
		out = append(out, e.set(o))
	}
	return out, nil
}

// knownPath reports whether provider is one of the Engine's providers or
// the provider of a path it has used.
func (e *Engine) knownPath(provider string) bool {
	if _, ok := e.known(provider); ok {
		return true
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for k := range e.pools {
		if k.provider == provider {
			return true
		}
	}
	return false
}

// holds reports whether o applies to the path of key.
func (o Override) holds(key poolKey) bool {
	return (!o.Source.IsValid() || o.Source == key.source) && (o.Provider == "" || o.Provider == key.provider)
}

// overridesOf returns the overrides in force on the path of key, held
// under e.mu, dropping those that ended.
func (e *Engine) overridesOf(key poolKey, now time.Time) []Override {
	e.overrides = slices.DeleteFunc(e.overrides, func(o Override) bool { return !o.Until.After(now) })
	var out []Override
	for _, o := range e.overrides {
		if o.holds(key) {
			out = append(out, o)
		}
	}
	return out
}

// check returns why o cannot apply at now, or nil.
func (o Override) check(now time.Time) error {
	switch {
	case o.Reason == "":
		return errors.New("carrier: an override needs a reason")
	case o.Actor == "":
		return errors.New("carrier: an override needs an actor")
	case math.IsNaN(o.Rate) || math.IsInf(o.Rate, 0):
		return errors.New("carrier: an override's rate must be a finite number")
	case !o.Pause && o.Connections <= 0 && o.Rate <= 0:
		return errors.New("carrier: an override needs a pause, a connection limit or a rate")
	case o.Connections < 0 || o.Rate < 0:
		return errors.New("carrier: an override's limits cannot be negative")
	case o.Rate > 0 && o.Rate < MinRate:
		return fmt.Errorf("carrier: an override's rate must be at least %g a second; a pause stops the path", MinRate)
	case !o.Until.After(now) || o.Until.Sub(now) > MaxOverride:
		return fmt.Errorf("carrier: an override must end within %s", MaxOverride)
	}
	return nil
}

// CancelOverride ends the override with id before it expires.
func (e *Engine) CancelOverride(id, actor, reason string) error {
	if actor == "" || reason == "" {
		return errors.New("carrier: cancelling an override needs an actor and a reason")
	}
	e.omu.Lock()
	defer e.omu.Unlock()
	e.mu.Lock()
	i := slices.IndexFunc(e.overrides, func(o Override) bool { return o.ID == id })
	var o Override
	if i >= 0 {
		o = e.overrides[i]
	}
	e.mu.Unlock()
	if i < 0 {
		return fmt.Errorf("carrier: no override %q", id)
	}
	e.cancel(o, actor, reason)
	return nil
}

// cancel removes o, under e.omu.
func (e *Engine) cancel(o Override, actor, reason string) {
	e.change(o.holds, o, CauseOverrideCancelled, actor, reason, func() {
		e.overrides = slices.DeleteFunc(e.overrides, func(x Override) bool { return x.ID == o.ID })
	})
}

// Overrides returns the overrides in force.
func (e *Engine) Overrides() []Override {
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Override
	for _, o := range e.overrides {
		if o.Until.After(now) {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b Override) int { return a.Until.Compare(b.Until) })
	return out
}

// change applies fn, which sets, changes or cancels the override o, and
// emits one Transition of cause on each path holds names, as actor's
// with reason, whether or not the path's limits moved.
func (e *Engine) change(holds func(poolKey) bool, o Override, cause Cause, actor, reason string, fn func()) {
	now := e.now()
	type step struct {
		key       poolKey
		before, t []Transition
		from      limits
	}
	e.mu.Lock()
	var steps []step
	for k, p := range e.pools {
		if holds(k) {
			from, before := e.refresh(p, k, now)
			steps = append(steps, step{key: k, before: before, from: from})
		}
	}
	fn()
	for i := range steps {
		p := e.pools[steps[i].key]
		to, _ := e.refresh(p, steps[i].key, now)
		t := steps[i].from.diff(to, now)
		t.Cause, t.Actor, t.Override, t.Reason = cause, actor, o.ID, reason
		steps[i].t = []Transition{t}
		p.signal()
	}
	e.mu.Unlock()
	slices.SortFunc(steps, func(a, b step) int {
		if c := a.key.source.Compare(b.key.source); c != 0 {
			return c
		}
		return strings.Compare(a.key.provider, b.key.provider)
	})
	for _, s := range steps {
		e.emit(s.key, s.before)
		e.emit(s.key, s.t)
	}
}

// limits is what a path may do at one moment.
type limits struct {
	state   State
	conns   int
	ceiling int
	rate    float64
	ceilRat float64
	until   time.Time
	// hold and holdRate are what the overrides alone impose: the end of
	// their pause and their lowest rate, which Item.Force never skips.
	hold     time.Time
	holdRate float64
	// holdID and rateID are the overrides behind hold and holdRate.
	holdID, rateID string
	// learned and learnedRate are the controllers' limits before the
	// overrides; connID and rateBindID the overrides that lower conns and
	// rate below them, if one does.
	learned            int
	learnedRate        float64
	connID, rateBindID string
}

// Bound is what sets a path's connection limit or rate now. The values
// are a contract, as Reason's.
type Bound string

// Bounds of a PathStatus.
const (
	// BoundNone: nothing limits the rate.
	BoundNone Bound = ""
	// BoundCeiling: the configured ceiling (Engine.Connections or
	// Engine.Rate, the provider, the default).
	BoundCeiling Bound = "ceiling"
	// BoundController: the adaptive controller, below the ceiling after a
	// signal.
	BoundController Bound = "controller"
	// BoundOverride: an override, named by PathStatus.LimitOverride or
	// RateOverride.
	BoundOverride Bound = "override"
)

// bounds returns what sets l's connection limit and rate.
func (l limits) bounds() (conns, rate Bound) {
	switch {
	case l.connID != "":
		conns = BoundOverride
	case l.learned < l.ceiling:
		conns = BoundController
	default:
		conns = BoundCeiling
	}
	switch {
	case l.rateBindID != "":
		rate = BoundOverride
	case l.ceilRat <= 0:
		rate = BoundNone
	case l.learnedRate < l.ceilRat:
		rate = BoundController
	default:
		rate = BoundCeiling
	}
	return conns, rate
}

// binding returns the override behind the pause until, or behind rate
// when it is the path's rate, if one is.
func (l limits) binding(until time.Time, rate float64) string {
	switch {
	case !until.IsZero():
		if !l.hold.IsZero() && l.hold.Equal(until) {
			return l.holdID
		}
	case l.holdRate > 0 && rate == l.holdRate:
		return l.rateID
	}
	return ""
}

// forced is the pause and rate a forced item obeys: an override's pause,
// and the rate ceiling lowered by an override, without what a signal set.
func (l limits) forced() (until time.Time, rate float64) {
	rate = l.ceilRat
	if l.holdRate > 0 && (rate == 0 || l.holdRate < rate) {
		rate = l.holdRate
	}
	return l.hold, rate
}

func (l limits) transition(to limits, now time.Time) (Transition, bool) {
	if l.state == to.state && l.conns == to.conns && l.rate == to.rate {
		return Transition{}, false
	}
	return l.diff(to, now), true
}

// diff is the Transition from l to to, changed or not.
func (l limits) diff(to limits, now time.Time) Transition {
	return Transition{
		At: now, From: l.state, To: to.state, OldLimit: l.conns, NewLimit: to.conns, Ceiling: to.ceiling,
		OldRate: l.rate, NewRate: to.rate, RateCeiling: to.ceilRat, Until: to.until,
	}
}

// limits combines the path's controllers with overrides, which the
// caller has narrowed to those in force.
func (p *pool) limits(now time.Time, ceiling int, rateCeiling float64, overrides []Override) limits {
	l := limits{conns: p.ctl.current(ceiling), ceiling: ceiling, ceilRat: rateCeiling}
	_, l.rate = p.rate.current(now, rateCeiling)
	l.learned, l.learnedRate = l.conns, l.rate
	if now.Before(p.ctl.until) {
		l.until = p.ctl.until
	}
	for _, o := range overrides {
		if o.Connections > 0 && o.Connections < l.conns {
			l.conns, l.connID = o.Connections, o.ID
		}
		if o.Rate > 0 && (l.rate == 0 || o.Rate < l.rate) {
			l.rate, l.rateBindID = o.Rate, o.ID
		}
		if o.Rate > 0 && (l.holdRate == 0 || o.Rate < l.holdRate) {
			l.holdRate, l.rateID = o.Rate, o.ID
		}
		if o.Pause && o.Until.After(l.until) {
			l.until = o.Until
		}
		if o.Pause && o.Until.After(l.hold) {
			l.hold, l.holdID = o.Until, o.ID
		}
	}
	switch {
	case !l.until.IsZero():
		l.state = StatePaused
	case l.conns < ceiling || (rateCeiling > 0 && l.rate < rateCeiling):
		l.state = StateRamping
	default:
		l.state = StateNormal
	}
	return l
}
