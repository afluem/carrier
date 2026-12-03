package carrier

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/afluem/bounce"
)

// Defaults of Engine.
const (
	DefaultConnections        = 5
	DefaultMessagesPerSession = 10
	DefaultIdleTimeout        = 30 * time.Second
	DefaultPathTTL            = 24 * time.Hour
	DefaultAttemptTimeout     = 5 * time.Minute
	// DefaultMaxAddresses and DefaultMaxSessions bound one attempt as
	// Postfix's smtp_mx_address_limit and smtp_mx_session_limit do.
	DefaultMaxAddresses = 5
	DefaultMaxSessions  = 2
	// RecordTries is how many times Once calls Queue.Record for one
	// outcome, each within RecordTimeout, before OnRecordError.
	RecordTries     = 3
	RecordTimeout   = 10 * time.Second
	DefaultBatch    = 100
	DefaultInterval = time.Second
)

// Source is where a message leaves from.
type Source struct {
	// Addr is the public address receivers see. Sessions and connection
	// limits are kept per Addr; the zero Addr is one source of its own.
	Addr netip.Addr
	// Local is the local address the connection leaves from, such as the
	// private address behind Addr; nil lets the system pick.
	Local net.Addr
	// HELO is the name sent in EHLO, the reverse DNS name of Addr; empty
	// takes the Engine's Dialer.HELO.
	HELO string
}

// Item is one queued message to the recipients of one domain.
type Item struct {
	ID      string
	Domain  string
	Message Message
	// Claim is the queue's token for this claim of the item: Queue.Claim
	// sets it, a later claim of the same item gets another, and the Engine
	// hands it back to Record unchanged, so the queue can tell a stale
	// claim's outcome from the current one's. Empty when the queue does
	// not fence its claims.
	Claim string
	// Force sends the item through the pause and rate the Engine set on
	// its path after a throttle signal, as a test send asks. An Override's
	// pause, rate and connection limit still apply.
	Force bool
}

// Queue holds the items an Engine delivers. Package queuetest checks an
// implementation against this contract.
type Queue interface {
	// Claim takes up to max items that are due and keeps other claimers
	// from taking them until Record or the queue's lease runs out. Its
	// order decides fairness between destinations: an item waiting for a
	// session on a busy path holds its place in the batch, so a claim
	// should cap the items of one provider (or domain, or tenant) it
	// returns rather than hand out a backlog of one.
	Claim(ctx context.Context, max int) ([]Item, error)
	// Record stores the outcome of an item's attempt and ends its claim.
	// A delivered or bounced item is never claimed again; a deferred item
	// is due again at Outcome.NotBefore when set, else when the queue's
	// own backoff says. An Outcome.Uncertain item may already be with its
	// recipients; whether to retry it is the queue's choice. Record is
	// idempotent: the Engine retries it after an error, so the same outcome
	// may come twice. A delivered or bounced outcome ends the item even
	// after its lease ran out and another claim took it, and a deferred
	// outcome recorded after it does not bring the item back. A deferred
	// outcome whose Item.Claim is not the item's current claim comes from
	// an attempt whose lease ran out and changes nothing: the item may be
	// in another claimer's hands.
	Record(ctx context.Context, item Item, out Outcome) error
}

// Reason is why an attempt came to its Status. The values are a contract
// for stored events: a new one may be added, a value is never renamed.
type Reason string

// Reasons of an Outcome.
const (
	// ReasonDelivered: a server took the message.
	ReasonDelivered Reason = "delivered"
	// ReasonRefused: a server answered with a refusal (Err.Reply).
	ReasonRefused Reason = "refused"
	// ReasonSession: the session failed without a reply before the end
	// of data, on every address tried.
	ReasonSession Reason = "session"
	// ReasonUnconfirmed: no reply after the end of data (ErrUnconfirmed).
	ReasonUnconfirmed Reason = "unconfirmed"
	// ReasonSignalPause: the path is paused after a throttle signal.
	ReasonSignalPause Reason = "paused-signal"
	// ReasonOverridePause: an override pauses the path (Outcome.Override).
	ReasonOverridePause Reason = "paused-override"
	// ReasonRate: the path's rate has no room (ErrRateLimited);
	// Outcome.Override is set when an override's rate is the binding one.
	ReasonRate Reason = "rate"
	// ReasonRoute: Engine.Route failed or deferred the item (DeferUntil).
	ReasonRoute Reason = "route"
	// ReasonAdmit: Engine.Admit deferred the item (DeferUntil).
	ReasonAdmit Reason = "admit"
	// ReasonDNS: the MX or address lookup failed, the domain has a null
	// MX or no mail host, or no host has an address of the source's
	// family.
	ReasonDNS Reason = "dns"
	// ReasonPolicyLookup: Engine.TLSPolicy failed.
	ReasonPolicyLookup Reason = "tls-policy-lookup"
	// ReasonPolicy: the enforced TLS policy names no mail host of the
	// domain (ErrPolicyHosts).
	ReasonPolicy Reason = "tls-policy"
	// ReasonInvalid: an address or the HELO name cannot go in an SMTP
	// command (ErrAddress), or the message holds a bare CR (ErrBareCR).
	ReasonInvalid Reason = "invalid"
	// ReasonDestination: Engine.Destination refused every address of the
	// domain's mail hosts (ErrDestination), such as an MX pointing at a
	// private address; a failed session to an allowed address takes
	// precedence.
	ReasonDestination Reason = "destination"
	// ReasonCanceled: the context ended the attempt.
	ReasonCanceled Reason = "canceled"
	// ReasonTimeout: no session was free within Engine.AttemptTimeout
	// (ErrAttemptTimeout).
	ReasonTimeout Reason = "timeout"
	// ReasonExpired: the queue gave up on an item still deferred after
	// its maximum age and recorded it as bounced; the Engine never sets
	// it.
	ReasonExpired Reason = "expired"
)

// Status is what an attempt came to.
type Status string

// Statuses of an Outcome.
const (
	// StatusDelivered: a server took the message for at least one
	// recipient; Result.Refused lists the others, and those refused for
	// now are the caller's to queue again.
	StatusDelivered Status = "delivered"
	// StatusBounced: the message cannot be delivered; Err says why. When
	// every recipient was refused, every refusal was permanent; one
	// temporary refusal makes the item deferred.
	StatusBounced Status = "bounced"
	// StatusDeferred: the message may go out on a later attempt; Err is the
	// last failure.
	StatusDeferred Status = "deferred"
)

// Outcome is the result of one attempt to deliver an Item.
type Outcome struct {
	Status Status
	// Result is the server's answer when the message was delivered, and
	// the recipients the last transaction refused whatever the status.
	Result Result
	// Err is the failure that decided a bounce or a deferral.
	Err *Error
	// Source is where the attempt left from.
	Source Source
	// Sessions are the transactions of the attempt, in order, a failed
	// connection included.
	Sessions []SessionLog
	// NotBefore, when set, is the earliest time a deferred item is worth
	// another attempt: the end of the pause of its path. The queue should
	// not add its own backoff on top of it.
	NotBefore time.Time
	// Signal is Err classified for shaping; a pause or rate the path
	// already applied is ClassNone. A signal with ScopeDomain limits the
	// sending domain on every path, which only the queue sees whole.
	Signal Signal
	// Provider is the provider of the item's path, as Paths and
	// Transition name it; empty when the attempt ended before the MX
	// lookup named it.
	Provider string
	// Reason is why the attempt came to its Status, one of the Reason
	// values; Override is the ID of the override that held the item, when
	// one did.
	Reason   Reason
	Override string
	// Uncertain means the attempt ended on ErrUnconfirmed: the server may
	// have accepted the message although the status is deferred. Carrier
	// does not resend it within the attempt; the queue chooses to retry
	// later, accepting a possible duplicate, or to hold it for a person.
	Uncertain bool
}

// Line is one line of a session's trace.
type Line struct {
	From string
	Text string
	Took time.Duration
}

// SessionLog is one transaction of an attempt, or one connection that
// failed before it.
type SessionLog struct {
	Source  netip.Addr
	Host    string
	Remote  string
	Started time.Time
	Took    time.Duration
	// Reused means the transaction ran on a session an earlier message
	// opened, so Lines start at MAIL and the TLS fields describe that
	// earlier setup.
	Reused          bool
	TLS             *tls.ConnectionState
	Verified        bool
	OfferedStartTLS bool
	// Policy is the recipient domain's TLS policy, nil when it has none;
	// TLSResult is what the connection came to under it, for TLS
	// reporting, unreported on a reused session.
	Policy    *TLSPolicy
	TLSResult TLSResult
	Lines     []Line
	// Err is the failure of the connection or the transaction, nil when
	// the server took the message.
	Err *Error
}

// Engine delivers the items of a Queue. Sessions stay open between
// messages to the same host and address from the same Source, up to
// MessagesPerSession each. Each path, a Source address and a provider,
// opens at most its adaptive limit of sessions at once: it starts at
// InitialConnections, adds one per window of clean deliveries up to
// Connections, opens one fewer on a connection signal, and pauses then
// restarts at one on a throttle signal (Classify). An Engine holds this
// state in its process: two Engines sending from the same address each
// apply their own.
type Engine struct {
	Queue    Queue
	Resolver Resolver
	// Dialer is how sessions are opened: Port, TLS, RootCAs, timeouts,
	// and the HELO of a Source without one. Its LocalAddr and Trace are
	// ignored.
	Dialer Dialer
	// Route picks the Source of an item; nil sends every item from the
	// zero Source. An error defers the item without a session, until the
	// time DeferUntil gives it.
	Route func(ctx context.Context, item Item) (Source, error)
	// Admit, when set, is asked once the item's path (its Source.Addr and
	// provider) is known and the path's own pause and rate let it go, and
	// before any address lookup or session: the place for a budget or a
	// hold shared between Engines, kept by the caller. An error defers the
	// item with ReasonAdmit, until the time DeferUntil gives it, and gives
	// the path's rate back.
	Admit func(ctx context.Context, source netip.Addr, provider string, item Item) error
	// Providers are the mailbox providers the Engine knows; nil means
	// DefaultProviders. A path's provider is the first whose MX suffixes
	// match every mail host of the item's domain, else the Site of those
	// hosts.
	Providers []Provider
	// Provider, when set and not "", names the provider of a recipient
	// domain and its mail hosts in place of Providers; a name found in
	// Providers still takes its ceilings.
	Provider func(domain string, hosts []string) string
	// Connections is the ceiling of sessions open at once from source to
	// provider; nil, or a result below 1, takes the provider's
	// Connections, else DefaultConnections.
	Connections func(source netip.Addr, provider string) int
	// Rate is the ceiling of messages a second from source to provider;
	// nil, or a result of 0, takes the provider's Rate, else no limit. A
	// throttle signal cuts the path's rate by RateCut and each clean
	// RampInterval after its pause raises it by RateStep, back to the
	// ceiling.
	Rate func(source netip.Addr, provider string) float64
	// Destination says whether the Engine may connect to the address of a
	// mail host; nil is PublicOnly. Anyone who controls a recipient
	// domain chooses its MX addresses, so a refused address is skipped
	// without a connection or a signal, and an attempt with no address
	// left is deferred with ReasonDestination. Set it to allow private
	// relays or a test server on 127.0.0.1.
	Destination func(netip.Addr) bool
	// TLSPolicy, when set, returns the TLS policy of a recipient domain,
	// such as its cached MTA-STS policy, or nil for none. An enforced
	// policy limits delivery to the hosts it names over TLSRequired; an
	// error defers the item.
	TLSPolicy func(ctx context.Context, domain string) (*TLSPolicy, error)
	// OnTransition, when set, receives each change of a path's state,
	// connection limit or rate, outside the Engine's lock.
	OnTransition func(Transition)
	// MessagesPerSession is the most transactions one session carries to
	// a provider without its own MessagesPerSession.
	MessagesPerSession int
	// IdleTimeout is how long a session waits for the next message.
	IdleTimeout time.Duration
	// AttemptTimeout is how long an attempt may wait for a session before
	// it starts a transaction; then it is deferred with ReasonTimeout. A
	// transaction once started runs to its end under the Dialer's
	// timeouts, so a queue's lease must exceed AttemptTimeout plus one
	// transaction (DataTimeout and a few CommandTimeouts): with the
	// defaults, 5 + 4 minutes. 0 is DefaultAttemptTimeout.
	AttemptTimeout time.Duration
	// MaxAddresses is the most mail host addresses one attempt connects
	// to, and MaxSessions the most new sessions it opens that complete
	// the greeting and EHLO; past either, the attempt ends deferred with
	// its last error. They keep a domain with many unreachable or
	// failing hosts from holding an item for AttemptTimeout. 0 takes
	// DefaultMaxAddresses and DefaultMaxSessions.
	MaxAddresses int
	MaxSessions  int
	// PathTTL is how long a path stays unused before the Engine forgets
	// what it learned, if it has no session, pause or override then; 0 is
	// DefaultPathTTL.
	PathTTL time.Duration
	// Batch is the most items in flight at once: Once claims Batch, Run
	// keeps up to Batch in flight.
	Batch int
	// Interval is the pause after a claim that found fewer items than it
	// asked for.
	Interval time.Duration
	// Clock is the time the Engine shapes by: limits, pauses, overrides,
	// AttemptTimeout, and its waits for a rate, a session and Interval.
	// Nil is Now, else the system clock. Session I/O deadlines stay on the
	// system clock.
	Clock Clock
	// Now is the time when Clock is nil; its waits use the system clock.
	Now func() time.Time
	// Rand orders mail hosts of equal preference and makes override IDs;
	// nil is the global source (crypto/rand for IDs). A seeded Rand with
	// a Clock replays a run: the same transitions, the same IDs.
	Rand *rand.Rand
	Log  *slog.Logger
	// OnRecordError receives an outcome that Queue.Record refused
	// RecordTries times, so the caller can keep it (a local spool) and
	// record it later; the item may be claimed again once its lease runs
	// out, and a delivered one delivered twice.
	OnRecordError func(Item, Outcome, error)

	mu        sync.Mutex
	pools     map[poolKey]*pool
	swept     time.Time
	closed    bool
	rmu       sync.Mutex
	overrides []Override
	// omu orders the writes to overrides, so a Key is looked up and
	// applied in one step.
	omu sync.Mutex
	// qmu guards quitting, the sessions closing in the background, and
	// quitDone, closed when the last of them is.
	qmu      sync.Mutex
	quitting int
	quitDone chan struct{}
}

type poolKey struct {
	source   netip.Addr
	provider string
}

type pool struct {
	open    int
	idle    []*conn
	wake    chan struct{}
	ctl     controller
	rate    rateCtl
	seen    limits
	seenSet bool
	// held are the overrides that held the path at the last refresh, to
	// tell an expiry.
	held []Override
	used time.Time
}

// route is where the attempts of one item leave from and under which
// policy.
type route struct {
	src    Source
	key    poolKey
	policy *TLSPolicy
	force  bool
	// startBy is the latest time a transaction may start.
	startBy time.Time
}

type conn struct {
	s    *Session
	host string
	addr netip.Addr
	uses int
	used time.Time

	mu  sync.Mutex
	log *SessionLog
}

func (c *conn) line(from, text string, took time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.log != nil {
		c.log.Lines = append(c.log.Lines, Line{From: from, Text: text, Took: took})
	}
}

func (c *conn) setLog(l *SessionLog) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = l
}

// Run delivers until ctx ends, then waits for the items in flight and
// calls Close. Ending ctx stops the waits (for a rate, a session, a
// claim) at once; a transaction whose DATA the server answered runs to
// its reply, so Run returns within the Dialer's DataTimeout. It keeps up to Batch items in flight and claims more once
// half of them are done, so a slow item holds only its own place; when
// the queue has fewer than it asked for, it claims again after Interval.
// It keeps sessions for reuse again, after an earlier Close.
func (e *Engine) Run(ctx context.Context) error {
	e.mu.Lock()
	e.closed = false
	e.mu.Unlock()
	defer e.Close()
	batch := e.batch()
	sem := make(chan struct{}, batch)
	done := make(chan struct{}, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		free := batch - len(sem)
		short := false
		if 2*free >= batch {
			items, err := e.Queue.Claim(ctx, free)
			if err != nil && ctx.Err() == nil {
				e.log().Error("carrier: claim", "error", err)
			}
			for _, it := range items {
				sem <- struct{}{}
				wg.Go(func() {
					e.handle(ctx, it)
					<-sem
					select {
					case done <- struct{}{}:
					default:
					}
				})
			}
			short = len(items) < free
			if !short {
				continue
			}
		}
		e.sweep(false)
		var next <-chan struct{}
		var tick <-chan time.Time
		if short {
			tick = e.after(e.interval())
		} else {
			next = done
		}
		select {
		case <-ctx.Done():
			return nil
		case <-next:
		case <-tick:
		}
	}
}

// Once claims up to Batch items, delivers them at once and records each
// outcome. It returns how many items it claimed, once all are recorded.
// Like Run, it first closes the idle sessions past IdleTimeout and
// forgets the paths unused for PathTTL, at most once a minute.
func (e *Engine) Once(ctx context.Context) (int, error) {
	e.sweep(false)
	items, err := e.Queue.Claim(ctx, e.batch())
	if err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	for _, it := range items {
		wg.Go(func() { e.handle(ctx, it) })
	}
	wg.Wait()
	return len(items), nil
}

// handle delivers it and records its outcome.
func (e *Engine) handle(ctx context.Context, it Item) {
	out := e.Deliver(ctx, it)
	e.record(context.WithoutCancel(ctx), it, out)
}

// recordBackoff is the wait before each retry of Record.
var recordBackoff = [RecordTries - 1]time.Duration{100 * time.Millisecond, 400 * time.Millisecond}

// record stores out with Queue.Record, retrying RecordTries times, and
// hands a last failure to OnRecordError.
func (e *Engine) record(ctx context.Context, it Item, out Outcome) {
	var err error
	for try := range RecordTries {
		if try > 0 {
			<-e.after(recordBackoff[try-1])
		}
		tctx, cancel := context.WithTimeout(ctx, RecordTimeout)
		err = e.Queue.Record(tctx, it, out)
		cancel()
		if err == nil {
			return
		}
		e.log().Warn("carrier: record", "item", it.ID, "try", try+1, "error", err)
	}
	e.log().Error("carrier: record", "item", it.ID, "status", out.Status, "error", err)
	if e.OnRecordError != nil {
		e.OnRecordError(it, out, err)
	}
}

// Close ends every idle session with QUIT, at once, and returns when they
// and the sessions already closing are closed, within one CommandTimeout;
// each session in use ends when its delivery ends, and Close does not
// wait for those. After Close, a Deliver still opens sessions but keeps
// none for reuse, until Run.
func (e *Engine) Close() {
	e.mu.Lock()
	e.closed = true
	var idle []*conn
	for _, p := range e.pools {
		idle = append(idle, p.idle...)
		p.open -= len(p.idle)
		p.idle = nil
	}
	e.mu.Unlock()
	e.quit(idle...)
	e.qmu.Lock()
	if e.quitting == 0 {
		e.qmu.Unlock()
		return
	}
	if e.quitDone == nil {
		e.quitDone = make(chan struct{})
	}
	done := e.quitDone
	e.qmu.Unlock()
	<-done
}

// quit ends each session with QUIT in the background, each within its
// CommandTimeout, so a server that never answers QUIT holds neither the
// item's outcome nor the other sessions; Close waits for them.
func (e *Engine) quit(cs ...*conn) {
	if len(cs) == 0 {
		return
	}
	e.qmu.Lock()
	e.quitting += len(cs)
	e.qmu.Unlock()
	for _, c := range cs {
		go func() {
			_ = c.s.Close()
			e.qmu.Lock()
			defer e.qmu.Unlock()
			e.quitting--
			if e.quitting == 0 && e.quitDone != nil {
				close(e.quitDone)
				e.quitDone = nil
			}
		}()
	}
}

// Deliver makes one attempt at item: its Source from Route, the mail
// hosts of its domain by preference, and each address of each host in
// turn until a server answers for the message. A failure of the session
// tries the next address; a reply to the message decides.
func (e *Engine) Deliver(ctx context.Context, item Item) Outcome {
	out := e.deliver(ctx, item)
	out.Signal = Classify(out.Err)
	out.Uncertain = errors.Is(out.Err, ErrUnconfirmed)
	if out.Reason == "" {
		out.Reason, out.Override = reasonOf(out)
	}
	if out.Reason == ReasonSession && ctx.Err() != nil {
		out.Reason = ReasonCanceled
	}
	return out
}

func (e *Engine) deliver(ctx context.Context, item Item) Outcome {
	start := e.now()
	var src Source
	if e.Route != nil {
		var err error
		if src, err = e.Route(ctx, item); err != nil {
			out := Outcome{Status: StatusDeferred, Reason: ReasonRoute, Err: &Error{Stage: bounce.StageConnect, Temporary: true, Err: err}}
			var d *deferral
			if errors.As(err, &d) {
				out.NotBefore = d.until
			}
			return out
		}
	}
	out := Outcome{Source: src}
	hosts, err := mailHosts(ctx, e.Resolver, item.Domain, e.shuffle)
	if err != nil {
		out.Err = asError(err)
		out.Status, out.Reason = statusOf(out.Err), ReasonDNS
		return out
	}
	key := poolKey{source: src.Addr, provider: e.provider(item.Domain, hosts)}
	out.Provider = key.provider
	at, spent, err := e.admit(ctx, key, item.Force)
	if err != nil {
		out.Status, out.NotBefore, out.Err = StatusDeferred, at, asError(err)
		return out
	}
	if e.Admit != nil {
		if err := e.Admit(ctx, key.source, key.provider, item); err != nil {
			e.refund(key, spent)
			out.Status, out.Reason, out.Err = StatusDeferred, ReasonAdmit, &Error{Stage: bounce.StageConnect, Temporary: true, Err: err}
			var d *deferral
			if errors.As(err, &d) {
				out.NotBefore = d.until
			}
			return out
		}
	}
	timeout := e.AttemptTimeout
	if timeout <= 0 {
		timeout = DefaultAttemptTimeout
	}
	r := route{src: src, key: key, force: item.Force, startBy: start.Add(timeout)}
	if e.TLSPolicy != nil {
		if r.policy, err = e.TLSPolicy(ctx, item.Domain); err != nil {
			out.Status, out.Reason, out.Err = StatusDeferred, ReasonPolicyLookup, &Error{Stage: bounce.StageConnect, Temporary: true, Err: fmt.Errorf("TLS policy of %s: %w", item.Domain, err)}
			return out
		}
	}
	if r.policy.enforced() {
		hosts = slices.DeleteFunc(hosts, func(h string) bool { return !r.policy.Matches(h) })
		if len(hosts) == 0 {
			out.Status, out.Reason, out.Err = StatusDeferred, ReasonPolicy, &Error{Stage: bounce.StageConnect, Temporary: true, Err: fmt.Errorf("%w: %s names %s", ErrPolicyHosts, item.Domain, strings.Join(r.policy.MX, ", "))}
			return out
		}
	}
	network := "ip4"
	if src.Addr.Is6() && !src.Addr.Is4In6() {
		network = "ip6"
	}
	out.Status, out.Reason = StatusDeferred, ReasonDNS
	out.Err = &Error{Stage: bounce.StageConnect, Temporary: true, Session: true, Err: fmt.Errorf("no mail host of %s has an %s address", item.Domain, network)}
	tried, opened := 0, 0
	for _, host := range hosts {
		if tried >= e.maxAddresses() || opened >= e.maxSessions() {
			break
		}
		addrs, err := e.Resolver.LookupNetIP(ctx, network, host)
		if err != nil {
			out.Err, out.Reason = lookupError("look up "+host, err), ReasonDNS
			continue
		}
		for _, addr := range addrs {
			if !e.destination(addr) {
				if len(out.Sessions) == 0 {
					out.Status, out.Reason = StatusDeferred, ""
					out.Err = &Error{Stage: bounce.StageConnect, Temporary: true, Session: true, Err: fmt.Errorf("%w: %s of %s", ErrDestination, addr, host)}
				}
				continue
			}
			if tried >= e.maxAddresses() || opened >= e.maxSessions() {
				return out
			}
			tried++
			final := e.attempt(ctx, item, r, host, addr, &out, &opened)
			if final {
				return out
			}
		}
	}
	return out
}

// attempt sends item over one session to addr of host, recording each
// transaction in out. final means out stands; otherwise the next address
// is tried. A reused session that fails without a reply is replaced once
// by a new one to the same address. opened counts the new sessions it
// set up, for MaxSessions.
func (e *Engine) attempt(ctx context.Context, item Item, r route, host string, addr netip.Addr, out *Outcome, opened *int) bool {
	key := r.key
	out.Reason = ""
	for fresh := false; ; fresh = true {
		c, err := e.session(ctx, r, host, addr, fresh, out)
		if err != nil {
			out.Status, out.Err = StatusDeferred, asError(err)
			if errors.Is(err, ErrPaused) {
				out.NotBefore, _ = e.paused(key)
				return true
			}
			return ctx.Err() != nil
		}
		l := c.log
		if !l.Reused {
			*opened++
		}
		res, err := c.s.Send(ctx, item.Message)
		c.uses++
		l.Took = e.now().Sub(l.Started)
		c.setLog(nil)
		if err == nil {
			out.Sessions = append(out.Sessions, *l)
			out.Status, out.Result, out.Err = StatusDelivered, res, nil
			e.observe(key, true, nil)
			e.release(key, c, true)
			return true
		}
		se := asError(err)
		e.observe(key, false, se)
		l.Err = se
		out.Sessions = append(out.Sessions, *l)
		out.Err, out.Result = se, res
		out.Status = statusOf(se)
		keep := se.Reply.Code != 0 && se.Stage != bounce.StageDATA && se.Stage != bounce.StageMessage && c.s.Reset(ctx) == nil
		e.release(key, c, keep)
		if until, ok := e.paused(key); ok && se.Temporary {
			out.NotBefore = until
			return true
		}
		switch {
		case !se.Temporary, errors.Is(se, ErrUnconfirmed):
			return true
		case se.Session || se.Reply.Code == 0:
			if l.Reused && !fresh && ctx.Err() == nil {
				continue
			}
			return ctx.Err() != nil
		}
		return true
	}
}

// session returns a session to addr of host whose log is a new
// SessionLog: an idle one unless fresh, else a new connection. A failed
// connection is added to out.Sessions. With TLSOpportunistic a failed
// handshake is tried once more in clear text.
func (e *Engine) session(ctx context.Context, r route, host string, addr netip.Addr, fresh bool, out *Outcome) (*conn, error) {
	src, key := r.src, r.key
	c, err := e.acquire(ctx, key, host, addr, fresh, r.force, r.policy.enforced(), r.startBy)
	if err != nil {
		var pe *Error
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, &Error{Stage: bounce.StageConnect, Temporary: true, Err: err}
	}
	l := &SessionLog{Source: src.Addr, Host: host, Started: e.now(), Policy: r.policy}
	if c != nil {
		l.Reused, l.Remote = true, c.s.Remote()
		l.TLS, l.Verified, l.OfferedStartTLS = c.s.TLS(), c.s.Verified(), c.s.OfferedStartTLS()
		c.setLog(l)
		return c, nil
	}
	mode := e.Dialer.TLS
	if r.policy.enforced() {
		mode = TLSRequired
	}
	for {
		c = &conn{host: host, addr: addr}
		c.setLog(l)
		d := e.Dialer
		d.LocalAddr, d.TLS, d.Trace = src.Local, mode, c.line
		if src.HELO != "" {
			d.HELO = src.HELO
		}
		s, err := d.Dial(ctx, host, addr)
		if err == nil {
			c.s = s
			l.Remote = s.Remote()
			l.TLS, l.Verified, l.OfferedStartTLS = s.TLS(), s.Verified(), s.OfferedStartTLS()
			l.TLSResult = tlsResult(s, nil, mode, host, r.policy, e.Dialer.RootCAs)
			return c, nil
		}
		se := asError(err)
		l.Err, l.Took, l.Remote = se, e.now().Sub(l.Started), se.Reply.Remote
		l.TLSResult = tlsResult(nil, err, mode, host, r.policy, e.Dialer.RootCAs)
		c.setLog(nil)
		out.Sessions = append(out.Sessions, *l)
		e.observe(key, false, se)
		if mode != TLSOpportunistic || !errors.Is(err, ErrTLSHandshake) {
			e.release(key, nil, false)
			return nil, se
		}
		mode = TLSOff
		l = &SessionLog{Source: src.Addr, Host: host, Started: e.now(), Policy: r.policy}
	}
}

// acquire returns an idle session to addr of host, or nil with a slot to
// open one. A full pool closes an idle session to another address, else
// waits until a session is released, until startBy (ErrAttemptTimeout).
// A paused path returns ErrPaused.
func (e *Engine) acquire(ctx context.Context, key poolKey, host string, addr netip.Addr, fresh, force, verified bool, startBy time.Time) (*conn, error) {
	for {
		left := startBy.Sub(e.now())
		if left <= 0 {
			return nil, &Error{Stage: bounce.StageConnect, Temporary: true, Err: ErrAttemptTimeout}
		}
		var stale []*conn
		e.mu.Lock()
		p := e.pool(key)
		now := e.now()
		l, ts := e.refresh(p, key, now)
		until := l.until
		if force {
			until, _ = l.forced()
		}
		if !until.IsZero() {
			e.mu.Unlock()
			e.emit(key, ts)
			return nil, pausedError(until, l.binding(until, 0))
		}
		kept := p.idle[:0]
		for _, c := range p.idle {
			if now.Sub(c.used) >= e.idleTimeout() {
				stale = append(stale, c)
				p.open--
				continue
			}
			kept = append(kept, c)
		}
		p.idle = kept
		var got *conn
		slot := false
		for i, c := range p.idle {
			if !fresh && c.host == host && c.addr == addr && (!verified || c.s.Verified()) {
				got = c
				p.idle = append(p.idle[:i], p.idle[i+1:]...)
				break
			}
		}
		switch {
		case got != nil:
		case p.open < l.conns:
			p.open++
			slot = true
		case len(p.idle) > 0:
			stale = append(stale, p.idle[0])
			p.idle = p.idle[1:]
			slot = true
		}
		wake := p.wake
		e.mu.Unlock()
		e.emit(key, ts)
		e.quit(stale...)
		if got != nil || slot {
			return got, nil
		}
		select {
		case <-wake:
		case <-e.after(left):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// refund gives back the spent part of the path's rate that admit took
// for an item that did not go.
func (e *Engine) refund(key poolKey, spent time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.pool(key)
	p.rate.tat = p.rate.tat.Add(-spent)
}

// admit waits for room in the path's rate, up to RateWait. A paused path
// returns ErrPaused, a rate with no room within RateWait ErrRateLimited,
// both with the time worth trying again. A forced item obeys only the
// overrides' pause and rate.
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

// release gives a session back: kept idle when keep holds, it has
// messages left and the path's limit has room for it, else closed. A nil
// c gives back the slot of a failed connection.
func (e *Engine) release(key poolKey, c *conn, keep bool) {
	e.mu.Lock()
	p := e.pool(key)
	now := e.now()
	l, ts := e.refresh(p, key, now)
	closing := c != nil && !(keep && !e.closed && c.s.Usable() && c.uses < e.messagesPerSession(key) && p.open <= l.conns && l.state != StatePaused)
	if c != nil && !closing {
		c.used = now
		p.idle = append(p.idle, c)
	} else {
		p.open--
	}
	close(p.wake)
	p.wake = make(chan struct{})
	e.mu.Unlock()
	e.emit(key, ts)
	if closing {
		e.quit(c)
	}
}

func (e *Engine) ceiling(key poolKey) int {
	if e.Connections != nil {
		if n := e.Connections(key.source, key.provider); n > 0 {
			return n
		}
	}
	if p, ok := e.known(key.provider); ok && p.Connections > 0 {
		return p.Connections
	}
	return DefaultConnections
}

func (e *Engine) rateCeiling(key poolKey) float64 {
	if e.Rate != nil {
		if r := e.Rate(key.source, key.provider); r > 0 {
			return r
		}
	}
	if p, ok := e.known(key.provider); ok {
		return max(0, p.Rate)
	}
	return 0
}

func (e *Engine) providers() []Provider {
	if e.Providers == nil {
		return DefaultProviders
	}
	return e.Providers
}

// known returns the provider named name.
func (e *Engine) known(name string) (Provider, bool) {
	i := slices.IndexFunc(e.providers(), func(p Provider) bool { return p.Name == name })
	if i < 0 {
		return Provider{}, false
	}
	return e.providers()[i], true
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
		if ts[i].NewLimit < ts[i].Limit || l.state == StatePaused {
			ts[i].Cause, ts[i].Signal = CauseSignal, sig
			if err != nil {
				ts[i].Enhanced = err.Reply.Enhanced
			}
		}
	}
	if len(ts) > 0 {
		close(p.wake)
		p.wake = make(chan struct{})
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

// reasonOf is why out came to its status, when the step that decided it
// did not say.
func reasonOf(out Outcome) (Reason, string) {
	var p *pauseError
	var r *rateError
	switch {
	case out.Status == StatusDelivered:
		return ReasonDelivered, ""
	case errors.As(out.Err, &p) && p.override != "":
		return ReasonOverridePause, p.override
	case p != nil:
		return ReasonSignalPause, ""
	case errors.As(out.Err, &r):
		return ReasonRate, r.override
	case errors.Is(out.Err, ErrUnconfirmed):
		return ReasonUnconfirmed, ""
	case errors.Is(out.Err, ErrAttemptTimeout):
		return ReasonTimeout, ""
	case errors.Is(out.Err, context.Canceled), errors.Is(out.Err, context.DeadlineExceeded):
		return ReasonCanceled, ""
	case errors.Is(out.Err, ErrDestination):
		return ReasonDestination, ""
	case errors.Is(out.Err, ErrAddress), errors.Is(out.Err, ErrBareCR):
		return ReasonInvalid, ""
	case out.Err != nil && out.Err.Reply.Code != 0:
		return ReasonRefused, ""
	}
	return ReasonSession, ""
}

func (e *Engine) pool(key poolKey) *pool {
	if e.pools == nil {
		e.pools = map[poolKey]*pool{}
	}
	p, ok := e.pools[key]
	if !ok {
		p = &pool{wake: make(chan struct{})}
		e.pools[key] = p
	}
	p.used = e.now()
	return p
}

// sweepEvery is the least time between two sweeps from Run or Once.
const sweepEvery = time.Minute

// sweep closes the idle sessions past IdleTimeout and forgets the paths
// unused for PathTTL with no session, pause or override left, at most
// once per sweepEvery unless always, and emits their transitions.
func (e *Engine) sweep(always bool) {
	type gone struct {
		key poolKey
		ts  []Transition
	}
	var out []gone
	var stale []*conn
	e.mu.Lock()
	now := e.now()
	if always || now.Sub(e.swept) >= sweepEvery {
		e.swept = now
		ttl := e.PathTTL
		if ttl <= 0 {
			ttl = DefaultPathTTL
		}
		for k, p := range e.pools {
			kept := p.idle[:0]
			for _, c := range p.idle {
				if now.Sub(c.used) >= e.idleTimeout() {
					stale = append(stale, c)
					p.open--
					continue
				}
				kept = append(kept, c)
			}
			p.idle = kept
			if p.open > 0 || now.Sub(p.used) < ttl {
				continue
			}
			_, ts := e.refresh(p, k, now)
			if len(p.held) > 0 || now.Before(p.ctl.until) {
				out = append(out, gone{key: k, ts: ts})
				continue
			}
			if p.seenSet {
				fresh := &pool{}
				t := p.seen.diff(fresh.limits(now, e.ceiling(k), e.rateCeiling(k), nil), now)
				t.Cause = CausePathPruned
				ts = append(ts, t)
			}
			delete(e.pools, k)
			out = append(out, gone{key: k, ts: ts})
		}
	}
	e.mu.Unlock()
	e.quit(stale...)
	for _, g := range out {
		e.emit(g.key, g.ts)
	}
}

func (e *Engine) provider(domain string, hosts []string) string {
	if e.Provider != nil {
		if name := e.Provider(domain, hosts); name != "" {
			return name
		}
	}
	if p, ok := ProviderOf(e.providers(), hosts); ok {
		return p.Name
	}
	return Site(hosts)
}

// Clock is a source of time: Now, and After, a channel that receives
// once d has passed on that clock.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

func (e *Engine) now() time.Time {
	switch {
	case e.Clock != nil:
		return e.Clock.Now()
	case e.Now != nil:
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) after(d time.Duration) <-chan time.Time {
	if e.Clock != nil {
		return e.Clock.After(d)
	}
	return time.After(d)
}

// shuffle orders n items with Rand, else the global source.
func (e *Engine) shuffle(n int, swap func(i, j int)) {
	if e.Rand == nil {
		rand.Shuffle(n, swap)
		return
	}
	e.rmu.Lock()
	defer e.rmu.Unlock()
	e.Rand.Shuffle(n, swap)
}

// newID returns a new override ID: 16 hex digits from Rand, else from
// crypto/rand.
func (e *Engine) newID() string {
	id := make([]byte, 8)
	if e.Rand == nil {
		_, _ = cryptorand.Read(id)
		return hex.EncodeToString(id)
	}
	e.rmu.Lock()
	defer e.rmu.Unlock()
	binary.BigEndian.PutUint64(id, e.Rand.Uint64())
	return hex.EncodeToString(id)
}

func (e *Engine) destination(addr netip.Addr) bool {
	if e.Destination == nil {
		return PublicOnly(addr)
	}
	return e.Destination(addr)
}

func (e *Engine) log() *slog.Logger {
	if e.Log != nil {
		return e.Log
	}
	return slog.Default()
}

func (e *Engine) batch() int {
	if e.Batch > 0 {
		return e.Batch
	}
	return DefaultBatch
}

func (e *Engine) interval() time.Duration {
	if e.Interval > 0 {
		return e.Interval
	}
	return DefaultInterval
}

func (e *Engine) maxAddresses() int {
	if e.MaxAddresses > 0 {
		return e.MaxAddresses
	}
	return DefaultMaxAddresses
}

func (e *Engine) maxSessions() int {
	if e.MaxSessions > 0 {
		return e.MaxSessions
	}
	return DefaultMaxSessions
}

func (e *Engine) idleTimeout() time.Duration {
	if e.IdleTimeout > 0 {
		return e.IdleTimeout
	}
	return DefaultIdleTimeout
}

func (e *Engine) messagesPerSession(key poolKey) int {
	if p, ok := e.known(key.provider); ok && p.MessagesPerSession > 0 {
		return p.MessagesPerSession
	}
	if e.MessagesPerSession > 0 {
		return e.MessagesPerSession
	}
	return DefaultMessagesPerSession
}

func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Temporary: true, Err: err}
}

func statusOf(e *Error) Status {
	if e.Temporary {
		return StatusDeferred
	}
	return StatusBounced
}

// DeferUntil wraps err for a Route that holds an item until at, such as a
// source that sent its warm-up limit for the day: the item comes back
// deferred with Outcome.NotBefore at.
func DeferUntil(at time.Time, err error) error {
	return &deferral{until: at, err: err}
}

type deferral struct {
	until time.Time
	err   error
}

func (d *deferral) Error() string { return d.err.Error() }

func (d *deferral) Unwrap() error { return d.err }
