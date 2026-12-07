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
	// RecordTries is how many times Run and Once call Queue.Record for
	// one outcome, each within RecordTimeout, before OnRecordError.
	RecordTries     = 3
	RecordTimeout   = 10 * time.Second
	DefaultBatch    = 100
	DefaultInterval = time.Second
	// DefaultPerDomain is Engine.PerDomain when it is 0: twice
	// DefaultConnections, the same cap the shipped queues put on one
	// domain's claimed items.
	DefaultPerDomain = 2 * DefaultConnections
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

// ErrItem is the error of Item.Check: the item can never be delivered as
// it is. The shipped queues return it from Add, and Deliver bounces the
// item with ReasonInvalid before any lookup or session.
var ErrItem = errors.New("carrier: invalid item")

// ErrNoQueue is what Run and Once return when Engine.Queue is nil.
var ErrNoQueue = errors.New("carrier: Engine.Queue is nil")

// ErrBusy is the cause of a ReasonBusy deferral: Run or Once claimed an
// item of a domain that already had Engine.PerDomain items in flight.
var ErrBusy = errors.New("carrier: domain busy")

// Item is one queued message to the recipients of one domain.
type Item struct {
	// ID is the queue's name for the item; Add of the shipped queues sets
	// it, and the Engine only hands it back to Record and the log.
	ID string
	// Domain is the recipient domain, the part after the "@" of every
	// address in Message.To: the Engine looks up its mail hosts, and it
	// names the item's provider and path. A message to recipients of
	// several domains is one Item for each domain.
	Domain string
	// Message is the envelope and the message as it goes on the wire.
	Message Message
	// Claim is the queue's token for this claim of the item: Queue.Claim
	// sets it, a later claim of the same item gets another, and the Engine
	// hands it back to Record unchanged, so the queue can tell a stale
	// claim's outcome from the current one's. Empty when the queue does
	// not fence its claims.
	Claim string
	// Force sends the item through the pause and the rate cut the Engine
	// set on its path after a throttle signal, as a test send asks. The
	// path's rate ceiling (Engine.Rate or the provider's) and an
	// Override's pause, rate and connection limit still apply.
	Force bool
}

// Check reports why the item can never be delivered, as an error that
// wraps ErrItem and names the field to fix: an empty Domain, no
// recipient, or a recipient of another domain than Domain. The
// comparison ignores case and a trailing dot; a recipient without "@" is
// left to Session.Send (ErrAddress), and a pair with an
// internationalized name (non-ASCII or an "xn--" label) on either side
// is not compared.
func (it Item) Check() error {
	if it.Domain == "" {
		return fmt.Errorf("%w: Item.Domain is empty; set it to the recipients' domain", ErrItem)
	}
	if len(it.Message.To) == 0 {
		return fmt.Errorf("%w: Item.Message.To is empty", ErrItem)
	}
	domain := strings.TrimSuffix(it.Domain, ".")
	for _, to := range it.Message.To {
		i := strings.LastIndexByte(to, '@')
		if i < 0 {
			continue
		}
		d := strings.TrimSuffix(to[i+1:], ".")
		if strings.EqualFold(d, domain) || international(d) || international(domain) {
			continue
		}
		return fmt.Errorf("%w: recipient %q is not of Item.Domain %q; queue one Item for each recipient domain", ErrItem, to, it.Domain)
	}
	return nil
}

// international reports whether name has a non-ASCII byte or an A-label,
// so that it may equal a name spelled another way.
func international(name string) bool {
	for i := range len(name) {
		if name[i] >= 0x80 {
			return true
		}
	}
	return strings.Contains(strings.ToLower(name), "xn--")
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
	// command (ErrAddress), the message holds a bare CR (ErrBareCR), or
	// the item has no Domain, no recipient or a recipient of another
	// domain (ErrItem).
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
	// ReasonBusy: Run or Once claimed the item while its Domain had
	// Engine.PerDomain items in flight (ErrBusy); it is deferred without
	// a lookup or session until Interval later.
	ReasonBusy Reason = "busy"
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
	// Err is the failure that decided a bounce or a deferral, nil when
	// delivered. It is a pointer, not an error value: compare it with nil
	// before assigning or returning it as an error, since a nil *Error in
	// an error is not nil.
	Err *Error
	// Source is where the attempt left from.
	Source Source
	// Sessions are the transactions of the attempt, in order, a failed
	// connection included.
	Sessions []SessionLog
	// NotBefore, when set, is the earliest time a deferred item is worth
	// another attempt: the end of the pause of its path, the time its
	// rate has room, or the time DeferUntil gave Route or Admit. The
	// queue should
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

// TLSState is what a session's TLS negotiated, as a SessionLog keeps it.
type TLSState struct {
	// Version and CipherSuite are crypto/tls values, such as
	// tls.VersionTLS13.
	Version, CipherSuite uint16
	// ServerName is the name the session asked the server for (SNI).
	ServerName string
	// Certificates are the server's chain, leaf first, DER encoded; Verify
	// checks it through Session.TLS.
	Certificates [][]byte
}

func tlsState(cs *tls.ConnectionState) *TLSState {
	if cs == nil {
		return nil
	}
	st := &TLSState{Version: cs.Version, CipherSuite: cs.CipherSuite, ServerName: cs.ServerName}
	for _, c := range cs.PeerCertificates {
		st.Certificates = append(st.Certificates, slices.Clone(c.Raw))
	}
	return st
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
	Reused bool
	// TLS is what the session's TLS negotiated, nil in clear text.
	TLS             *TLSState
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
	Queue Queue
	// Resolver looks up mail hosts and their addresses; nil is
	// net.DefaultResolver.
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
	// DefaultProviders(). A path's provider is the first whose MX suffixes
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
	// MessagesPerSession is the most transactions one session from
	// source carries to provider; nil, or a result below 1, takes the
	// provider's MessagesPerSession, else DefaultMessagesPerSession.
	MessagesPerSession func(source netip.Addr, provider string) int
	// IdleTimeout is how long a session waits for the next message.
	IdleTimeout time.Duration
	// AttemptTimeout is how long an attempt may wait for a session before
	// it starts a transaction; then it is deferred with ReasonTimeout. A
	// transaction once started runs to its end under the Dialer's
	// timeouts, so a queue's lease must exceed AttemptTimeout plus one
	// transaction (DataTimeout twice and a CommandTimeout for each of
	// MAIL, DATA and every RCPT): with the defaults and one recipient,
	// 5 + 5.5 minutes. 0 is DefaultAttemptTimeout.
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
	// PerDomain is the most items of one Item.Domain that Run and Once
	// deliver at once, so one slow destination cannot take every place of
	// the batch. A claimed item over it is deferred with ReasonBusy, without
	// a lookup or session, until Interval later. 0 is DefaultPerDomain,
	// below 0 sets no cap. Keep it at or above the queue's own cap on one
	// domain, so the Engine never claims an item only to defer it, and
	// above the Connections of a path it serves.
	PerDomain int
	// Interval is the pause after a claim that found fewer items than it
	// asked for, and the longest Run waits with a place free before it
	// claims fewer items than a tenth of Batch.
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
	omu    sync.Mutex
	closer closer
	// helo warns once about an attempt with no HELO name.
	helo sync.Once
	// fmu guards flight, the items of each Item.Domain in flight.
	fmu    sync.Mutex
	flight map[string]int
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

// Run delivers until ctx ends, then waits for the items in flight and
// calls Close. Ending ctx stops the waits (for a rate, a session, a
// claim) at once; a transaction whose DATA the server answered runs to
// its reply, so Run returns within twice the Dialer's DataTimeout, the
// time Queue.Record takes and one CommandTimeout for Close. It keeps up
// to Batch items in flight, at most PerDomain of one domain, and claims
// more once a tenth of the batch is free, or after Interval with any
// place free, so a slow item holds only its own place; when the queue
// has fewer than it asked for, it claims again after Interval.
// It keeps sessions for reuse again, after an earlier Close. It returns
// at once with ErrNoQueue when Queue is nil, and with an error that wraps
// ErrAddress when Dialer.HELO cannot go in EHLO.
func (e *Engine) Run(ctx context.Context) error {
	if err := e.check(); err != nil {
		return err
	}
	e.mu.Lock()
	e.closed = false
	e.mu.Unlock()
	defer e.Close()
	batch := e.batch()
	least := max(1, batch/10)
	sem := make(chan struct{}, batch)
	done := make(chan struct{}, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	waited := false
	for {
		free := batch - len(sem)
		short := false
		if free >= least || (free > 0 && waited) {
			waited = false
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
		if !short {
			next = done
		}
		if short || free > 0 {
			tick = e.after(e.interval())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-next:
		case <-tick:
			waited = true
		}
	}
}

// Once claims up to Batch items, delivers them at once and records each
// outcome. It returns how many items it claimed, once all are recorded.
// Like Run, it first closes the idle sessions past IdleTimeout and
// forgets the paths unused for PathTTL, at most once a minute. It refuses
// the same Engine as Run does, with the same errors.
func (e *Engine) Once(ctx context.Context) (int, error) {
	if err := e.check(); err != nil {
		return 0, err
	}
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

// check reports a configuration Run and Once cannot work with.
func (e *Engine) check() error {
	if e.Queue == nil {
		return ErrNoQueue
	}
	if e.Dialer.HELO != "" && !validHELO(e.Dialer.HELO) {
		return fmt.Errorf("%w: Engine.Dialer.HELO %q", ErrAddress, e.Dialer.HELO)
	}
	return nil
}

// handle delivers it and records its outcome, or defers it with
// ReasonBusy when its domain has PerDomain items in flight. The domain's
// count drops before Record, so it never exceeds the queue's own.
func (e *Engine) handle(ctx context.Context, it Item) {
	var out Outcome
	if n, ok := e.enter(it.Domain); ok {
		out = e.Deliver(ctx, it)
		e.leave(it.Domain)
	} else {
		out = Outcome{
			Status:    StatusDeferred,
			Reason:    ReasonBusy,
			NotBefore: e.now().Add(e.interval()),
			Err:       &Error{Stage: bounce.StageConnect, Temporary: true, Err: fmt.Errorf("%w: %d items of %s in flight; Engine.PerDomain caps them", ErrBusy, n, it.Domain)},
		}
	}
	e.record(context.WithoutCancel(ctx), it, out)
}

// enter counts one more item of domain in flight, unless it has
// PerDomain already; n is the count it found.
func (e *Engine) enter(domain string) (n int, ok bool) {
	e.fmu.Lock()
	defer e.fmu.Unlock()
	n = e.flight[domain]
	if limit := e.perDomain(); limit > 0 && n >= limit {
		return n, false
	}
	if e.flight == nil {
		e.flight = map[string]int{}
	}
	e.flight[domain] = n + 1
	return n, true
}

// leave counts one fewer item of domain in flight.
func (e *Engine) leave(domain string) {
	e.fmu.Lock()
	defer e.fmu.Unlock()
	if e.flight[domain] <= 1 {
		delete(e.flight, domain)
		return
	}
	e.flight[domain]--
}

// recordBackoff is the wait before each retry of Record.
var recordBackoff = [RecordTries - 1]time.Duration{100 * time.Millisecond, 400 * time.Millisecond}

// record stores out with Queue.Record, in up to RecordTries calls, and
// hands the last failure to OnRecordError.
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
		idle = append(idle, p.drain()...)
	}
	e.mu.Unlock()
	e.closer.quit(idle...)
	e.closer.wait()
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
	if err := item.Check(); err != nil {
		return Outcome{Status: StatusBounced, Reason: ReasonInvalid, Err: &Error{Stage: bounce.StageConnect, Err: err}}
	}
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
	hosts, err := mailHosts(ctx, e.resolver(), item.Domain, e.shuffle)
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
		addrs, err := e.resolver().LookupNetIP(ctx, network, host)
		if err != nil {
			out.Err, out.Reason = lookupError("look up "+host, err), ReasonDNS
			continue
		}
		for _, addr := range addrs {
			if !e.destination(addr) {
				if len(out.Sessions) == 0 {
					out.Status, out.Reason = StatusDeferred, ""
					out.Err = &Error{Stage: bounce.StageConnect, Temporary: true, Session: true, Err: fmt.Errorf("%w: %s of %s; Engine.Destination decides, nil is PublicOnly", ErrDestination, addr, host)}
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
		l.TLS, l.Verified, l.OfferedStartTLS = tlsState(c.s.TLS()), c.s.Verified(), c.s.OfferedStartTLS()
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
		if d.HELO == "" {
			e.helo.Do(func() {
				e.log().Warn("carrier: no HELO name; EHLO sends the system host name, which receivers check against the reverse DNS of the sending address", "set", "Engine.Dialer.HELO or Source.HELO", "helo", d.withDefaults().HELO)
			})
		}
		s, err := d.Dial(ctx, host, addr)
		if err == nil {
			c.s = s
			l.Remote = s.Remote()
			l.TLS, l.Verified, l.OfferedStartTLS = tlsState(s.TLS()), s.Verified(), s.OfferedStartTLS()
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

func (e *Engine) perDomain() int {
	if e.PerDomain == 0 {
		return DefaultPerDomain
	}
	return e.PerDomain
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

func (e *Engine) resolver() Resolver {
	if e.Resolver == nil {
		return net.DefaultResolver
	}
	return e.Resolver
}
