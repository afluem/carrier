package carrier

import (
	"context"
	"net/netip"
	"sync"
	"time"

	"github.com/afluem/bounce"
)

type poolKey struct {
	source   netip.Addr
	provider string
}

// pool is the state of one path, held under Engine.mu: its sessions and
// what shapes them.
type pool struct {
	sessions
	ctl     controller
	rate    rateCtl
	seen    limits
	seenSet bool
	// held are the overrides that held the path at the last refresh, to
	// tell an expiry.
	held []Override
	used time.Time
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

// sessions are the sessions of one path: open counts those in use, idle
// and being set up; idle holds the reusable ones, oldest first; wake is
// closed when a session or a slot may have become free. The caller holds
// the lock that guards them and closes the sessions they hand back.
type sessions struct {
	open int
	idle []*conn
	wake chan struct{}
}

// expire removes the idle sessions unused for timeout at now and returns
// them.
func (s *sessions) expire(now time.Time, timeout time.Duration) []*conn {
	var stale []*conn
	kept := s.idle[:0]
	for _, c := range s.idle {
		if now.Sub(c.used) >= timeout {
			stale = append(stale, c)
			s.open--
			continue
		}
		kept = append(kept, c)
	}
	clear(s.idle[len(kept):])
	s.idle = kept
	return stale
}

// take returns an idle session to addr of host, verified if asked, unless
// fresh; else, with ok and a nil session, a slot to open one: below limit,
// or in place of the oldest idle session, returned as evicted. Without
// either, ok is false and the caller waits on wake.
func (s *sessions) take(host string, addr netip.Addr, fresh, verified bool, limit int) (got *conn, ok bool, evicted *conn) {
	if !fresh {
		for i, c := range s.idle {
			if c.host == host && c.addr == addr && (!verified || c.s.Verified()) {
				s.idle = append(s.idle[:i], s.idle[i+1:]...)
				return c, true, nil
			}
		}
	}
	switch {
	case s.open < limit:
		s.open++
		return nil, true, nil
	case len(s.idle) > 0:
		evicted = s.idle[0]
		s.idle = s.idle[1:]
		return nil, true, evicted
	}
	return nil, false, nil
}

// put keeps c idle, last used at now.
func (s *sessions) put(c *conn, now time.Time) {
	c.used = now
	s.idle = append(s.idle, c)
}

// drop gives back the slot of a session that closes or never opened.
func (s *sessions) drop() {
	s.open--
}

// drain removes every idle session and returns them.
func (s *sessions) drain() []*conn {
	idle := s.idle
	s.open -= len(idle)
	s.idle = nil
	return idle
}

// signal wakes the attempts waiting on wake.
func (s *sessions) signal() {
	close(s.wake)
	s.wake = make(chan struct{})
}

// closer ends sessions with QUIT in the background and counts those still
// closing, so Close can wait for them.
type closer struct {
	mu      sync.Mutex
	closing int
	done    chan struct{}
}

// quit ends each session with QUIT in the background, each within its
// CommandTimeout, so a server that never answers QUIT holds neither the
// item's outcome nor the other sessions.
func (q *closer) quit(cs ...*conn) {
	if len(cs) == 0 {
		return
	}
	q.mu.Lock()
	q.closing += len(cs)
	q.mu.Unlock()
	for _, c := range cs {
		go func() {
			_ = c.s.Close()
			q.mu.Lock()
			defer q.mu.Unlock()
			q.closing--
			if q.closing == 0 && q.done != nil {
				close(q.done)
				q.done = nil
			}
		}()
	}
}

// wait returns when no session is closing.
func (q *closer) wait() {
	q.mu.Lock()
	if q.closing == 0 {
		q.mu.Unlock()
		return
	}
	if q.done == nil {
		q.done = make(chan struct{})
	}
	done := q.done
	q.mu.Unlock()
	<-done
}

func (e *Engine) pool(key poolKey) *pool {
	if e.pools == nil {
		e.pools = map[poolKey]*pool{}
	}
	p, ok := e.pools[key]
	if !ok {
		p = &pool{sessions: sessions{wake: make(chan struct{})}}
		e.pools[key] = p
	}
	p.used = e.now()
	return p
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
		stale := p.expire(now, e.idleTimeout())
		got, ok, evicted := p.take(host, addr, fresh, verified, l.conns)
		if evicted != nil {
			stale = append(stale, evicted)
		}
		wake := p.wake
		e.mu.Unlock()
		e.emit(key, ts)
		e.closer.quit(stale...)
		if ok {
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
		p.put(c, now)
	} else {
		p.drop()
	}
	p.signal()
	e.mu.Unlock()
	e.emit(key, ts)
	if closing {
		e.closer.quit(c)
	}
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
			stale = append(stale, p.expire(now, e.idleTimeout())...)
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
	e.closer.quit(stale...)
	for _, g := range out {
		e.emit(g.key, g.ts)
	}
}
