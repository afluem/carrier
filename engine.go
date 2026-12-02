package carrier

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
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
	DefaultBatch              = 100
	DefaultInterval           = time.Second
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
}

// Queue holds the items an Engine delivers.
type Queue interface {
	// Claim takes up to max items that are due and keeps other claimers
	// from taking them until Record or the queue's lease runs out.
	Claim(ctx context.Context, max int) ([]Item, error)
	// Record stores the outcome of an item's attempt and ends its claim.
	Record(ctx context.Context, item Item, out Outcome) error
}

// Status is what an attempt came to.
type Status string

// Statuses of an Outcome.
const (
	// StatusDelivered: a server took the message for at least one
	// recipient; Result.Refused lists the others.
	StatusDelivered Status = "delivered"
	// StatusBounced: the message cannot be delivered; Err says why.
	StatusBounced Status = "bounced"
	// StatusDeferred: the message may go out on a later attempt; Err is the
	// last failure.
	StatusDeferred Status = "deferred"
)

// Outcome is the result of one attempt to deliver an Item.
type Outcome struct {
	Status Status
	// Result is the server's answer when the message was delivered.
	Result Result
	// Err is the failure that decided a bounce or a deferral.
	Err *Error
	// Source is where the attempt left from.
	Source Source
	// Sessions are the transactions of the attempt, in order, a failed
	// connection included.
	Sessions []SessionLog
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
	Lines           []Line
	// Err is the failure of the connection or the transaction, nil when
	// the server took the message.
	Err *Error
}

// Engine delivers the items of a Queue. Sessions stay open between
// messages to the same host and address from the same Source, up to
// MessagesPerSession each, and at most Connections are open at once per
// Source address and provider. An Engine holds these limits in its
// process: two Engines sending from the same address each apply their own.
type Engine struct {
	Queue    Queue
	Resolver Resolver
	// Dialer is how sessions are opened: Port, TLS, RootCAs, timeouts,
	// and the HELO of a Source without one. Its LocalAddr and Trace are
	// ignored.
	Dialer Dialer
	// Route picks the Source of an item; nil sends every item from the
	// zero Source. An error defers the item without a session.
	Route func(ctx context.Context, item Item) (Source, error)
	// Provider names the mailbox provider of a recipient domain, the key
	// of connection limits; nil uses the domain in lower case.
	Provider func(domain string) string
	// Connections is the most sessions open at once from source to
	// provider; nil, or a result below 1, means DefaultConnections.
	Connections func(source netip.Addr, provider string) int
	// MessagesPerSession is the most transactions one session carries.
	MessagesPerSession int
	// IdleTimeout is how long a session waits for the next message.
	IdleTimeout time.Duration
	// Batch is the most items one pass claims and delivers at once.
	Batch int
	// Interval is the pause between passes that found fewer than Batch
	// items.
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger

	mu    sync.Mutex
	pools map[poolKey]*pool
}

type poolKey struct {
	source   netip.Addr
	provider string
}

type pool struct {
	open int
	idle []*conn
	wake chan struct{}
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

// Run delivers until ctx ends, one pass at a time, then closes the idle
// sessions.
func (e *Engine) Run(ctx context.Context) error {
	defer e.Close()
	for {
		n, err := e.Once(ctx)
		if err != nil && ctx.Err() == nil {
			e.log().Error("carrier: claim", "error", err)
		}
		if n >= e.batch() && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(e.interval()):
		}
	}
}

// Once claims up to Batch items, delivers them at once and records each
// outcome. It returns how many items it claimed.
func (e *Engine) Once(ctx context.Context) (int, error) {
	items, err := e.Queue.Claim(ctx, e.batch())
	if err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	for _, it := range items {
		wg.Go(func() {
			out := e.Deliver(ctx, it)
			if err := e.Queue.Record(context.WithoutCancel(ctx), it, out); err != nil {
				e.log().Error("carrier: record", "item", it.ID, "error", err)
			}
		})
	}
	wg.Wait()
	return len(items), nil
}

// Close ends every idle session with QUIT.
func (e *Engine) Close() {
	e.mu.Lock()
	var idle []*conn
	for _, p := range e.pools {
		idle = append(idle, p.idle...)
		p.open -= len(p.idle)
		p.idle = nil
	}
	e.mu.Unlock()
	for _, c := range idle {
		_ = c.s.Close()
	}
}

// Deliver makes one attempt at item: its Source from Route, the mail
// hosts of its domain by preference, and each address of each host in
// turn until a server answers for the message. A failure of the session
// tries the next address; a reply to the message decides.
func (e *Engine) Deliver(ctx context.Context, item Item) Outcome {
	var src Source
	if e.Route != nil {
		var err error
		if src, err = e.Route(ctx, item); err != nil {
			return Outcome{Status: StatusDeferred, Err: &Error{Stage: bounce.StageConnect, Temporary: true, Err: err}}
		}
	}
	out := Outcome{Source: src}
	hosts, err := MailHosts(ctx, e.Resolver, item.Domain)
	if err != nil {
		out.Err = asError(err)
		out.Status = statusOf(out.Err)
		return out
	}
	network := "ip4"
	if src.Addr.Is6() && !src.Addr.Is4In6() {
		network = "ip6"
	}
	key := poolKey{source: src.Addr, provider: e.provider(item.Domain)}
	out.Status = StatusDeferred
	out.Err = &Error{Stage: bounce.StageConnect, Temporary: true, Session: true, Err: fmt.Errorf("no mail host of %s has an %s address", item.Domain, network)}
	for _, host := range hosts {
		addrs, err := e.Resolver.LookupNetIP(ctx, network, host)
		if err != nil {
			out.Err = lookupError("look up "+host, err)
			continue
		}
		for _, addr := range addrs {
			final := e.attempt(ctx, item, src, key, host, addr, &out)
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
// by a new one to the same address.
func (e *Engine) attempt(ctx context.Context, item Item, src Source, key poolKey, host string, addr netip.Addr, out *Outcome) bool {
	for fresh := false; ; fresh = true {
		c, err := e.session(ctx, src, key, host, addr, fresh, out)
		if err != nil {
			out.Status, out.Err = StatusDeferred, asError(err)
			return ctx.Err() != nil
		}
		l := c.log
		res, err := c.s.Send(ctx, item.Message)
		c.uses++
		l.Took = e.now().Sub(l.Started)
		c.setLog(nil)
		if err == nil {
			out.Sessions = append(out.Sessions, *l)
			out.Status, out.Result, out.Err = StatusDelivered, res, nil
			e.release(key, c, true)
			return true
		}
		se := asError(err)
		l.Err = se
		out.Sessions = append(out.Sessions, *l)
		out.Err = se
		out.Status = statusOf(se)
		keep := se.Reply.Code != 0 && se.Stage != bounce.StageDATA && se.Stage != bounce.StageMessage && c.s.Reset(ctx) == nil
		e.release(key, c, keep)
		switch {
		case !se.Temporary:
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
func (e *Engine) session(ctx context.Context, src Source, key poolKey, host string, addr netip.Addr, fresh bool, out *Outcome) (*conn, error) {
	c, err := e.acquire(ctx, key, host, addr, fresh)
	if err != nil {
		return nil, &Error{Stage: bounce.StageConnect, Temporary: true, Err: err}
	}
	l := &SessionLog{Source: src.Addr, Host: host, Started: e.now()}
	if c != nil {
		l.Reused, l.Remote = true, c.s.Remote()
		l.TLS, l.Verified, l.OfferedStartTLS = c.s.TLS(), c.s.Verified(), c.s.OfferedStartTLS()
		c.setLog(l)
		return c, nil
	}
	mode := e.Dialer.TLS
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
			return c, nil
		}
		se := asError(err)
		l.Err, l.Took, l.Remote = se, e.now().Sub(l.Started), se.Reply.Remote
		c.setLog(nil)
		out.Sessions = append(out.Sessions, *l)
		if mode != TLSOpportunistic || !errors.Is(err, ErrTLSHandshake) {
			e.release(key, nil, false)
			return nil, se
		}
		mode = TLSOff
		l = &SessionLog{Source: src.Addr, Host: host, Started: e.now()}
	}
}

// acquire returns an idle session to addr of host, or nil with a slot to
// open one. A full pool closes an idle session to another address, else
// waits until a session is released.
func (e *Engine) acquire(ctx context.Context, key poolKey, host string, addr netip.Addr, fresh bool) (*conn, error) {
	limit := DefaultConnections
	if e.Connections != nil {
		if n := e.Connections(key.source, key.provider); n > 0 {
			limit = n
		}
	}
	for {
		var stale []*conn
		e.mu.Lock()
		p := e.pool(key)
		now := e.now()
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
			if !fresh && c.host == host && c.addr == addr {
				got = c
				p.idle = append(p.idle[:i], p.idle[i+1:]...)
				break
			}
		}
		switch {
		case got != nil:
		case p.open < limit:
			p.open++
			slot = true
		case len(p.idle) > 0:
			stale = append(stale, p.idle[0])
			p.idle = p.idle[1:]
			slot = true
		}
		wake := p.wake
		e.mu.Unlock()
		for _, c := range stale {
			_ = c.s.Close()
		}
		if got != nil || slot {
			return got, nil
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// release gives a session back: kept idle when keep holds and it has
// messages left, else closed. A nil c gives back the slot of a failed
// connection.
func (e *Engine) release(key poolKey, c *conn, keep bool) {
	e.mu.Lock()
	p := e.pool(key)
	closing := c != nil && !(keep && c.s.Usable() && c.uses < e.messagesPerSession())
	if c != nil && !closing {
		c.used = e.now()
		p.idle = append(p.idle, c)
	} else {
		p.open--
	}
	close(p.wake)
	p.wake = make(chan struct{})
	e.mu.Unlock()
	if closing {
		_ = c.s.Close()
	}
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
	return p
}

func (e *Engine) provider(domain string) string {
	if e.Provider != nil {
		return e.Provider(domain)
	}
	return strings.ToLower(domain)
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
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

func (e *Engine) idleTimeout() time.Duration {
	if e.IdleTimeout > 0 {
		return e.IdleTimeout
	}
	return DefaultIdleTimeout
}

func (e *Engine) messagesPerSession() int {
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
