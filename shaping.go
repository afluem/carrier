package carrier

import (
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/afluem/bounce"
)

// Class is what a failure says about the path from a source address to a
// mailbox provider. The values are a contract
// for stored events: a new one may be added, a value is never renamed.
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

// Scope is what a receiver limits, as its reply names it. The values are a contract
// for stored events: a new one may be added, a value is never renamed.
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
	// Rule names the rule that matched, "" for none. Rule names are a
	// contract for stored events, as Class values are.
	Rule string
	// Reference is where the rule's action comes from: a URL of the
	// receiver's documentation, or "practice" and "proposal" for values
	// no receiver documents.
	Reference string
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
	googleGuidelines  = "https://support.google.com/a/answer/81126"
	outlookPostmaster = "https://substrate.office.com/ip-domain-management-snds/postmaster/troubleshooting"
	googleErrors      = "https://knowledge.workspace.google.com/admin/support/troubleshooting/gmail-smtp-errors-and-codes"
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
	{name: "outlook-rate", tokens: []string{"RP-001", "RP-002"}, class: ClassThrottle, scope: ScopeIP, pause: time.Hour, source: "proposal"},
	{name: "outlook-rp-connections", tokens: []string{"RP-003"}, class: ClassConnection, scope: ScopeIP, source: outlookPostmaster},
	{name: "outlook-connections", enhanced: []string{"4.7.652"}, class: ClassConnection, scope: ScopeIP, source: "practice"},
	{name: "orange-connections", tokens: []string{"OFR002_104", "OFR004_104"}, class: ClassConnection, scope: ScopeIP, source: orangePostmaster},
	{name: "too-many-connections", tokens: []string{"too many connections"}, class: ClassConnection, scope: ScopeIP, source: "practice"},
}

// Classify says what a failure means for the path it happened on. Rules
// are tried in order, each by its enhanced status codes or its provider
// tokens in the reply text, and the first that matches decides; a reply
// no rule names is a connection signal at the greeting or EHLO and a
// deferral after. A connection that failed without a reply is a
// connection signal; a TLS failure, a permanent reply, an address
// Engine.Destination refused, an invalid address or HELO name, and a
// pause or rate the path applied are ClassNone.
func Classify(e *Error) Signal {
	switch {
	case e == nil, !e.Temporary:
		return Signal{}
	case errors.Is(e, ErrTLSHandshake), errors.Is(e, ErrNoStartTLS), errors.Is(e, ErrClosed), errors.Is(e, ErrDestination), errors.Is(e, ErrAddress):
		return Signal{}
	case e.Reply.Code == 0:
		if e.Session && (e.Stage == bounce.StageConnect || e.Stage == bounce.StageHELO) {
			return Signal{Class: ClassConnection, Scope: ScopeIP, Rule: "connect", Reference: "practice"}
		}
		return Signal{}
	}
	text := strings.ToLower(e.Reply.Text)
	for _, r := range shapingRules {
		if !matches(r, e.Reply.Enhanced, text) {
			continue
		}
		sig := Signal{Class: r.class, Scope: r.scope, Pause: r.pause, Rule: r.name, Reference: r.source}
		if r.name == "gmail-rate" && (strings.Contains(text, "dkim domain") || strings.Contains(text, "spf domain")) {
			sig.Scope = ScopeDomain
		}
		return sig
	}
	if e.Stage == bounce.StageConnect || e.Stage == bounce.StageHELO {
		return Signal{Class: ClassConnection, Scope: ScopeIP, Rule: "greeting", Reference: "practice"}
	}
	return Signal{Class: ClassDeferral, Scope: ScopeIP, Rule: "deferral", Reference: "proposal"}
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

// State is where a path stands. The values are a contract
// for stored events: a new one may be added, a value is never renamed.
type State string

// States of a path.
const (
	// StateNormal: the path may use its full ceilings.
	StateNormal State = "normal"
	// StateRamping: the path is held below a ceiling, by its controllers
	// after a signal or by an Override, and climbs back as deliveries stay
	// clean.
	StateRamping State = "ramping"
	// StatePaused: the path opens no session until its pause ends.
	StatePaused State = "paused"
)

// Shaping defaults.
const (
	// InitialConnections is where a new path starts, or its ceiling when
	// that is lower (Postfix's initial destination concurrency).
	InitialConnections = 5
)

// deferralWindow, deferralMinAttempts and deferralRatio decide when
// unnamed deferrals open one fewer connection: at least
// deferralMinAttempts transactions in the window, of which at least
// deferralRatio deferred.
const (
	deferralWindow      = 5 * time.Minute
	deferralMinAttempts = 20
	deferralRatio       = 0.5
)

// Transition is a change of a path's state, connection limit or rate, or
// of the overrides that hold it.
type Transition struct {
	At       time.Time
	Source   netip.Addr
	Provider string
	From, To State
	// OldLimit and NewLimit are the connection limit before and after;
	// Ceiling is the configured maximum.
	OldLimit, NewLimit, Ceiling int
	// OldRate and NewRate are the messages a second before and after, 0
	// for no limit; RateCeiling is the configured maximum.
	OldRate, NewRate, RateCeiling float64
	// Signal is the classified failure that caused the change; ClassNone
	// for a step back up, a pause that ended or an Override.
	Signal Signal
	// Enhanced is the enhanced status code of the reply behind Signal,
	// such as "4.7.28", when it had one.
	Enhanced string
	// Until is when a pause ends.
	Until time.Time
	// Cause is what made the change. Actor and Override name who changed
	// the path through which Override, and Reason why: the override's
	// reason when it was set, changed or expired, the canceller's when
	// it was cancelled. All three are empty for the Engine's own
	// controllers.
	Cause    Cause
	Actor    string
	Override string
	Reason   string
}

// Cause is what made a Transition. The values are a contract for stored
// events: a new one may be added, a value is never renamed.
type Cause string

// Causes of a Transition.
const (
	// CauseSignal: a signal lowered the connection limit or rate, or
	// paused the path (Transition.Signal).
	CauseSignal Cause = "signal"
	// CauseRamp: clean deliveries raised the connection limit, or a clean
	// interval the rate, or a ceiling changed.
	CauseRamp Cause = "ramp"
	// CausePauseEnded: a pause from a signal ended.
	CausePauseEnded Cause = "pause-ended"
	// CauseOverrideSet: Engine.Override or SetOverrides added an override,
	// whether or not it lowers a limit yet.
	CauseOverrideSet Cause = "override-set"
	// CauseOverrideChanged: an override with a Key in force got new
	// fields.
	CauseOverrideChanged Cause = "override-changed"
	// CauseOverrideCancelled: CancelOverride or SetOverrides ended an
	// override before its end.
	CauseOverrideCancelled Cause = "override-cancelled"
	// CauseOverrideExpired: an override reached its Until.
	CauseOverrideExpired Cause = "override-expired"
	// CausePathPruned: the path went unused for Engine.PathTTL with no
	// session, pause or override, and the Engine forgot it; its next use
	// starts at InitialConnections and the rate ceiling.
	CausePathPruned Cause = "path-pruned"
)

// PathStatus is the shaping state of one path, for inspection.
type PathStatus struct {
	Source   netip.Addr
	Provider string
	State    State
	// Limit is the connection limit now; Ceiling the configured maximum;
	// Open the sessions open, Idle those of them waiting for a message.
	Limit, Ceiling, Open, Idle int
	// Rate is the messages a second now, RateCeiling the configured
	// maximum; 0 is no limit.
	Rate, RateCeiling float64
	// Until is when a pause ends: the later of SignalUntil, the end of
	// the pause a signal set, and OverrideUntil, the end of the latest
	// override pause, PauseOverride. Cancelling that override leaves the
	// path paused until SignalUntil, if it is later than now.
	Until, SignalUntil, OverrideUntil time.Time
	PauseOverride                     string
	// LimitBy is what sets Limit, and LimitOverride the override when one
	// does. Learned is the controller's limit before the overrides; it
	// rises by one after CleanToRaise more clean deliveries (Clean so
	// far), 0 at the ceiling.
	LimitBy                      Bound
	LimitOverride                string
	Learned, Clean, CleanToRaise int
	// RateBy is what sets Rate, and RateOverride the override when one
	// does. LearnedRate is the controller's rate before the overrides; it
	// steps up by RateStep at NextRateStep while below RateCeiling, zero
	// at the ceiling.
	RateBy       Bound
	RateOverride string
	LearnedRate  float64
	NextRateStep time.Time
	// Last is the signal of the last decrease or pause.
	Last Signal
	// Overrides are the overrides in force on the path, those that name
	// every source or every provider included.
	Overrides []Override
}

// controller is the adaptive connection limit of one path: slow start to
// the ceiling by one connection per window of clean deliveries (as many
// as the limit), one fewer on a connection signal or a deferral window,
// and a pause that restarts at one connection on a throttle signal.
type controller struct {
	limit    int
	clean    int
	until    time.Time
	last     Signal
	window   time.Time
	attempts int
	deferred int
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
// returns its signal.
func (c *controller) observe(now time.Time, ceiling int, delivered bool, e *Error) Signal {
	c.current(ceiling)
	sig := Classify(e)
	if now.Sub(c.window) >= deferralWindow {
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
		if c.attempts >= deferralMinAttempts && float64(c.deferred) >= deferralRatio*float64(c.attempts) {
			c.limit = max(1, c.limit-1)
			c.clean, c.last = 0, sig
			c.window, c.attempts, c.deferred = now, 0, 0
		}
	}
	return sig
}
