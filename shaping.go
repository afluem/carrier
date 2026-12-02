package carrier

import (
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/afluem/bounce"
)

// Class is what a failure says about the path from a source address to a
// mailbox provider.
type Class string

// Classes of a Signal.
const (
	// ClassNone says nothing about the path, such as a permanent refusal
	// or a TLS policy failure.
	ClassNone Class = ""
	// ClassConnection: the receiver refuses more connections; the path
	// opens one fewer.
	ClassConnection Class = "connection"
	// ClassThrottle: the receiver limits the rate or the reputation of the
	// sender; the path pauses, then restarts at one connection.
	ClassThrottle Class = "throttle"
	// ClassRecipient: the limit concerns one recipient; the path is not
	// slowed.
	ClassRecipient Class = "recipient"
	// ClassAuthentication: the receiver rate limits mail that failed SPF,
	// DKIM or DMARC; slowing down does not fix it, the sender's DNS does.
	ClassAuthentication Class = "authentication"
	// ClassDeferral: a temporary failure no rule names; enough of them in
	// a window open one fewer connection.
	ClassDeferral Class = "deferral"
)

// Scope is what a receiver limits, as its reply names it.
type Scope string

// Scopes of a Signal.
const (
	ScopeIP        Scope = "ip"
	ScopeDomain    Scope = "domain"
	ScopeRecipient Scope = "recipient"
)

// Signal is a failure classified for shaping.
type Signal struct {
	Class Class
	// Scope is what the receiver limits; a domain scope (Gmail naming the
	// DKIM domain) is still applied to the path until pauses are shared
	// across sources.
	Scope Scope
	// Pause is how long a ClassThrottle signal pauses the path.
	Pause time.Duration
	// Rule names the rule that matched, "" for none.
	Rule string
	// Source is where the rule's action comes from: a URL of the
	// receiver's documentation, or "practice" and "proposal" for values
	// no receiver documents.
	Source string
}

type shapingRule struct {
	name     string
	enhanced []string
	tokens   []string
	class    Class
	scope    Scope
	pause    time.Duration
	source   string
}

const (
	googleGuidelines = "https://support.google.com/a/answer/81126"
	googleErrors     = "https://knowledge.workspace.google.com/admin/support/troubleshooting/gmail-smtp-errors-and-codes"
)

// shapingRules are tried in order; the first whose enhanced code or token
// matches decides. Tokens match case-insensitively in the reply text.
var shapingRules = []shapingRule{
	{name: "gmail-rate", enhanced: []string{"4.7.28"}, class: ClassThrottle, scope: ScopeIP, pause: 10 * time.Minute, source: googleGuidelines},
	{name: "gmail-authentication", enhanced: []string{"4.7.26", "4.7.27", "4.7.29", "4.7.30", "4.7.32", "4.7.40"}, class: ClassAuthentication, scope: ScopeDomain, source: googleErrors},
	{name: "recipient-rate", enhanced: []string{"4.2.1", "4.2.2"}, class: ClassRecipient, scope: ScopeRecipient, source: googleErrors},
	{name: "yahoo-tss04", tokens: []string{"[TSS04]", "[TS04]"}, class: ClassThrottle, scope: ScopeIP, pause: 2 * time.Hour, source: "practice"},
	{name: "orange-suspended", tokens: []string{"OFR_999"}, class: ClassThrottle, scope: ScopeIP, pause: 2 * time.Hour, source: "practice"},
	{name: "outlook-reputation", enhanced: []string{"4.7.650", "4.7.651"}, class: ClassThrottle, scope: ScopeIP, pause: time.Hour, source: "proposal"},
	{name: "outlook-connections", enhanced: []string{"4.7.652"}, class: ClassConnection, scope: ScopeIP, source: "practice"},
	{name: "orange-connections", tokens: []string{"OFR004_104"}, class: ClassConnection, scope: ScopeIP, source: "practice"},
	{name: "too-many-connections", tokens: []string{"too many connections"}, class: ClassConnection, scope: ScopeIP, source: "practice"},
}

// Classify says what a failure means for the path it happened on. Rules
// match the enhanced status code, then provider tokens in the reply
// text; a reply no rule names is a connection signal at the greeting or
// EHLO and a deferral after. A connection that failed without a reply is
// a connection signal; a TLS failure, a permanent reply and a refusal the
// sender decided are ClassNone.
func Classify(e *Error) Signal {
	switch {
	case e == nil, !e.Temporary:
		return Signal{}
	case errors.Is(e, ErrTLSHandshake), errors.Is(e, ErrNoStartTLS), errors.Is(e, ErrClosed):
		return Signal{}
	case e.Reply.Code == 0:
		if e.Session && (e.Stage == bounce.StageConnect || e.Stage == bounce.StageHELO) {
			return Signal{Class: ClassConnection, Scope: ScopeIP, Rule: "connect", Source: "practice"}
		}
		return Signal{}
	}
	text := strings.ToLower(e.Reply.Text)
	for _, r := range shapingRules {
		if !matches(r, e.Reply.Enhanced, text) {
			continue
		}
		sig := Signal{Class: r.class, Scope: r.scope, Pause: r.pause, Rule: r.name, Source: r.source}
		if r.name == "gmail-rate" && strings.Contains(text, "dkim domain") {
			sig.Scope = ScopeDomain
		}
		return sig
	}
	if e.Stage == bounce.StageConnect || e.Stage == bounce.StageHELO {
		return Signal{Class: ClassConnection, Scope: ScopeIP, Rule: "greeting", Source: "practice"}
	}
	return Signal{Class: ClassDeferral, Scope: ScopeIP, Rule: "deferral", Source: "proposal"}
}

func matches(r shapingRule, enhanced, text string) bool {
	for _, c := range r.enhanced {
		if enhanced == c {
			return true
		}
	}
	for _, t := range r.tokens {
		if strings.Contains(text, strings.ToLower(t)) {
			return true
		}
	}
	return false
}

// State is where a path stands.
type State string

// States of a path.
const (
	// StateNormal: the path may open as many sessions as its ceiling.
	StateNormal State = "normal"
	// StateRamping: the path opens fewer sessions than its ceiling and
	// adds one after each window of clean deliveries.
	StateRamping State = "ramping"
	// StatePaused: the path opens no session until its pause ends.
	StatePaused State = "paused"
)

// Shaping defaults.
const (
	// InitialConnections is where a new path starts, below its ceiling
	// (Postfix's initial destination concurrency).
	InitialConnections = 5
	// DeferralWindow, DeferralMinAttempts and DeferralRatio decide when
	// unnamed deferrals open one fewer connection: at least
	// DeferralMinAttempts transactions in the window, of which at least
	// DeferralRatio deferred.
	DeferralWindow      = 5 * time.Minute
	DeferralMinAttempts = 20
	DeferralRatio       = 0.5
)

// Transition is a change of a path's state or connection limit.
type Transition struct {
	At       time.Time
	Source   netip.Addr
	Provider string
	From, To State
	// Limit and NewLimit are the connection limit before and after;
	// Ceiling is the configured maximum.
	Limit, NewLimit, Ceiling int
	// Signal is what caused the change; ClassNone for a step of the ramp
	// or a pause that ended.
	Signal   Signal
	Enhanced string
	// Until is when a pause ends.
	Until time.Time
}

// PathStatus is the shaping state of one path, for inspection.
type PathStatus struct {
	Source   netip.Addr
	Provider string
	State    State
	// Limit is the connection limit now; Ceiling the configured maximum;
	// Open the sessions open, Idle those of them waiting for a message.
	Limit, Ceiling, Open, Idle int
	// Until is when a pause ends.
	Until time.Time
	// Last is the signal of the last decrease or pause.
	Last Signal
}

// controller is the adaptive limit of one path: slow start to the ceiling
// by one connection per window of clean deliveries (as many as the
// limit), one fewer on a connection signal or a deferral window, and a
// pause that restarts at one connection on a throttle signal.
type controller struct {
	limit    int
	clean    int
	until    time.Time
	last     Signal
	window   time.Time
	attempts int
	deferred int
}

func (c *controller) state(now time.Time, ceiling int) State {
	switch {
	case now.Before(c.until):
		return StatePaused
	case c.limit < ceiling:
		return StateRamping
	}
	return StateNormal
}

// current clamps the limit to ceiling, starting a new path at
// InitialConnections.
func (c *controller) current(ceiling int) int {
	if c.limit == 0 {
		c.limit = min(InitialConnections, ceiling)
	}
	c.limit = max(1, min(c.limit, ceiling))
	return c.limit
}

// observe takes the result of one transaction or failed connection and
// returns the transition it caused, if any.
func (c *controller) observe(now time.Time, ceiling int, delivered bool, e *Error) (Transition, bool) {
	limit := c.current(ceiling)
	from := c.state(now, ceiling)
	sig := Classify(e)
	if now.Sub(c.window) >= DeferralWindow {
		c.window, c.attempts, c.deferred = now, 0, 0
	}
	c.attempts++
	switch {
	case delivered:
		c.clean++
		if c.clean >= c.limit && c.limit < ceiling {
			c.limit++
			c.clean = 0
		}
	case sig.Class == ClassConnection:
		c.limit = max(1, c.limit-1)
		c.clean, c.last = 0, sig
	case sig.Class == ClassThrottle:
		c.limit, c.clean, c.last = 1, 0, sig
		c.until = now.Add(sig.Pause)
	case sig.Class == ClassDeferral:
		c.deferred++
		if c.attempts >= DeferralMinAttempts && float64(c.deferred) >= DeferralRatio*float64(c.attempts) {
			c.limit = max(1, c.limit-1)
			c.clean, c.last = 0, sig
			c.window, c.attempts, c.deferred = now, 0, 0
		}
	}
	to := c.state(now, ceiling)
	if c.limit == limit && to == from {
		return Transition{}, false
	}
	t := Transition{At: now, From: from, To: to, Limit: limit, NewLimit: c.limit, Ceiling: ceiling}
	if c.limit < limit || to == StatePaused {
		t.Signal = sig
		if e != nil {
			t.Enhanced = e.Reply.Enhanced
		}
	}
	if to == StatePaused {
		t.Until = c.until
	}
	return t, true
}

// expire ends a pause that is over and returns its transition.
func (c *controller) expire(now time.Time, ceiling int) (Transition, bool) {
	if c.until.IsZero() || now.Before(c.until) {
		return Transition{}, false
	}
	limit := c.current(ceiling)
	c.until = time.Time{}
	return Transition{At: now, From: StatePaused, To: c.state(now, ceiling), Limit: limit, NewLimit: limit, Ceiling: ceiling}, true
}
