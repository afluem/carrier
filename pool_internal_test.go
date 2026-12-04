package carrier

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

var (
	addrA = netip.MustParseAddr("192.0.2.1")
	addrB = netip.MustParseAddr("192.0.2.2")
	t0    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

func idleConn(host string, addr netip.Addr, verified bool, used time.Time) *conn {
	return &conn{s: &Session{verified: verified}, host: host, addr: addr, used: used}
}

func TestSessionsTakeReusesMatchingIdle(t *testing.T) {
	a := idleConn("mx.example.com", addrA, false, t0)
	b := idleConn("mx.example.com", addrB, false, t0)
	s := sessions{open: 2, idle: []*conn{a, b}}
	got, ok, evicted := s.take("mx.example.com", addrB, false, false, 2)
	if got != b || !ok || evicted != nil {
		t.Fatalf("take = %v, %v, %v; want b, true, nil", got, ok, evicted)
	}
	if s.open != 2 || len(s.idle) != 1 || s.idle[0] != a {
		t.Fatalf("after take: open %d, idle %v; want 2, [a]", s.open, s.idle)
	}
}

func TestSessionsTakeFreshOrVerifiedSkipsIdle(t *testing.T) {
	plain := idleConn("mx.example.com", addrA, false, t0)
	for _, tc := range []struct {
		name            string
		fresh, verified bool
	}{
		{"fresh", true, false},
		{"verified", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sessions{open: 1, idle: []*conn{plain}}
			got, ok, evicted := s.take("mx.example.com", addrA, tc.fresh, tc.verified, 2)
			if got != nil || !ok || evicted != nil || s.open != 2 {
				t.Fatalf("take = %v, %v, %v, open %d; want a new slot, open 2", got, ok, evicted, s.open)
			}
		})
	}
	s := sessions{open: 1, idle: []*conn{idleConn("mx.example.com", addrA, true, t0)}}
	if got, _, _ := s.take("mx.example.com", addrA, false, true, 2); got == nil {
		t.Fatal("take skipped a verified idle session for a verified attempt")
	}
}

func TestSessionsTakeAtLimit(t *testing.T) {
	old := idleConn("mx.example.com", addrA, false, t0)
	s := sessions{open: 2, idle: []*conn{old}}
	got, ok, evicted := s.take("mx.example.org", addrB, false, false, 2)
	if got != nil || !ok || evicted != old {
		t.Fatalf("take = %v, %v, %v; want nil, true, the oldest idle", got, ok, evicted)
	}
	if s.open != 2 || len(s.idle) != 0 {
		t.Fatalf("after eviction: open %d, idle %d; want 2, 0", s.open, len(s.idle))
	}
	got, ok, evicted = s.take("mx.example.org", addrB, false, false, 2)
	if got != nil || ok || evicted != nil || s.open != 2 {
		t.Fatalf("full take = %v, %v, %v, open %d; want nothing, open 2", got, ok, evicted, s.open)
	}
}

func TestSessionsExpire(t *testing.T) {
	stale := idleConn("mx.example.com", addrA, false, t0)
	live := idleConn("mx.example.com", addrB, false, t0.Add(20*time.Second))
	s := sessions{open: 3, idle: []*conn{stale, live}}
	out := s.expire(t0.Add(30*time.Second), 30*time.Second)
	if len(out) != 1 || out[0] != stale {
		t.Fatalf("expire = %v; want [stale]", out)
	}
	if s.open != 2 || len(s.idle) != 1 || s.idle[0] != live {
		t.Fatalf("after expire: open %d, idle %v; want 2, [live]", s.open, s.idle)
	}
}

func TestSessionsPutDropDrain(t *testing.T) {
	s := sessions{open: 2}
	c := idleConn("mx.example.com", addrA, false, time.Time{})
	s.put(c, t0)
	if !c.used.Equal(t0) || len(s.idle) != 1 {
		t.Fatalf("put: used %v, idle %d; want %v, 1", c.used, len(s.idle), t0)
	}
	s.drop()
	if s.open != 1 {
		t.Fatalf("drop: open %d; want 1", s.open)
	}
	if out := s.drain(); len(out) != 1 || out[0] != c || s.open != 0 || s.idle != nil {
		t.Fatalf("drain = %v, open %d, idle %v; want [c], 0, nil", out, s.open, s.idle)
	}
}

func TestSessionsSignal(t *testing.T) {
	s := sessions{wake: make(chan struct{})}
	wake := s.wake
	s.signal()
	select {
	case <-wake:
	default:
		t.Fatal("signal left the old wake open")
	}
	select {
	case <-s.wake:
		t.Fatal("signal closed the new wake")
	default:
	}
}

func TestCloserWaitsForQuit(t *testing.T) {
	var q closer
	q.wait()
	client, server := net.Pipe()
	defer server.Close()
	c := &conn{s: &Session{conn: client, broken: true}}
	q.quit(c)
	q.wait()
	if _, err := client.Write([]byte("x")); err == nil {
		t.Fatal("wait returned before the session closed")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closing != 0 || q.done != nil {
		t.Fatalf("after wait: closing %d, done %v; want 0, nil", q.closing, q.done)
	}
}
