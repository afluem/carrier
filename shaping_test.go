package carrier_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/bounce"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func replyErr(stage bounce.Stage, code int, text string) *carrier.Error {
	e := carrier.Refuse(stage, code, text)
	e.Reply.Remote = "192.0.2.1:25"
	return e
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   *carrier.Error
		class carrier.Class
		scope carrier.Scope
		pause time.Duration
		rule  string
	}{
		{"delivered", nil, carrier.ClassNone, "", 0, ""},
		{"gmail rate by IP", replyErr(bounce.StageRCPT, 421, "4.7.28 Gmail has detected an unusual rate of unsolicited mail originating from your IP address."), carrier.ClassThrottle, carrier.ScopeIP, 10 * time.Minute, "gmail-rate"},
		{"gmail rate by DKIM domain", replyErr(bounce.StageMessage, 421, "4.7.28 Gmail has detected an unusual rate of unsolicited mail containing one of your URL or DKIM domain."), carrier.ClassThrottle, carrier.ScopeDomain, 10 * time.Minute, "gmail-rate"},
		{"gmail rate by SPF domain", replyErr(bounce.StageMessage, 421, "4.7.28 Gmail has detected an unusual rate of unsolicited mail originating from your SPF domain [example.org 35]."), carrier.ClassThrottle, carrier.ScopeDomain, 10 * time.Minute, "gmail-rate"},
		{"gmail rate at the greeting", replyErr(bounce.StageConnect, 421, "4.7.28 unusual rate"), carrier.ClassThrottle, carrier.ScopeIP, 10 * time.Minute, "gmail-rate"},
		{"gmail authentication", replyErr(bounce.StageMessage, 421, "4.7.26 This mail has been rate limited because it is unauthenticated."), carrier.ClassAuthentication, carrier.ScopeDomain, 0, "gmail-authentication"},
		{"recipient too fast", replyErr(bounce.StageRCPT, 450, "4.2.1 The user you are trying to contact is receiving mail too quickly."), carrier.ClassRecipient, carrier.ScopeRecipient, 0, "recipient-rate"},
		{"yahoo TSS04", replyErr(bounce.StageRCPT, 421, "4.7.0 [TSS04] Messages from 192.0.2.10 temporarily deferred due to unexpected volume or user complaints"), carrier.ClassThrottle, carrier.ScopeIP, 2 * time.Hour, "yahoo-tss04"},
		{"outlook connections", replyErr(bounce.StageConnect, 451, "4.7.652 The mail server [192.0.2.10] has exceeded the maximum number of connections."), carrier.ClassConnection, carrier.ScopeIP, 0, "outlook-connections"},
		{"outlook RP-001", replyErr(bounce.StageConnect, 421, "RP-001 (BAY004-MC1F12) Unfortunately, some messages from 192.0.2.10 weren't sent. Please try again."), carrier.ClassThrottle, carrier.ScopeIP, time.Hour, "outlook-rate"},
		{"outlook RP-002", replyErr(bounce.StageRCPT, 421, "RP-002 The mail server has exceeded the rate limit allowed on this connection."), carrier.ClassThrottle, carrier.ScopeIP, time.Hour, "outlook-rate"},
		{"outlook RP-003", replyErr(bounce.StageConnect, 421, "RP-003 The mail server has exceeded the connection limit allowed."), carrier.ClassConnection, carrier.ScopeIP, 0, "outlook-rp-connections"},
		{"outlook reputation", replyErr(bounce.StageRCPT, 451, "4.7.650 The mail server [192.0.2.10] has been temporarily rate limited due to IP reputation."), carrier.ClassThrottle, carrier.ScopeIP, time.Hour, "outlook-reputation"},
		{"orange connections", replyErr(bounce.StageConnect, 421, "mwinf5c10 ME Trop de connexions, veuillez verifier votre configuration. Too many connections, slow down. OFR004_104"), carrier.ClassConnection, carrier.ScopeIP, 0, "orange-connections"},
		{"orange connections, the reply Orange documents", replyErr(bounce.StageConnect, 421, "mwinf5c10 ME Trop de connexions, veuillez verifier votre configuration. Too many connections, slow down. OFR002_104"), carrier.ClassConnection, carrier.ScopeIP, 0, "orange-connections"},
		{"orange suspended", replyErr(bounce.StageConnect, 421, "Service refuse. Veuillez essayer plus tard. Service refused, please try later. OFR_999"), carrier.ClassThrottle, carrier.ScopeIP, 2 * time.Hour, "orange-suspended"},
		{"unnamed greeting", replyErr(bounce.StageConnect, 421, "4.3.2 Service not available"), carrier.ClassConnection, carrier.ScopeIP, 0, "greeting"},
		{"unnamed deferral", replyErr(bounce.StageRCPT, 451, "4.3.0 Temporary lookup failure"), carrier.ClassDeferral, carrier.ScopeIP, 0, "deferral"},
		{"permanent", replyErr(bounce.StageRCPT, 550, "5.7.1 [S3150] Unfortunately, messages from 192.0.2.10 weren't sent."), carrier.ClassNone, "", 0, ""},
		{"connect refused", &carrier.Error{Stage: bounce.StageConnect, Reply: carrier.Reply{Remote: "192.0.2.1:25"}, Temporary: true, Session: true, Err: errors.New("connection refused")}, carrier.ClassConnection, carrier.ScopeIP, 0, "connect"},
		{"refused destination", &carrier.Error{Stage: bounce.StageConnect, Temporary: true, Session: true, Err: carrier.ErrDestination}, carrier.ClassNone, "", 0, ""},
		{"TLS handshake", &carrier.Error{Stage: bounce.StageHELO, Reply: carrier.Reply{Remote: "192.0.2.1:25"}, Temporary: true, Session: true, Err: carrier.ErrTLSHandshake}, carrier.ClassNone, "", 0, ""},
		{"dropped at MAIL", &carrier.Error{Stage: bounce.StageMAIL, Reply: carrier.Reply{Remote: "192.0.2.1:25"}, Temporary: true, Session: true, Err: errors.New("EOF")}, carrier.ClassNone, "", 0, ""},
		{"DNS failure", &carrier.Error{Stage: bounce.StageConnect, Temporary: true, Err: errors.New("i/o timeout")}, carrier.ClassNone, "", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := carrier.Classify(tc.err)
			if got.Class != tc.class || got.Scope != tc.scope || got.Pause != tc.pause || got.Rule != tc.rule {
				t.Errorf("Classify = %+v, want class %q scope %q pause %v rule %q", got, tc.class, tc.scope, tc.pause, tc.rule)
			}
			if got.Rule != "" && got.Reference == "" {
				t.Errorf("rule %q has no source", got.Rule)
			}
		})
	}
}

func newClock() *carriertest.Clock {
	return carriertest.NewClock(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC))
}

func path(t *testing.T, e *carrier.Engine) carrier.PathStatus {
	t.Helper()
	paths := e.Paths()
	if len(paths) != 1 {
		t.Fatalf("Paths = %+v, want one path", paths)
	}
	return paths[0]
}

func TestThrottlePausesAndRamps(t *testing.T) {
	var throttled sync.Mutex
	throttle := true
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			throttled.Lock()
			defer throttled.Unlock()
			if throttle && strings.HasPrefix(line, "RCPT") {
				throttle = false
				return "421 4.7.28 Gmail has detected an unusual rate of unsolicited mail originating from your IP address."
			}
			return ""
		}
	})
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Connections = func(netip.Addr, string) int { return 3 }

	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDeferred || !out.NotBefore.Equal(clk.Now().Add(10*time.Minute)) {
		t.Fatalf("outcome %+v, want a deferral until the pause ends", out)
	}
	if p := path(t, e); p.State != carrier.StatePaused || p.Limit != 1 || p.Last.Rule != "gmail-rate" || p.Open != 0 {
		t.Errorf("path %+v, want paused at one connection by gmail-rate with no session kept open", p)
	}

	conns := mx.Connections()
	clk.Add(9 * time.Minute)
	working := e.Resolver
	e.Resolver = carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}}, IPErr: errors.New("the pause must not look up addresses")}
	out = e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Resolver = working
	if !errors.Is(out.Err, carrier.ErrPaused) || len(out.Sessions) != 0 || mx.Connections() != conns {
		t.Errorf("outcome %+v during the pause, want ErrPaused without a session", out)
	}

	clk.Add(time.Minute)
	for i := range 3 {
		if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
			t.Fatalf("delivery %d after the pause: %+v", i, out)
		}
	}
	if p := path(t, e); p.State != carrier.StateNormal || p.Limit != 3 {
		t.Errorf("path %+v, want normal at the ceiling after 1+2 clean deliveries", p)
	}
	var got []string
	for _, tr := range rec.All() {
		got = append(got, fmt.Sprintf("%s->%s %d->%d %s", tr.From, tr.To, tr.OldLimit, tr.NewLimit, tr.Signal.Rule))
		if tr.Provider != "mx.example.com" {
			t.Errorf("transition %+v names provider %q", tr, tr.Provider)
		}
	}
	want := []string{"normal->paused 3->1 gmail-rate", "paused->ramping 1->1 ", "ramping->ramping 1->2 ", "ramping->normal 2->3 "}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("transitions\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPathStartsBelowCeilingAndRamps(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Connections = func(netip.Addr, string) int { return 8 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.Limit != carrier.InitialConnections || p.State != carrier.StateRamping || p.Ceiling != 8 {
		t.Fatalf("path %+v, want ramping at %d under 8", p, carrier.InitialConnections)
	}
	for range 5 + 6 + 7 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	if p := path(t, e); p.Limit != 8 || p.State != carrier.StateNormal {
		t.Errorf("path %+v, want normal at 8 after a window per step", p)
	}
}

func TestConnectionSignalLowersLimit(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Greeting = "421 4.7.652 The mail server has exceeded the maximum number of connections."
	})
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.OnTransition = rec.Add
	for range 6 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	if p := path(t, e); p.Limit != 1 || p.State != carrier.StateRamping || p.Last.Rule != "outlook-connections" {
		t.Errorf("path %+v, want the limit down to one by outlook-connections", p)
	}
	if n := len(rec.All()); n != 4 {
		t.Errorf("%d transitions, want 4 (5 to 1, then no change at 1)", n)
	}
}

func TestDeferralWindow(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "451 4.3.0 Temporary lookup failure"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	for range carrier.DeferralMinAttempts - 1 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	if p := path(t, e); p.Limit != carrier.InitialConnections {
		t.Fatalf("path %+v, want no change below the window's minimum attempts", p)
	}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.Limit != carrier.InitialConnections-1 || p.Last.Rule != "deferral" {
		t.Errorf("path %+v, want one fewer connection once the window fills", p)
	}
}

func TestDeferralWindowExpires(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "451 4.3.0 Temporary lookup failure"
			}
			return ""
		}
	})
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	for range carrier.DeferralMinAttempts - 1 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	clk.Add(carrier.DeferralWindow)
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.Limit != carrier.InitialConnections {
		t.Errorf("path %+v, want the deferrals of an older window forgotten", p)
	}
}

func TestRecipientSignalKeepsPath(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "450 4.2.1 The user you are trying to contact is receiving mail too quickly."
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	for range 30 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	if p := path(t, e); p.State == carrier.StatePaused || p.Limit != carrier.InitialConnections {
		t.Errorf("path %+v, want a recipient limit to leave the path alone", p)
	}
}

func TestLimitClosesSessionsAbove(t *testing.T) {
	var mu sync.Mutex
	refuse := false
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			mu.Lock()
			defer mu.Unlock()
			if refuse && strings.HasPrefix(line, "RCPT") {
				return "451 4.7.652 too many connections"
			}
			return ""
		}
	})
	q := &memQueue{items: items(20, "example.com")}
	e := engine(mx, q)
	e.MessagesPerSession = func(netip.Addr, string) int { return 100 }
	if _, err := e.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); p.Idle < 2 {
		t.Fatalf("path %+v, want several idle sessions", p)
	}
	mu.Lock()
	refuse = true
	mu.Unlock()
	for range 4 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	if p := path(t, e); p.Open > p.Limit {
		t.Errorf("path %+v, want no more sessions open than the limit", p)
	}
}

func TestPausedPathStopsWaiters(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "421 4.7.0 [TSS04] Messages from 192.0.2.10 temporarily deferred"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Connections = func(netip.Addr, string) int { return 1 }
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "a.example.com.", Pref: 10}, {Host: "b.example.com.", Pref: 20}}},
		IP: map[string][]netip.Addr{"a.example.com": {local}, "b.example.com": {local}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	outs := make([]carrier.Outcome, 5)
	for i := range outs {
		wg.Go(func() { outs[i] = e.Deliver(ctx, items(1, "example.com")[0]) })
	}
	wg.Wait()
	for i, out := range outs {
		if out.Status != carrier.StatusDeferred || out.NotBefore.IsZero() {
			t.Errorf("item %d: %+v, want a deferral until the pause ends", i, out)
		}
	}
	if mx.Count("RCPT") != 1 {
		t.Errorf("RCPT sent %d times, want 1: the pause stops the waiting items and the next host", mx.Count("RCPT"))
	}
}

func TestPauseClosesOpenSession(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "451 4.7.28 unusual rate from your IP address"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.State != carrier.StatePaused || p.Open != 0 {
		t.Errorf("path %+v; want the session closed when the path pauses", p)
	}
	waitFor(t, func() bool { return mx.Count("QUIT") == 1 })
}

func TestOutcomeSignal(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "451 4.7.28 unusual rate of mail sent by your DKIM domain"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Signal.Class != carrier.ClassThrottle || out.Signal.Scope != carrier.ScopeDomain || out.Signal.Rule != "gmail-rate" {
		t.Fatalf("signal %+v, want a domain-scope throttle for the queue", out.Signal)
	}
	out = e.Deliver(t.Context(), items(1, "example.com")[0])
	if !errors.Is(out.Err, carrier.ErrPaused) || out.Signal.Class != carrier.ClassNone {
		t.Errorf("outcome %+v, want no signal while the path is paused", out)
	}
}

func TestPathStatusSeparatesPauses(t *testing.T) {
	throttled := false
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && !throttled {
				throttled = true
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Deliver(t.Context(), items(1, "example.com")[0])
	short, err := e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(5 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	p := path(t, e)
	signal := clk.Now().Add(10 * time.Minute)
	if !p.Until.Equal(signal) || !p.SignalUntil.Equal(signal) || !p.OverrideUntil.Equal(short.Until) || p.PauseOverride != short.ID {
		t.Fatalf("path %+v, want both pauses, the signal's the later", p)
	}
	if err := e.CancelOverride(short.ID, "operator", "done"); err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); p.State != carrier.StatePaused || !p.Until.Equal(signal) || !p.OverrideUntil.IsZero() || p.PauseOverride != "" {
		t.Fatalf("path %+v after the cancel, want still paused by the signal", p)
	}
	long, err := e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); !p.Until.Equal(long.Until) || !p.SignalUntil.Equal(signal) || p.PauseOverride != long.ID {
		t.Errorf("path %+v, want the override's pause the later", p)
	}
	clk.Add(10 * time.Minute)
	if p := path(t, e); !p.SignalUntil.IsZero() || !p.Until.Equal(long.Until) {
		t.Errorf("path %+v after the signal's pause, want only the override's", p)
	}
}

func TestPathStatusSaysWhatBinds(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.LimitBy != carrier.BoundCeiling || p.CleanToRaise != 0 || p.RateBy != carrier.BoundNone || !p.NextRateStep.IsZero() {
		t.Fatalf("path %+v, want the default ceiling and no rate", p)
	}
	e.Connections = func(netip.Addr, string) int { return 10 }
	e.Rate = func(netip.Addr, string) float64 { return 10 }
	if p := path(t, e); p.LimitBy != carrier.BoundController || p.Learned != carrier.InitialConnections || p.Clean != 1 || p.CleanToRaise != carrier.InitialConnections-1 || p.RateBy != carrier.BoundCeiling || !p.NextRateStep.IsZero() {
		t.Fatalf("path %+v, want the controller below a ceiling of 10, %d clean deliveries to go", p, carrier.InitialConnections-1)
	}
	if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: carrier.InitialConnections, Rate: 20, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); p.LimitBy != carrier.BoundController || p.LimitOverride != "" || p.RateBy != carrier.BoundCeiling || p.RateOverride != "" {
		t.Fatalf("path %+v, want an override at or above the limits not to bind", p)
	}
	o, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 2, Rate: 1, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); p.LimitBy != carrier.BoundOverride || p.LimitOverride != o.ID || p.Limit != 2 || p.Learned != carrier.InitialConnections ||
		p.RateBy != carrier.BoundOverride || p.RateOverride != o.ID || !near(p.LearnedRate, 10) {
		t.Fatalf("path %+v, want the override's caps over the learned limits", p)
	}
}

func TestPathStatusSaysWhenTheRateSteps(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 10 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	p := path(t, e)
	if want := clk.Now().Add(10*time.Minute + carrier.RampInterval); p.RateBy != carrier.BoundController || !near(p.LearnedRate, 5) || !p.NextRateStep.Equal(want) {
		t.Errorf("path %+v, want the cut rate to step at %s, the end of the pause plus %s", p, want, carrier.RampInterval)
	}
}

func TestUnusedPathsAreForgotten(t *testing.T) {
	var busy atomic.Bool
	busy.Store(true)
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "MAIL") && busy.Load() {
				return "421 4.7.0 too many connections, try later"
			}
			return ""
		}
	})
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	busy.Store(false)
	clk.Add(carrier.DefaultPathTTL - time.Minute)
	if p := e.Paths(); len(p) != 1 || p[0].Limit != carrier.InitialConnections-1 {
		t.Fatalf("paths %+v, want the path kept within the TTL", p)
	}
	clk.Add(carrier.DefaultPathTTL)
	if s, p := e.Snapshot(), e.Paths(); len(s.Paths) != 0 || len(p) != 0 {
		t.Fatalf("snapshot %+v, paths %+v; want the unused path forgotten", s.Paths, p)
	}
	tr := rec.All()
	if last := tr[len(tr)-1]; len(tr) != 2 || last.Cause != carrier.CausePathPruned || last.OldLimit != carrier.InitialConnections-1 || last.NewLimit != carrier.InitialConnections {
		t.Errorf("transitions %+v, want the signal then the prune back to the start", tr)
	}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.Limit != carrier.InitialConnections || p.Last.Class != "" {
		t.Errorf("path %+v, want a pruned path to start anew", p)
	}
}

func TestPathsInUseAreKept(t *testing.T) {
	throttle := func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	}
	t.Run("paused", func(t *testing.T) {
		clk := newClock()
		e := engine(carriertest.NewMX(t, throttle), &memQueue{})
		e.Now, e.PathTTL = clk.Now, time.Minute
		e.Deliver(t.Context(), items(1, "example.com")[0])
		e.Close()
		clk.Add(5 * time.Minute)
		if p := e.Paths(); len(p) != 1 {
			t.Fatalf("paths %+v, want a paused path kept", p)
		}
		clk.Add(10 * time.Minute)
		if p := e.Paths(); len(p) != 0 {
			t.Errorf("paths %+v, want it forgotten after the pause", p)
		}
	})
	t.Run("override", func(t *testing.T) {
		clk := newClock()
		var rec carriertest.Recorder
		e := engine(carriertest.NewMX(t), &memQueue{})
		e.Now, e.OnTransition, e.PathTTL = clk.Now, rec.Add, time.Minute
		e.Deliver(t.Context(), items(1, "example.com")[0])
		e.Close()
		o, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 1, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		clk.Add(30 * time.Minute)
		if p := e.Paths(); len(p) != 1 {
			t.Fatalf("paths %+v, want a path an override holds kept", p)
		}
		clk.Add(time.Hour)
		if p := e.Paths(); len(p) != 0 {
			t.Fatalf("paths %+v, want it forgotten after the override", p)
		}
		var got []string
		for _, x := range rec.All() {
			got = append(got, fmt.Sprintf("%s %s", x.Cause, x.Override))
		}
		if want := []string{"override-set " + o.ID, "override-expired " + o.ID, "path-pruned "}; !slices.Equal(got, want) {
			t.Errorf("transitions %q, want %q", got, want)
		}
	})
	t.Run("session", func(t *testing.T) {
		clk := newClock()
		e := engine(carriertest.NewMX(t), &memQueue{})
		e.Now, e.PathTTL, e.IdleTimeout = clk.Now, time.Minute, 2*time.Hour
		e.Deliver(t.Context(), items(1, "example.com")[0])
		clk.Add(time.Hour)
		if p := e.Paths(); len(p) != 1 || p[0].Idle != 1 {
			t.Errorf("paths %+v, want a path with an idle session within IdleTimeout kept", p)
		}
	})
}

func TestRunForgetsUnusedPaths(t *testing.T) {
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Close()
	clk.Add(carrier.DefaultPathTTL)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := e.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if tr := rec.All(); len(tr) != 1 || tr[0].Cause != carrier.CausePathPruned {
		t.Errorf("transitions %+v, want Run to forget the unused path", tr)
	}
}

func TestARateWaitFollowsTheClock(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Clock = clk
	e.Rate = func(netip.Addr, string) float64 { return 2 }
	for range 2 {
		if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
			t.Fatalf("outcome %+v, want the burst of 2 delivered", out)
		}
	}
	waited := make(chan int, 1)
	go func() {
		for clk.Waiting() == 0 {
			time.Sleep(time.Millisecond)
		}
		waited <- clk.Waiting()
		clk.Add(500 * time.Millisecond)
	}()
	start := time.Now()
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if took := time.Since(start); out.Status != carrier.StatusDelivered || took > 400*time.Millisecond {
		t.Errorf("outcome %s after %s, want delivered once the clock, not the system, passed the half second", out.Status, took)
	}
}

func TestASeedReplaysARun(t *testing.T) {
	mx := carriertest.NewMX(t)
	run := func(seed uint64) (hosts []string, ids []string) {
		clk := newClock()
		e := engine(mx, &memQueue{})
		e.Clock, e.Rand = clk, rand.New(rand.NewPCG(seed, 0))
		e.Resolver = carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "a.example.com.", Pref: 10}, {Host: "b.example.com.", Pref: 10}, {Host: "c.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"a.example.com": {local}, "b.example.com": {local}, "c.example.com": {local}},
		}
		defer e.Close()
		for range 12 {
			out := e.Deliver(t.Context(), items(1, "example.com")[0])
			if len(out.Sessions) == 0 {
				t.Fatalf("outcome %+v", out)
			}
			hosts = append(hosts, out.Sessions[0].Host)
		}
		for range 3 {
			o, err := e.Override(carrier.Override{Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, o.ID)
		}
		return hosts, ids
	}
	h1, i1 := run(1)
	h2, i2 := run(1)
	h3, i3 := run(2)
	if !slices.Equal(h1, h2) || !slices.Equal(i1, i2) {
		t.Errorf("seed 1 twice: hosts %q and %q, ids %q and %q; want the same run", h1, h2, i1, i2)
	}
	if slices.Equal(h1, h3) || slices.Equal(i1, i3) {
		t.Errorf("seeds 1 and 2: hosts %q and %q, ids %q and %q; want the seed to decide", h1, h3, i1, i3)
	}
}

func TestWaitsForASessionAndForIntervalFollowTheClock(t *testing.T) {
	t.Run("session", func(t *testing.T) {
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
		clk := newClock()
		e := engine(mx, &memQueue{})
		e.Clock, e.AttemptTimeout = clk, time.Minute
		e.Connections = func(netip.Addr, string) int { return 1 }
		go e.Deliver(t.Context(), items(1, "example.com")[0])
		<-inData
		go func() {
			for clk.Waiting() == 0 {
				time.Sleep(time.Millisecond)
			}
			clk.Add(time.Minute)
		}()
		start := time.Now()
		out := e.Deliver(t.Context(), items(1, "example.com")[0])
		if took := time.Since(start); out.Reason != carrier.ReasonTimeout || took > 600*time.Millisecond {
			t.Errorf("outcome %s after %s, want a timeout once the clock passed a minute", out.Reason, took)
		}
	})
	t.Run("interval", func(t *testing.T) {
		clk := newClock()
		q := &memQueue{}
		e := engine(carriertest.NewMX(t), q)
		e.Clock, e.Interval = clk, time.Hour
		ctx, cancel := context.WithCancel(t.Context())
		ran := make(chan error)
		go func() { ran <- e.Run(ctx) }()
		for clk.Waiting() == 0 {
			time.Sleep(time.Millisecond)
		}
		q.mu.Lock()
		q.items = items(1, "example.com")
		q.mu.Unlock()
		clk.Add(time.Hour)
		deadline := time.Now().Add(2 * time.Second)
		for {
			q.mu.Lock()
			n := len(q.outcomes)
			q.mu.Unlock()
			if n == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("no claim after the clock passed Interval")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		if err := <-ran; err != nil {
			t.Fatal(err)
		}
	})
}

func TestConcurrentThrottlesCutTheRateOnce(t *testing.T) {
	clk := newClock()
	var hold atomic.Bool
	hold.Store(true)
	gate := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(4)
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				if hold.Load() {
					arrived.Done()
					<-gate
				}
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Clock = clk
	e.Rate = func(netip.Addr, string) float64 { return 100 }
	var wg sync.WaitGroup
	for _, it := range items(4, "example.com") {
		wg.Go(func() { e.Deliver(t.Context(), it) })
	}
	arrived.Wait()
	hold.Store(false)
	close(gate)
	wg.Wait()
	if p := path(t, e); p.Rate != 50 || p.State != carrier.StatePaused {
		t.Fatalf("rate %v state %s after four replies to one throttle, want one cut to 50 and a pause", p.Rate, p.State)
	}
	clk.Add(11 * time.Minute)
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.Rate != 25 {
		t.Errorf("rate %v after a throttle past the pause, want a second cut to 25", p.Rate)
	}
}

func TestSweepClosesIdleSessions(t *testing.T) {
	clk := newClock()
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Now, e.PathTTL = clk.Now, time.Hour
	e.Deliver(t.Context(), items(1, "example.com")[0])
	clk.Add(carrier.DefaultIdleTimeout - time.Second)
	if p := path(t, e); p.Open != 1 || p.Idle != 1 {
		t.Fatalf("path %+v, want the session kept within IdleTimeout", p)
	}
	clk.Add(time.Second)
	if p := path(t, e); p.Open != 0 || p.Idle != 0 {
		t.Fatalf("path %+v, want the idle session closed past IdleTimeout", p)
	}
	deadline := time.Now().Add(2 * time.Second)
	for mx.Count("QUIT") != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := mx.Count("QUIT"); n != 1 {
		t.Errorf("%d QUIT, want the idle session ended with QUIT", n)
	}
	clk.Add(time.Hour)
	if p := e.Paths(); len(p) != 0 {
		t.Errorf("paths %+v, want the path forgotten once its session closed and PathTTL passed", p)
	}
}
