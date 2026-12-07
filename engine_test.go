package carrier_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/bounce"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

// memQueue hands out its items once and keeps each outcome.
type memQueue struct {
	mu       sync.Mutex
	items    []carrier.Item
	outcomes map[string]carrier.Outcome
}

func (q *memQueue) Claim(_ context.Context, n int) ([]carrier.Item, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n = min(n, len(q.items))
	out := q.items[:n]
	q.items = q.items[n:]
	return out, nil
}

func (q *memQueue) Record(_ context.Context, it carrier.Item, out carrier.Outcome) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.outcomes == nil {
		q.outcomes = map[string]carrier.Outcome{}
	}
	q.outcomes[it.ID] = out
	return nil
}

func items(n int, domain string) []carrier.Item {
	out := make([]carrier.Item, n)
	for i := range out {
		m := message()
		m.To = []string{fmt.Sprintf("user%d@%s", i, domain)}
		out[i] = carrier.Item{ID: fmt.Sprint(i), Domain: domain, Message: m}
	}
	return out
}

var (
	local = netip.MustParseAddr("127.0.0.1")
	dead  = netip.MustParseAddr("127.0.0.2")
)

// engine delivers to mx.example.com at the fake MX for example.com.
func engine(mx *carriertest.MX, q carrier.Queue) *carrier.Engine {
	return &carrier.Engine{
		Queue: q,
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {local}},
		},
		Dialer:      *dialer(mx),
		Destination: carriertest.AnyDestination,
	}
}

func TestEngineReusesSessions(t *testing.T) {
	mx := carriertest.NewMX(t)
	q := &memQueue{items: items(40, "example.com")}
	e := engine(mx, q)
	e.Connections = func(netip.Addr, string) int { return 3 }
	e.MessagesPerSession = func(netip.Addr, string) int { return 100 }
	e.PerDomain = -1
	n, err := e.Once(t.Context())
	if err != nil || n != 40 {
		t.Fatalf("Once = %d, %v; want 40", n, err)
	}
	reused := 0
	for id, out := range q.outcomes {
		if out.Status != carrier.StatusDelivered || len(out.Sessions) != 1 {
			t.Fatalf("item %s: %+v, want delivered in one session", id, out)
		}
		if out.Sessions[0].Reused {
			reused++
			if strings.HasPrefix(out.Sessions[0].Lines[0].Text, "EHLO") {
				t.Errorf("a reused session's lines start with EHLO")
			}
		}
	}
	if got := mx.Connections(); got > 3 || mx.Peak() > 3 {
		t.Errorf("connections %d, peak %d; want at most 3", got, mx.Peak())
	}
	if reused != 40-mx.Connections() {
		t.Errorf("reused %d of 40 over %d connections", reused, mx.Connections())
	}
	e.Close()
	waitFor(t, func() bool { return mx.Count("QUIT") == mx.Connections() })
}

func TestEngineMessagesPerSession(t *testing.T) {
	mx := carriertest.NewMX(t)
	q := &memQueue{items: items(5, "example.com")}
	e := engine(mx, q)
	e.Connections = func(netip.Addr, string) int { return 1 }
	e.MessagesPerSession = func(netip.Addr, string) int { return 2 }
	if _, err := e.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := mx.Connections(); got != 3 {
		t.Errorf("connections %d, want 3 for 5 messages at 2 per session", got)
	}
}

func TestEngineIdleTimeout(t *testing.T) {
	mx := carriertest.NewMX(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := engine(mx, &memQueue{})
	e.Now = clock
	e.IdleTimeout = time.Minute
	deliver := func() carrier.Outcome { return e.Deliver(t.Context(), items(1, "example.com")[0]) }
	deliver()
	if out := deliver(); !out.Sessions[0].Reused {
		t.Fatal("the second message did not reuse the idle session")
	}
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	if out := deliver(); out.Sessions[0].Reused || mx.Connections() != 2 {
		t.Errorf("reused %v over %d connections; want a new session after the idle timeout", out.Sessions[0].Reused, mx.Connections())
	}
	waitFor(t, func() bool { return mx.Count("QUIT") == 1 })
}

func TestEngineReplacesDroppedSession(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Drop = true })
	e := engine(mx, &memQueue{})
	first := e.Deliver(t.Context(), items(1, "example.com")[0])
	waitFor(t, func() bool { return mx.Peak() == 1 && mx.Count("DATA") == 1 })
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if first.Status != carrier.StatusDelivered || out.Status != carrier.StatusDelivered {
		t.Fatalf("statuses %s, %s; want both delivered", first.Status, out.Status)
	}
	if len(out.Sessions) != 2 || !out.Sessions[0].Reused || out.Sessions[0].Err == nil || out.Sessions[1].Reused || out.Sessions[1].Err != nil {
		t.Errorf("sessions %+v, want the dropped reused session and then a new one", out.Sessions)
	}
}

func TestEngineNextHost(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "a.example.com.", Pref: 10}, {Host: "b.example.com.", Pref: 20}}},
		IP: map[string][]netip.Addr{"a.example.com": {dead}, "b.example.com": {local}},
	}
	e.Dialer.DialTimeout = 200 * time.Millisecond
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDelivered || len(out.Sessions) != 2 {
		t.Fatalf("outcome %+v, want delivered on the second host", out)
	}
	if s := out.Sessions[0]; s.Host != "a.example.com" || s.Err == nil || !s.Err.Session {
		t.Errorf("first session %+v, want a failed connect to a.example.com", s)
	}
	if s := out.Sessions[1]; s.Host != "b.example.com" || s.Err != nil {
		t.Errorf("second session %+v, want b.example.com", s)
	}
}

func TestEngineReplyDecides(t *testing.T) {
	for _, tc := range []struct {
		reply  string
		status carrier.Status
	}{
		{"550 5.1.1 no such user", carrier.StatusBounced},
		{"451 4.7.28 slow down", carrier.StatusDeferred},
	} {
		t.Run(tc.reply[:3], func(t *testing.T) {
			mx := carriertest.NewMX(t, func(m *carriertest.MX) {
				m.Reply = func(line string) string {
					if strings.HasPrefix(line, "RCPT") {
						return tc.reply
					}
					return ""
				}
			})
			e := engine(mx, &memQueue{})
			e.Resolver = carriertest.Resolver{
				MX: map[string][]*net.MX{"example.com": {{Host: "a.example.com.", Pref: 10}, {Host: "b.example.com.", Pref: 20}}},
				IP: map[string][]netip.Addr{"a.example.com": {local}, "b.example.com": {local}},
			}
			out := e.Deliver(t.Context(), items(1, "example.com")[0])
			if out.Status != tc.status || len(out.Sessions) != 1 || out.Err == nil || out.Err.Stage != bounce.StageRCPT {
				t.Errorf("outcome %+v, want %s after the first host's reply", out, tc.status)
			}
			if mx.Count("RSET") != 1 {
				t.Errorf("RSET sent %d times, want 1 to keep the session", mx.Count("RSET"))
			}
		})
	}
}

func TestEngineRefusedMessageClosesSession(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if line == "." {
				return "451 4.3.0 try again"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Deliver(t.Context(), items(1, "example.com")[0])
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDeferred || out.Sessions[0].Reused || mx.Connections() != 2 {
		t.Errorf("outcome %+v over %d connections; want no reuse after a refused message", out, mx.Connections())
	}
}

func TestEngineClearTextAfterHandshake(t *testing.T) {
	cfg, _ := certificate(t, "mx.example.com")
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS, m.BreakTLS = cfg, true })
	e := engine(mx, &memQueue{})
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDelivered || len(out.Sessions) != 2 {
		t.Fatalf("outcome %+v, want delivered on a second, clear-text session", out)
	}
	if !errors.Is(out.Sessions[0].Err, carrier.ErrTLSHandshake) || out.Sessions[1].TLS != nil {
		t.Errorf("sessions %+v, want a failed handshake then clear text", out.Sessions)
	}
	t.Run("required", func(t *testing.T) {
		e := engine(mx, &memQueue{})
		e.Dialer.TLS = carrier.TLSRequired
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if out.Status != carrier.StatusDeferred || len(out.Sessions) != 1 || !errors.Is(out.Err, carrier.ErrTLSHandshake) {
			t.Errorf("outcome %+v, want a deferral without clear text", out)
		}
	})
}

func TestEngineWithoutSession(t *testing.T) {
	mx := carriertest.NewMX(t)
	t.Run("null MX", func(t *testing.T) {
		e := engine(mx, &memQueue{})
		e.Resolver = carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {{Host: "."}}}}
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if out.Status != carrier.StatusBounced || out.Err.Reply.Code != 556 || len(out.Sessions) != 0 {
			t.Errorf("outcome %+v, want a 556 bounce without a session", out)
		}
	})
	t.Run("invalid address", func(t *testing.T) {
		e := engine(carriertest.NewMX(t), &memQueue{})
		e.Resolver = carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "a.example.com.", Pref: 10}, {Host: "b.example.com.", Pref: 20}}},
			IP: map[string][]netip.Addr{"a.example.com": {local}, "b.example.com": {local}},
		}
		it := items(1, "example.com")[0]
		it.Message.To = []string{"a b@example.com"}
		out := e.Deliver(t.Context(), it)
		if out.Status != carrier.StatusBounced || len(out.Sessions) != 1 || !errors.Is(out.Err, carrier.ErrAddress) {
			t.Errorf("outcome %+v, want a bounce on the first host", out)
		}
	})
	t.Run("route fails", func(t *testing.T) {
		e := engine(mx, &memQueue{})
		e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
			return carrier.Source{}, errors.New("no address ready")
		}
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if out.Status != carrier.StatusDeferred || len(out.Sessions) != 0 || mx.Connections() != 0 {
			t.Errorf("outcome %+v, want a deferral without a session", out)
		}
	})
	t.Run("no address of the source's family", func(t *testing.T) {
		e := engine(mx, &memQueue{})
		e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
			return carrier.Source{Addr: netip.MustParseAddr("2001:db8::1")}, nil
		}
		e.Resolver = carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {local}},
		}
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if out.Status != carrier.StatusDeferred || !strings.Contains(out.Err.Error(), "look up mx.example.com") {
			t.Errorf("outcome %+v, want a deferral on the ip6 lookup", out)
		}
	})
}

func TestEngineRouteSetsSource(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
		return carrier.Source{Addr: netip.MustParseAddr("192.0.2.10"), Local: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, HELO: "o10.example.org"}, nil
	}
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDelivered || out.Sessions[0].Source != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("outcome %+v", out)
	}
	if mx.Count("EHLO o10.example.org") != 1 {
		t.Errorf("commands %q, want the source's HELO", mx.Lines())
	}
}

func TestEngineLimitWaitsForContext(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "hang"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Connections = func(netip.Addr, string) int { return 1 }
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	outs := make([]carrier.Outcome, 2)
	for i := range outs {
		wg.Go(func() { outs[i] = e.Deliver(ctx, items(1, "example.com")[0]) })
	}
	wg.Wait()
	for i, out := range outs {
		if out.Status != carrier.StatusDeferred {
			t.Errorf("item %d: %+v, want deferred when the context ends", i, out)
		}
	}
	if mx.Connections() != 1 {
		t.Errorf("connections %d, want 1 under a limit of 1", mx.Connections())
	}
}

func TestEngineRun(t *testing.T) {
	mx := carriertest.NewMX(t)
	q := &memQueue{items: items(5, "example.com")}
	e := engine(mx, q)
	e.Batch, e.Interval = 2, 10*time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- e.Run(ctx) }()
	waitFor(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.outcomes) == 5 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return mx.Count("QUIT") == mx.Connections() })
}

func TestEngineFullPoolClosesIdle(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Connections = func(netip.Addr, string) int { return 1 }
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "a.example.com.", Pref: 10}}, "example.net": {{Host: "b.example.com.", Pref: 10}}},
		IP: map[string][]netip.Addr{"a.example.com": {local}, "b.example.com": {local}},
	}
	e.Provider = func(string, []string) string { return "one" }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out := e.Deliver(ctx, items(1, "example.net")[0])
	if out.Status != carrier.StatusDelivered {
		t.Errorf("outcome %+v, want delivered", out)
	}
	waitFor(t, func() bool { return mx.Count("QUIT") == 1 })
}

func TestEngineAfterClose(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Connections = func(netip.Addr, string) int { return 1 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if out := e.Deliver(ctx, items(1, "example.com")[0]); out.Status != carrier.StatusDelivered || out.Sessions[0].Reused {
		t.Errorf("outcome %+v, want a new session after Close", out)
	}
}

type failingQueue struct {
	memQueue
	mu        sync.Mutex
	fails     int
	tries     int
	unbounded int
}

func (q *failingQueue) Record(ctx context.Context, it carrier.Item, out carrier.Outcome) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tries++
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > carrier.RecordTimeout {
		q.unbounded++
	}
	if q.fails < 0 || q.tries <= q.fails {
		return errors.New("database is down")
	}
	return q.memQueue.Record(ctx, it, out)
}

func TestEngineLogsRecordFailure(t *testing.T) {
	mx := carriertest.NewMX(t)
	var buf bytes.Buffer
	q := &failingQueue{memQueue: memQueue{items: items(1, "example.com")}, fails: -1}
	e := engine(mx, q)
	e.Log = slog.New(slog.NewTextHandler(&buf, nil))
	var got []carrier.Outcome
	e.OnRecordError = func(it carrier.Item, out carrier.Outcome, err error) {
		if it.ID == "0" && err != nil && strings.Contains(err.Error(), "database is down") {
			got = append(got, out)
		}
	}
	if _, err := e.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "carrier: record") || !strings.Contains(buf.String(), "database is down") {
		t.Errorf("log %q, want the record failure", buf.String())
	}
	if q.tries != carrier.RecordTries || len(got) != 1 || got[0].Status != carrier.StatusDelivered {
		t.Errorf("tries %d, hook %+v; want %d tries, then the delivered outcome to the hook once", q.tries, got, carrier.RecordTries)
	}
}

func TestEngineRetriesRecord(t *testing.T) {
	q := &failingQueue{memQueue: memQueue{items: items(1, "example.com")}, fails: carrier.RecordTries - 1}
	e := engine(carriertest.NewMX(t), q)
	e.OnRecordError = func(carrier.Item, carrier.Outcome, error) { t.Error("OnRecordError after a retry succeeded") }
	if _, err := e.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if q.tries != carrier.RecordTries || len(q.outcomes) != 1 || q.outcomes["0"].Status != carrier.StatusDelivered || q.unbounded != 0 {
		t.Errorf("tries %d, outcomes %+v, unbounded %d; want the last retry, each within RecordTimeout, to record the delivery", q.tries, q.outcomes, q.unbounded)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 3s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRouteDefersUntil(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	at := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	limit := errors.New("every address sent its warm-up limit for today")
	e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
		return carrier.Source{}, fmt.Errorf("route: %w", carrier.DeferUntil(at, limit))
	}
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDeferred || !out.NotBefore.Equal(at) || !errors.Is(out.Err, limit) || !strings.HasSuffix(out.Err.Error(), "route: "+limit.Error()) || mx.Connections() != 0 {
		t.Errorf("outcome %+v (%v), want deferred until %v without a session", out, out.Err, at)
	}
	e.Route = func(context.Context, carrier.Item) (carrier.Source, error) { return carrier.Source{}, limit }
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); !out.NotBefore.IsZero() {
		t.Errorf("NotBefore %v for a plain route error, want the queue's backoff", out.NotBefore)
	}
}

func TestALostReplyAfterTheDataIsNotResent(t *testing.T) {
	twoHosts := func(mx *carriertest.MX) *carrier.Engine {
		return &carrier.Engine{
			Queue: &memQueue{},
			Resolver: carriertest.Resolver{
				MX: map[string][]*net.MX{"example.com": {{Host: "mx1.example.com.", Pref: 10}, {Host: "mx2.example.com.", Pref: 20}}},
				IP: map[string][]netip.Addr{"mx1.example.com": {local}, "mx2.example.com": {local}},
			},
			Dialer:      *dialer(mx),
			Destination: carriertest.AnyDestination,
		}
	}
	for _, tc := range []struct {
		name      string
		line      string
		reply     string
		before    int
		uncertain bool
		received  int
		sessions  int
		status    carrier.Status
	}{
		{"closed after the end of data", ".", "close", 0, true, 1, 1, carrier.StatusDeferred},
		{"no reply within the data timeout", ".", "hang", 0, true, 1, 1, carrier.StatusDeferred},
		{"closed after the end of data on a reused session", ".", "close", 1, true, 2, 1, carrier.StatusDeferred},
		{"closed before the server took the data", "DATA", "close", 0, false, 1, 2, carrier.StatusDelivered},
		{"reset while the message is sent", "DATA", "reset", 0, false, 1, 2, carrier.StatusDelivered},
		{"a temporary reply to the end of data", ".", "451 4.3.0 try later", 0, false, 1, 1, carrier.StatusDeferred},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			seen := 0
			mx := carriertest.NewMX(t, func(m *carriertest.MX) {
				m.Reply = func(line string) string {
					if line != tc.line {
						return ""
					}
					mu.Lock()
					defer mu.Unlock()
					seen++
					if seen == tc.before+1 {
						return tc.reply
					}
					return ""
				}
			})
			e := twoHosts(mx)
			for range tc.before {
				if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
					t.Fatalf("first item: %+v", out)
				}
			}
			it := items(1, "example.com")[0]
			it.Message.Raw = append(it.Message.Raw, bytes.Repeat([]byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\r\n"), 1<<16)...)
			out := e.Deliver(t.Context(), it)
			if out.Status != tc.status || out.Uncertain != tc.uncertain || len(out.Sessions) != tc.sessions || len(mx.Messages()) != tc.received {
				t.Fatalf("outcome %s uncertain %v, %d sessions, the MX received %d; want %s %v, %d, %d (%v)",
					out.Status, out.Uncertain, len(out.Sessions), len(mx.Messages()), tc.status, tc.uncertain, tc.sessions, tc.received, out.Err)
			}
			if tc.uncertain && (!errors.Is(out.Err, carrier.ErrUnconfirmed) || out.Err.Session || out.Err.Stage != bounce.StageMessage || out.Signal.Class != carrier.ClassNone) {
				t.Errorf("error %+v signal %+v, want ErrUnconfirmed at the message stage without Session or a signal", out.Err, out.Signal)
			}
		})
	}
}

func TestEveryRecipientRefusedDefersWhileOneMayTakeIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replies []string
		status  carrier.Status
		err     int
		refused int
	}{
		{"a temporary and a permanent refusal", []string{"451 4.3.0 try again later", "550 5.1.1 no such user"}, carrier.StatusDeferred, 451, 2},
		{"a permanent and a temporary refusal", []string{"550 5.1.1 no such user", "452 4.2.2 mailbox full"}, carrier.StatusDeferred, 452, 2},
		{"two permanent refusals", []string{"550 5.1.1 no such user", "553 5.1.3 bad address"}, carrier.StatusBounced, 553, 2},
		{"one taken, one refused for now", []string{"", "451 4.3.0 try again later"}, carrier.StatusDelivered, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mx := carriertest.NewMX(t, func(m *carriertest.MX) {
				m.Reply = func(line string) string {
					switch {
					case strings.HasPrefix(line, "RCPT TO:<a@"):
						return tc.replies[0]
					case strings.HasPrefix(line, "RCPT TO:<b@"):
						return tc.replies[1]
					}
					return ""
				}
			})
			e := engine(mx, &memQueue{})
			it := items(1, "example.com")[0]
			it.Message.To = []string{"a@example.com", "b@example.com"}
			out := e.Deliver(t.Context(), it)
			code := 0
			if out.Err != nil {
				code = out.Err.Reply.Code
			}
			if out.Status != tc.status || code != tc.err || len(out.Result.Refused) != tc.refused {
				t.Fatalf("outcome %s, error %d, %d refused; want %s, %d, %d", out.Status, code, len(out.Result.Refused), tc.status, tc.err, tc.refused)
			}
		})
	}
}

func TestAThrottleMidListKeepsTheRefusals(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			switch {
			case strings.HasPrefix(line, "RCPT TO:<a@"):
				return "550 5.1.1 no such user"
			case strings.HasPrefix(line, "RCPT TO:<b@"):
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	it := items(1, "example.com")[0]
	it.Message.To = []string{"a@example.com", "b@example.com", "c@example.com"}
	out := e.Deliver(t.Context(), it)
	if out.Status != carrier.StatusDeferred || out.Err.Reply.Code != 421 || len(out.Result.Refused) != 1 || out.Result.Refused[0].To != "a@example.com" {
		t.Fatalf("outcome %s %v refused %+v, want deferred on the 421 with a@ refused", out.Status, out.Err, out.Result.Refused)
	}
	if p := path(t, e); p.State != carrier.StatePaused {
		t.Errorf("path %+v, want paused by the throttle", p)
	}
}

func TestCloseEndsSessionsInUse(t *testing.T) {
	mx := carriertest.NewMX(t)
	inData := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	mx.Reply = func(line string) string {
		if line == "." {
			once.Do(func() {
				close(inData)
				<-resume
			})
		}
		return ""
	}
	e := engine(mx, &memQueue{})
	done := make(chan carrier.Outcome)
	go func() { done <- e.Deliver(t.Context(), items(1, "example.com")[0]) }()
	<-inData
	e.Close()
	close(resume)
	if out := <-done; out.Status != carrier.StatusDelivered {
		t.Fatalf("outcome %+v, want the delivery in flight to finish", out)
	}
	if p := path(t, e); p.Open != 0 || p.Idle != 0 {
		t.Errorf("path %+v, want the session in use closed when its delivery ended", p)
	}
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Fatalf("outcome %+v, want a delivery after Close", out)
	}
	if p := path(t, e); p.Open != 0 || p.Idle != 0 {
		t.Errorf("path %+v, want no session kept after Close", p)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error)
	go func() { ran <- e.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.Deliver(t.Context(), items(1, "example.com")[0])
		if p := path(t, e); p.Idle == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no session kept while Run runs")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); p.Idle != 0 {
		t.Errorf("path %+v, want Run to close the idle sessions as it ends", p)
	}
}

func TestAnAttemptWaitsForASessionAtMostAttemptTimeout(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if line == "." {
				time.Sleep(300 * time.Millisecond)
			}
			return ""
		}
	})
	q := &memQueue{items: items(5, "example.com")}
	e := engine(mx, q)
	e.Connections = func(netip.Addr, string) int { return 1 }
	e.AttemptTimeout = 450 * time.Millisecond
	start := time.Now()
	if _, err := e.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	delivered, timedOut := 0, 0
	for id, out := range q.outcomes {
		switch {
		case out.Status == carrier.StatusDelivered:
			delivered++
		case out.Reason == carrier.ReasonTimeout && out.Status == carrier.StatusDeferred && errors.Is(out.Err, carrier.ErrAttemptTimeout) &&
			len(out.Sessions) == 0 && out.NotBefore.IsZero():
			timedOut++
		default:
			t.Errorf("item %s: outcome %+v, want delivered or timed out", id, out)
		}
	}
	if delivered != 2 || timedOut != 3 || took > 2*time.Second {
		t.Errorf("delivered %d, timed out %d in %s; want the two that started within 450ms delivered and the rest deferred", delivered, timedOut, took)
	}
}

func TestAnAttemptStopsWaitingAtAttemptTimeout(t *testing.T) {
	inData := make(chan struct{})
	var once sync.Once
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if line == "." {
				once.Do(func() { close(inData) })
				time.Sleep(time.Second)
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Connections = func(netip.Addr, string) int { return 1 }
	e.AttemptTimeout = 100 * time.Millisecond
	go e.Deliver(t.Context(), items(1, "example.com")[0])
	<-inData
	start := time.Now()
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if took := time.Since(start); out.Reason != carrier.ReasonTimeout || took > 600*time.Millisecond {
		t.Errorf("outcome %s after %s, want a timeout near 100ms, not when the slot frees", out.Reason, took)
	}
}

func TestRunDoesNotWaitForTheSlowestItem(t *testing.T) {
	release := make(chan struct{})
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if line == "RCPT TO:<user0@example.com>" {
				<-release
			}
			return ""
		}
	})
	q := &memQueue{items: items(8, "example.com")}
	e := engine(mx, q)
	e.Batch, e.Interval = 2, 10*time.Millisecond
	recorded := func() int {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.outcomes)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ran := make(chan error)
	go func() { ran <- e.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for recorded() < 7 {
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("recorded %d items while one was slow, want the other 7", recorded())
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	for recorded() < 8 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context ended")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, out := range q.outcomes {
		if out.Status != carrier.StatusDelivered {
			t.Errorf("item %s: %+v, want delivered", id, out)
		}
	}
	if len(q.outcomes) != 8 {
		t.Errorf("recorded %d items, want 8", len(q.outcomes))
	}
}

type slowRecordQueue struct {
	memQueue
	recording chan struct{}
	once      sync.Once
}

func (q *slowRecordQueue) Record(ctx context.Context, it carrier.Item, out carrier.Outcome) error {
	q.once.Do(func() { close(q.recording) })
	time.Sleep(300 * time.Millisecond)
	return q.memQueue.Record(ctx, it, out)
}

func TestRunWaitsForItemsInFlight(t *testing.T) {
	q := &slowRecordQueue{memQueue: memQueue{items: items(1, "example.com")}, recording: make(chan struct{})}
	e := engine(carriertest.NewMX(t), q)
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error)
	go func() { ran <- e.Run(ctx) }()
	<-q.recording
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.outcomes) != 1 {
		t.Errorf("outcomes %+v when Run returned, want the item in flight recorded", q.outcomes)
	}
}

// slowEngine is an engine whose MX holds every RCPT to a domain that
// starts with "slow" until release closes, each domain on its own path.
func slowEngine(t *testing.T, q carrier.Queue, slow int) (*carrier.Engine, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && strings.Contains(line, "@slow") {
				<-release
			}
			return ""
		}
	})
	e := engine(mx, q)
	e.Dialer.CommandTimeout = time.Minute
	r := e.Resolver.(carriertest.Resolver)
	for i := range slow {
		r.MX[fmt.Sprintf("slow%d.example.org", i)] = []*net.MX{{Host: "mx.example.com.", Pref: 10}}
	}
	e.Provider = func(domain string, _ []string) string { return domain }
	return e, release
}

// recorded counts the outcomes of q with reason whose provider has
// prefix.
func recorded(q *memQueue, prefix string, reason carrier.Reason) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, out := range q.outcomes {
		if out.Reason == reason && strings.HasPrefix(out.Provider, prefix) {
			n++
		}
	}
	return n
}

func TestRunKeepsClaimingWhileSlowDestinationsHoldTheirPlaces(t *testing.T) {
	const slow, fast = 19, 40
	q := &memQueue{}
	for i := range slow {
		it := items(1, fmt.Sprintf("slow%d.example.org", i))[0]
		it.ID = "slow" + it.ID + fmt.Sprint(i)
		q.items = append(q.items, it)
	}
	q.items = append(q.items, items(fast, "example.com")...)
	e, release := slowEngine(t, q, slow)
	e.Batch, e.Interval = 20, 10*time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error)
	go func() { ran <- e.Run(ctx) }()
	delivered := func() int {
		q.mu.Lock()
		defer q.mu.Unlock()
		n := 0
		for _, out := range q.outcomes {
			if out.Status == carrier.StatusDelivered && out.Provider == "example.com" {
				n++
			}
		}
		return n
	}
	deadline := time.Now().Add(5 * time.Second)
	for delivered() < fast && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := delivered()
	close(release)
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if got != fast {
		t.Errorf("delivered %d of %d items to a fast destination while %d of 20 places were slow, want all", got, fast, slow)
	}
}

func TestPerDomainKeepsASlowDomainFromTakingTheBatch(t *testing.T) {
	const fast = 8
	q := &memQueue{items: items(6, "slow0.example.org")}
	for i, it := range items(fast, "example.com") {
		it.ID = fmt.Sprint("fast", i)
		q.items = append(q.items, it)
	}
	e, release := slowEngine(t, q, 1)
	e.Batch, e.PerDomain, e.Interval = 4, 2, 10*time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error)
	go func() { ran <- e.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for recorded(q, "example.com", carrier.ReasonDelivered) < fast && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := recorded(q, "example.com", carrier.ReasonDelivered)
	close(release)
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if got != fast {
		t.Errorf("delivered %d of %d items to a fast domain while a slow one had 6 claimed, want all", got, fast)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	busy := 0
	for id, out := range q.outcomes {
		if out.Reason != carrier.ReasonBusy {
			continue
		}
		busy++
		if out.Status != carrier.StatusDeferred || out.NotBefore.IsZero() || !out.Err.Temporary || len(out.Sessions) != 0 || out.Provider != "" {
			t.Errorf("item %s: %+v, want deferred until a time, with no session or lookup", id, out)
		}
	}
	if busy != 4 {
		t.Errorf("%d items deferred as busy, want the 4 of the slow domain over PerDomain 2", busy)
	}
}

func TestPerDomainDefault(t *testing.T) {
	for _, tc := range []struct {
		name      string
		perDomain int
		busy      int
	}{
		{name: "0 is DefaultPerDomain", busy: 12 - carrier.DefaultPerDomain},
		{name: "below 0 sets no cap", perDomain: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &memQueue{items: items(12, "slow0.example.org")}
			e, release := slowEngine(t, q, 1)
			e.Batch, e.PerDomain = 12, tc.perDomain
			done := make(chan int)
			go func() {
				n, _ := e.Once(t.Context())
				done <- n
			}()
			if tc.busy > 0 {
				waitFor(t, func() bool { return recorded(q, "", carrier.ReasonBusy) == tc.busy })
			}
			close(release)
			if n := <-done; n != 12 {
				t.Fatalf("Once claimed %d, want 12", n)
			}
			if got := recorded(q, "", carrier.ReasonBusy); got != tc.busy {
				t.Errorf("%d items deferred as busy, want %d", got, tc.busy)
			}
			if got := recorded(q, "", carrier.ReasonDelivered); got != 12-tc.busy {
				t.Errorf("%d items delivered, want %d", got, 12-tc.busy)
			}
		})
	}
}

func TestRunClaimsAgainAtOnceWhileTheQueueIsFull(t *testing.T) {
	q := &memQueue{items: items(6, "example.com")}
	e := engine(carriertest.NewMX(t), q)
	e.Batch, e.Interval = 2, time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error)
	go func() { ran <- e.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	recorded := 0
	for recorded < 6 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		q.mu.Lock()
		recorded = len(q.outcomes)
		q.mu.Unlock()
	}
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if recorded != 6 {
		t.Errorf("recorded %d of 6 items, want all without waiting for Interval while each claim came back full", recorded)
	}
}

func TestAdmitDefersBeforeASession(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	clk := newClock()
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 0.5 }
	type call struct {
		source   netip.Addr
		provider string
		item     string
	}
	var calls []call
	until := clk.Now().Add(time.Hour)
	hold := true
	e.Admit = func(_ context.Context, source netip.Addr, provider string, it carrier.Item) error {
		calls = append(calls, call{source, provider, it.ID})
		if hold {
			return carrier.DeferUntil(until, errors.New("budget spent"))
		}
		return nil
	}
	it := items(1, "example.com")[0]
	out := e.Deliver(t.Context(), it)
	if out.Status != carrier.StatusDeferred || out.Reason != carrier.ReasonAdmit || !out.NotBefore.Equal(until) || len(out.Sessions) != 0 ||
		out.Provider != "mx.example.com" || mx.Connections() != 0 || !strings.Contains(out.Err.Error(), "budget spent") {
		t.Fatalf("outcome %+v, connections %d; want a deferral until the hook's time, without a session", out, mx.Connections())
	}
	if len(calls) != 1 || calls[0] != (call{netip.Addr{}, "mx.example.com", it.ID}) {
		t.Fatalf("calls %+v, want the path and the item", calls)
	}
	hold = false
	if out := e.Deliver(t.Context(), it); out.Status != carrier.StatusDelivered {
		t.Fatalf("outcome %+v, want the path's rate given back after the hook deferred", out)
	}
	if out := e.Deliver(t.Context(), it); out.Reason != carrier.ReasonRate || len(calls) != 2 {
		t.Errorf("outcome %s, calls %d; want the rate to defer before the hook is asked", out.Reason, len(calls))
	}
}

func TestAdmitErrorWithoutATime(t *testing.T) {
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Admit = func(context.Context, netip.Addr, string, carrier.Item) error { return errors.New("database is down") }
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Reason != carrier.ReasonAdmit || !out.NotBefore.IsZero() || out.Status != carrier.StatusDeferred || !out.Err.Temporary {
		t.Errorf("outcome %+v, want a temporary deferral left to the queue's backoff", out)
	}
}

func TestShutdownLetsAStartedTransactionFinish(t *testing.T) {
	for _, tc := range []struct {
		name   string
		at     string
		status carrier.Status
		reason carrier.Reason
	}{
		{"after the end of data", ".", carrier.StatusDelivered, carrier.ReasonDelivered},
		{"before DATA", "RCPT", carrier.StatusDeferred, carrier.ReasonCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			mx := carriertest.NewMX(t, func(m *carriertest.MX) {
				m.Reply = func(line string) string {
					if strings.HasPrefix(line, tc.at) {
						cancel()
						time.Sleep(200 * time.Millisecond)
					}
					return ""
				}
			})
			q := &memQueue{items: items(1, "example.com")}
			if err := engine(mx, q).Run(ctx); err != nil {
				t.Fatal(err)
			}
			out := q.outcomes["0"]
			if out.Status != tc.status || out.Reason != tc.reason || out.Uncertain {
				t.Errorf("outcome %s %s uncertain %v, want %s %s", out.Status, out.Reason, out.Uncertain, tc.status, tc.reason)
			}
		})
	}
}

func TestABareCRBouncesAsInvalid(t *testing.T) {
	mx := carriertest.NewMX(t)
	it := items(1, "example.com")[0]
	it.Message.Raw = []byte("Subject: x\r\n\r\na\r.\r\nMAIL FROM:<x@example.net>\r\n")
	out := engine(mx, &memQueue{}).Deliver(t.Context(), it)
	if out.Status != carrier.StatusBounced || out.Reason != carrier.ReasonInvalid || !errors.Is(out.Err, carrier.ErrBareCR) || mx.Count("MAIL") != 0 {
		t.Errorf("outcome %s %s %v, %d MAIL; want bounced as invalid before MAIL", out.Status, out.Reason, out.Err, mx.Count("MAIL"))
	}
}

func TestAnAttemptStopsAtMaxAddressesAndMaxSessions(t *testing.T) {
	addrs := func(n int) []netip.Addr {
		out := make([]netip.Addr, n)
		for i := range out {
			out[i] = netip.AddrFrom4([4]byte{192, 0, 2, byte(10 + i)})
		}
		return out
	}
	wide := func(mx *carriertest.MX, dial func(context.Context, string, string) (net.Conn, error)) *carrier.Engine {
		return &carrier.Engine{
			Queue: &memQueue{},
			Resolver: carriertest.Resolver{
				MX: map[string][]*net.MX{"example.com": {{Host: "mx1.example.com.", Pref: 10}, {Host: "mx2.example.com.", Pref: 20}, {Host: "mx3.example.com.", Pref: 30}}},
				IP: map[string][]netip.Addr{"mx1.example.com": addrs(4), "mx2.example.com": addrs(1)},
			},
			Dialer:      carrier.Dialer{HELO: "o1.example.org", DialContext: dial},
			Destination: carriertest.AnyDestination,
		}
	}
	t.Run("addresses", func(t *testing.T) {
		var mu sync.Mutex
		var dialed []string
		e := wide(nil, func(_ context.Context, _, addr string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			dialed = append(dialed, addr)
			return nil, errors.New("refused")
		})
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if len(dialed) != carrier.DefaultMaxAddresses || out.Status != carrier.StatusDeferred || out.Reason != carrier.ReasonSession || len(out.Sessions) != carrier.DefaultMaxAddresses {
			t.Errorf("dialed %v, outcome %s %s with %d sessions; want %d addresses tried, then deferred on the last session, no lookup past the limit", dialed, out.Status, out.Reason, len(out.Sessions), carrier.DefaultMaxAddresses)
		}
	})
	t.Run("sessions", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) {
			m.Reply = func(line string) string {
				if strings.HasPrefix(line, "MAIL") {
					return "close"
				}
				return ""
			}
		})
		e := wide(mx, mx.Dial)
		e.MaxAddresses = 8
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if n := mx.Connections(); n != carrier.DefaultMaxSessions || out.Status != carrier.StatusDeferred || out.Reason != carrier.ReasonSession {
			t.Errorf("%d connections, outcome %s %s; want %d sessions, then deferred", n, out.Status, out.Reason, carrier.DefaultMaxSessions)
		}
	})
	t.Run("a reused session is no new session", func(t *testing.T) {
		var drop atomic.Bool
		mx := carriertest.NewMX(t, func(m *carriertest.MX) {
			m.Reply = func(line string) string {
				if strings.HasPrefix(line, "MAIL") && drop.Load() {
					return "close"
				}
				return ""
			}
		})
		e := wide(mx, mx.Dial)
		e.MaxAddresses = 8
		e.Deliver(t.Context(), items(1, "example.com")[0])
		drop.Store(true)
		e.Deliver(t.Context(), items(1, "example.com")[0])
		if n := mx.Connections(); n != 1+carrier.DefaultMaxSessions {
			t.Errorf("%d connections, want 1 and then %d new sessions after the reused one failed", n, carrier.DefaultMaxSessions)
		}
	})
	t.Run("a failed greeting is no session", func(t *testing.T) {
		mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.Greeting = "421 4.3.2 busy" })
		e := wide(mx, mx.Dial)
		e.MaxAddresses = 4
		e.Deliver(t.Context(), items(1, "example.com")[0])
		if n := mx.Connections(); n != 4 {
			t.Errorf("%d connections, want 4: a refused greeting does not count against MaxSessions", n)
		}
	})
}

func TestRecordRetriesWaitOnTheEngineClock(t *testing.T) {
	clk := newClock()
	q := &failingQueue{memQueue: memQueue{items: items(1, "example.com")}, fails: carrier.RecordTries - 1}
	e := engine(carriertest.NewMX(t), q)
	e.Clock = clk
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := e.Once(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	for waited := 0; waited < carrier.RecordTries-1; {
		select {
		case <-done:
			t.Fatalf("Once returned after %d of %d clock waits", waited, carrier.RecordTries-1)
		default:
		}
		if clk.Waiting() > 0 {
			clk.Add(time.Second)
			waited++
			continue
		}
		time.Sleep(time.Millisecond)
	}
	<-done
	if took := time.Since(start); took > 300*time.Millisecond || q.tries != carrier.RecordTries {
		t.Errorf("took %v of real time for %d tries, want the retries paced by the Engine clock", took, q.tries)
	}
}

func TestCloseQuitsSessionsAtOnce(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "QUIT") {
				return "hang"
			}
			if line == "." {
				time.Sleep(100 * time.Millisecond)
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Dialer.CommandTimeout = 500 * time.Millisecond
	e.Connections = func(netip.Addr, string) int { return 4 }
	var wg sync.WaitGroup
	for _, it := range items(4, "example.com") {
		wg.Go(func() { e.Deliver(t.Context(), it) })
	}
	wg.Wait()
	if p := e.Paths(); len(p) != 1 || p[0].Idle != 4 {
		t.Fatalf("paths %+v, want 4 idle sessions", p)
	}
	start := time.Now()
	e.Close()
	if took := time.Since(start); took > time.Second {
		t.Errorf("Close took %s for 4 sessions that never answer QUIT, want one CommandTimeout of 500ms", took)
	}
	if n := mx.Count("QUIT"); n != 4 {
		t.Errorf("%d QUIT when Close returned, want 4", n)
	}
}

func TestPathsDoesNotWaitForQuit(t *testing.T) {
	clk := newClock()
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "QUIT") {
				return "hang"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Dialer.CommandTimeout = 2 * time.Second
	e.Deliver(t.Context(), items(1, "example.com")[0])
	clk.Add(carrier.DefaultIdleTimeout)
	start := time.Now()
	p := e.Paths()
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("Paths took %s closing an idle session whose server never answers QUIT, want no wait", took)
	}
	if len(p) != 1 || p[0].Open != 0 {
		t.Errorf("paths %+v, want the idle session closed", p)
	}
}

func TestASpentSessionDoesNotHoldTheOutcomeForQuit(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "QUIT") {
				return "hang"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Dialer.CommandTimeout = 2 * time.Second
	e.MessagesPerSession = func(netip.Addr, string) int { return 1 }
	start := time.Now()
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if took := time.Since(start); out.Status != carrier.StatusDelivered || took > 500*time.Millisecond {
		t.Errorf("Deliver = %s after %s, want delivered without waiting for QUIT to a server that never answers it", out.Status, took)
	}
	start = time.Now()
	e.Close()
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Close took %s, want it to wait for that QUIT within one CommandTimeout", took)
	}
	if n := mx.Count("QUIT"); n != 1 {
		t.Errorf("%d QUIT when Close returned, want 1", n)
	}
}

func TestOnceClosesIdleSessions(t *testing.T) {
	clk := newClock()
	mx := carriertest.NewMX(t)
	q := &memQueue{items: items(1, "example.com")}
	e := engine(mx, q)
	e.Now = clk.Now
	if n, err := e.Once(t.Context()); n != 1 || err != nil {
		t.Fatalf("Once = %d, %v", n, err)
	}
	clk.Add(2 * time.Minute)
	if _, err := e.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return mx.Count("QUIT") == 1 })
}

func TestEngineKeepsTheTLSStateOfEachTransaction(t *testing.T) {
	cfg, roots := certificate(t, "mx.example.com")
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
	e := engine(mx, &memQueue{})
	e.Dialer.RootCAs = roots
	first := e.Deliver(t.Context(), items(1, "example.com")[0])
	second := e.Deliver(t.Context(), items(1, "example.com")[0])
	if first.Status != carrier.StatusDelivered || second.Status != carrier.StatusDelivered || !second.Sessions[0].Reused {
		t.Fatalf("outcomes %+v and %+v, want two deliveries on one session", first, second)
	}
	a, b := first.Sessions[0].TLS, second.Sessions[0].TLS
	if a == nil || a.Version < tls.VersionTLS12 || a.ServerName != "mx.example.com" || len(a.Certificates) == 0 {
		t.Fatalf("TLS %+v, want the negotiated version, the server name and the chain", a)
	}
	if _, err := x509.ParseCertificate(a.Certificates[0]); err != nil {
		t.Errorf("leaf: %v", err)
	}
	a.Certificates[0][0] ^= 0xff
	if b.Certificates[0][0] == a.Certificates[0][0] {
		t.Error("two outcomes share the bytes of one certificate")
	}
}
