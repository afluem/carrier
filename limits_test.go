package carrier_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestRateDefersPastTheWait(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 0.1 }
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Fatalf("first item: %+v", out)
	}
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if !errors.Is(out.Err, carrier.ErrRateLimited) || !out.NotBefore.Equal(clk.Now().Add(10*time.Second)) || len(out.Sessions) != 0 || out.Signal.Class != carrier.ClassNone {
		t.Fatalf("second item: %+v, want ErrRateLimited until 10s later without a session", out)
	}
	clk.Add(10 * time.Second)
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Errorf("item after the interval: %+v", out)
	}
}

func TestRateWaitsWithinTheWait(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Rate = func(netip.Addr, string) float64 { return 20 }
	start := time.Now()
	for i := range 25 {
		if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
			t.Fatalf("item %d: %+v", i, out)
		}
	}
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Errorf("25 items at 20/s with a burst of 20 took %v, want at least 200ms", took)
	}
}

func TestThrottleCutsRateAndRamps(t *testing.T) {
	var mu sync.Mutex
	throttle := true
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			mu.Lock()
			defer mu.Unlock()
			if throttle && strings.HasPrefix(line, "RCPT") {
				throttle = false
				return "421 4.7.28 unusual rate from your IP address"
			}
			return ""
		}
	})
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Rate = func(netip.Addr, string) float64 { return 10 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.State != carrier.StatePaused || !near(p.Rate, 5) || !near(p.RateCeiling, 10) {
		t.Fatalf("path %+v, want paused at half the rate", p)
	}
	last := rec.All()[len(rec.All())-1]
	if !near(last.OldRate, 10) || !near(last.NewRate, 5) || last.Signal.Rule != "gmail-rate" {
		t.Errorf("transition %+v, want the rate cut from 10 to 5 by gmail-rate", last)
	}
	clk.Add(10 * time.Minute)
	if p := path(t, e); p.State != carrier.StateRamping || !near(p.Rate, 5) {
		t.Errorf("path %+v at the end of the pause, want ramping at 5", p)
	}
	for _, want := range []float64{6.25, 7.8125, 9.765625, 10} {
		clk.Add(carrier.RampInterval)
		if p := path(t, e); !near(p.Rate, want) {
			t.Errorf("rate %v, want %v", p.Rate, want)
		}
	}
}

func TestRateFloor(t *testing.T) {
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") {
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	e := engine(mx, &memQueue{})
	e.Rate = func(netip.Addr, string) float64 { return 0.02 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); !near(p.Rate, carrier.MinRate) {
		t.Errorf("rate %v, want the floor %v", p.Rate, carrier.MinRate)
	}
}

func TestOverrideRefused(t *testing.T) {
	e := engine(carriertest.NewMX(t), &memQueue{})
	now := time.Now()
	for _, o := range []carrier.Override{
		{Pause: true, Until: now.Add(time.Hour)},
		{Reason: "noise", Pause: true, Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Connections: -1, Rate: 1, Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Pause: true, Until: now.Add(-time.Minute)},
		{Actor: "operator", Reason: "noise", Pause: true, Until: now.Add(carrier.MaxOverride + time.Minute)},
		{Actor: "operator", Reason: "noise", Rate: math.NaN(), Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Rate: math.Inf(1), Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Pause: true, Rate: math.Inf(-1), Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Rate: 1e-12, Until: now.Add(time.Hour)},
		{Actor: "operator", Reason: "noise", Rate: carrier.MinRate / 2, Until: now.Add(time.Hour)},
	} {
		if _, err := e.Override(o); err == nil {
			t.Errorf("Override(%+v) succeeded", o)
		}
	}
	if len(e.Overrides()) != 0 {
		t.Fatalf("overrides %+v after refused calls", e.Overrides())
	}
	if _, err := e.Override(carrier.Override{Actor: "operator", Reason: "noise", Rate: carrier.MinRate, Until: now.Add(time.Hour)}); err != nil {
		t.Errorf("an override at MinRate: %v", err)
	}
	if _, err := json.Marshal(e.Snapshot()); err != nil {
		t.Errorf("the snapshot does not marshal: %v", err)
	}
	if err := e.CancelOverride("missing", "operator", "resolved"); err == nil {
		t.Error("CancelOverride of an unknown id succeeded")
	}
}

func TestOverridePausesUntilCancelled(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	o, err := e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Reason: "complaints spike", Actor: "agent:triage", Until: clk.Now().Add(time.Hour)})
	if err != nil || o.ID == "" {
		t.Fatalf("Override = %+v, %v", o, err)
	}
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if !errors.Is(out.Err, carrier.ErrPaused) || !out.NotBefore.Equal(o.Until) || len(mx.Messages()) != 1 {
		t.Fatalf("outcome %+v, want ErrPaused until the override ends without a connection", out)
	}
	if got := e.Overrides(); len(got) != 1 || got[0].ID != o.ID {
		t.Errorf("Overrides = %+v", got)
	}
	if err := e.CancelOverride(o.ID, "operator", "resolved"); err != nil {
		t.Fatal(err)
	}
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Errorf("outcome after cancel: %+v", out)
	}
	tr := rec.All()
	if len(tr) < 2 || tr[0].To != carrier.StatePaused || tr[0].Actor != "agent:triage" || tr[0].Override != o.ID || tr[0].Cause != carrier.CauseOverrideSet || tr[0].Reason != "complaints spike" ||
		tr[1].From != carrier.StatePaused || tr[1].Override != o.ID || tr[1].Cause != carrier.CauseOverrideCancelled || tr[1].Actor != "operator" || tr[1].Reason != "resolved" {
		t.Errorf("transitions %+v, want the pause and its cancel by the agent's override", tr)
	}
}

func TestOverrideCapsAndExpires(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Rate = func(netip.Addr, string) float64 { return 50 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	o, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 1, Rate: 2, Reason: "warm-up", Actor: "operator", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	wider, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 99, Rate: 99, Actor: "agent", Reason: "wider", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	p := path(t, e)
	if p.Limit != 1 || !near(p.Rate, 2) || p.State != carrier.StateRamping || len(p.Overrides) != 2 {
		t.Fatalf("path %+v, want the override's limits", p)
	}
	if p := path(t, e); p.Limit != 1 || !near(p.Rate, 2) {
		t.Errorf("limit %d, rate %v; want an override never to raise a limit", p.Limit, p.Rate)
	}
	clk.Add(time.Hour)
	if p := path(t, e); p.Limit != carrier.InitialConnections || !near(p.Rate, 50) || len(p.Overrides) != 0 || len(e.Overrides()) != 0 {
		t.Errorf("path %+v after the overrides ended, want the controller's limits", p)
	}
	tr := rec.All()
	var got []string
	for _, x := range tr {
		got = append(got, fmt.Sprintf("%s %s %s %d->%d", x.Cause, x.Override, x.Actor, x.OldLimit, x.NewLimit))
	}
	want := []string{
		fmt.Sprintf("override-set %s operator 5->1", o.ID),
		fmt.Sprintf("override-set %s agent 1->1", wider.ID),
		fmt.Sprintf("override-expired %s operator 1->5", o.ID),
		fmt.Sprintf("override-expired %s agent 5->5", wider.ID),
	}
	if !slices.Equal(got, want) {
		t.Errorf("transitions %q, want %q: a cap that does not bind and each expiry are recorded", got, want)
	}
}

func TestRateBurst(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Rate = func(netip.Addr, string) float64 { return 20 }
	start := time.Now()
	for range 20 {
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("a burst of 20 at 20/s took %v, want no wait", took)
	}
}

func TestRateCeilingLowered(t *testing.T) {
	mx := carriertest.NewMX(t)
	var mu sync.Mutex
	ceiling := 10.0
	e := engine(mx, &memQueue{})
	e.Rate = func(netip.Addr, string) float64 { mu.Lock(); defer mu.Unlock(); return ceiling }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	mu.Lock()
	ceiling = 4
	mu.Unlock()
	if p := path(t, e); !near(p.Rate, 4) || p.State != carrier.StateNormal {
		t.Errorf("path %+v, want the rate at the lowered ceiling", p)
	}
}

func TestRateOverrideOnlyIsRamping(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Rate = func(netip.Addr, string) float64 { return 50 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Rate: 1, Actor: "operator", Reason: "slow", Until: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if p := path(t, e); p.Limit != p.Ceiling || p.State != carrier.StateRamping {
		t.Errorf("path %+v, want ramping when only the rate is held below its ceiling", p)
	}
}

func TestForceSkipsASignalPauseAndRate(t *testing.T) {
	var throttled atomic.Bool
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && throttled.CompareAndSwap(false, true) {
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 0.1 }
	it := items(1, "example.com")[0]
	if out := e.Deliver(t.Context(), it); out.Status != carrier.StatusDeferred {
		t.Fatalf("outcome %+v, want the throttle", out)
	}
	if p := path(t, e); p.State != carrier.StatePaused {
		t.Fatalf("path %+v, want paused by the signal", p)
	}
	if out := e.Deliver(t.Context(), it); !errors.Is(out.Err, carrier.ErrPaused) {
		t.Fatalf("outcome %+v, want the pause", out)
	}
	it.Force = true
	if out := e.Deliver(t.Context(), it); !errors.Is(out.Err, carrier.ErrRateLimited) || out.Reason != carrier.ReasonRate {
		t.Fatalf("forced item at once: %+v, want deferred by the rate ceiling", out)
	}
	for i := range 2 {
		clk.Add(10 * time.Second)
		if out := e.Deliver(t.Context(), it); out.Status != carrier.StatusDelivered {
			t.Fatalf("forced item %d: %+v, want delivered through the signal's pause at the ceiling's pace, not the cut rate's", i, out)
		}
	}
	if p := path(t, e); p.State != carrier.StatePaused || p.Open != 0 {
		t.Errorf("path %+v, want still paused with no session kept", p)
	}
}

func TestForceObeysAnOverride(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	pause, err := e.Override(carrier.Override{Pause: true, Actor: "operator", Reason: "complaints", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	it := items(1, "example.com")[0]
	it.Force = true
	out := e.Deliver(t.Context(), it)
	if !errors.Is(out.Err, carrier.ErrPaused) || !out.NotBefore.Equal(pause.Until) || mx.Connections() != 0 {
		t.Fatalf("forced item under an override pause: %+v, %d connections; want ErrPaused until %s and none", out, mx.Connections(), pause.Until)
	}
	if err := e.CancelOverride(pause.ID, "operator", "resolved"); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Rate: 0.1, Actor: "operator", Reason: "complaints", Until: clk.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if out := e.Deliver(t.Context(), it); out.Status != carrier.StatusDelivered {
		t.Fatalf("first forced item under an override rate: %+v", out)
	}
	if out := e.Deliver(t.Context(), it); !errors.Is(out.Err, carrier.ErrRateLimited) || out.NotBefore.IsZero() {
		t.Fatalf("second forced item: %+v, want the override's rate", out)
	}
}

func TestForceObeysAPauseThatStartsBeforeTheSession(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	var pause carrier.Override
	e.TLSPolicy = func(context.Context, string) (*carrier.TLSPolicy, error) {
		var err error
		pause, err = e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "complaints", Until: clk.Now().Add(time.Hour)})
		return nil, err
	}
	it := items(1, "example.com")[0]
	it.Force = true
	out := e.Deliver(t.Context(), it)
	if !errors.Is(out.Err, carrier.ErrPaused) || mx.Connections() != 0 {
		t.Fatalf("forced item paused after admission: %+v, %d connections; want ErrPaused until %s and none", out, mx.Connections(), pause.Until)
	}
}

func TestATinyRateCeilingWaitsAtTheFloor(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 1e-12 }
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Fatalf("first item: %+v", out)
	}
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if want := clk.Now().Add(time.Minute); !errors.Is(out.Err, carrier.ErrRateLimited) || !out.NotBefore.Equal(want) {
		t.Fatalf("second item: %v not before %s, want ErrRateLimited until %s, one message a minute", out.Err, out.NotBefore, want)
	}
}

func TestOverrideRefusesAnUnknownProvider(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	until := clk.Now().Add(time.Hour)
	if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: until}); !errors.Is(err, carrier.ErrUnknownPath) {
		t.Fatalf("an override on a path not used yet: %v, want ErrUnknownPath", err)
	}
	if _, err := e.Override(carrier.Override{Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: until}); err != nil {
		t.Errorf("an override on a known provider without traffic: %v", err)
	}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if _, err := e.Override(carrier.Override{Provider: "mx.unknown.example", Pause: true, Actor: "operator", Reason: "x", Until: until}); !errors.Is(err, carrier.ErrUnknownPath) {
		t.Errorf("an override on a misspelled path: %v, want ErrUnknownPath", err)
	}
	if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: until}); err != nil {
		t.Errorf("an override on a path in use: %v", err)
	}
	if ps := e.Paths(); len(ps) != 1 || ps[0].Provider != "mx.example.com" {
		t.Errorf("paths %+v, want only the path in use", ps)
	}
}

func TestAnOverrideHoldsEveryPathItNames(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	for _, tc := range []struct {
		name   string
		o      carrier.Override
		paused map[netip.Addr]map[string]bool
	}{
		{"one source, every provider", carrier.Override{Source: a}, map[netip.Addr]map[string]bool{
			a: {"example.com": true, "example.org": true}, b: {"example.com": false, "example.org": false}}},
		{"one provider, every source", carrier.Override{Provider: "mx.example.com"}, map[netip.Addr]map[string]bool{
			a: {"example.com": true, "example.org": false}, b: {"example.com": true, "example.org": false}}},
		{"one path", carrier.Override{Source: b, Provider: "mx.example.com"}, map[netip.Addr]map[string]bool{
			a: {"example.com": false, "example.org": false}, b: {"example.com": true, "example.org": false}}},
		{"every path", carrier.Override{}, map[netip.Addr]map[string]bool{
			a: {"example.com": true, "example.org": true}, b: {"example.com": true, "example.org": true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mx := carriertest.NewMX(t)
			clk := newClock()
			var rec carriertest.Recorder
			e := engine(mx, &memQueue{})
			e.Now, e.OnTransition = clk.Now, rec.Add
			e.Resolver = carriertest.Resolver{
				MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}, "example.org": {{Host: "mx.example.org.", Pref: 10}}},
				IP: map[string][]netip.Addr{"mx.example.com": {local}, "mx.example.org": {local}},
			}
			from := a
			e.Route = func(context.Context, carrier.Item) (carrier.Source, error) { return carrier.Source{Addr: from}, nil }
			e.Deliver(t.Context(), items(1, "example.com")[0])
			o := tc.o
			o.Pause, o.Reason, o.Actor, o.Until = true, "x", "operator", clk.Now().Add(time.Hour)
			o, err := e.Override(o)
			if err != nil {
				t.Fatal(err)
			}
			if tr := rec.All(); tc.paused[a]["example.com"] != (len(tr) == 1 && tr[0].To == carrier.StatePaused && tr[0].Override == o.ID && tr[0].Actor == "operator") {
				t.Errorf("transitions %+v on the path in use", tr)
			}
			for _, src := range []netip.Addr{a, b} {
				for _, domain := range []string{"example.com", "example.org"} {
					from = src
					out := e.Deliver(t.Context(), items(1, domain)[0])
					if got := errors.Is(out.Err, carrier.ErrPaused); got != tc.paused[src][domain] {
						t.Errorf("%s to %s: %v, want paused %v", src, domain, out.Err, tc.paused[src][domain])
					}
				}
			}

			next := engine(mx, &memQueue{})
			next.Now, next.Resolver, next.Route = clk.Now, e.Resolver, e.Route
			mustRestore(t, next, e.Snapshot())
			from = b
			if got := errors.Is(next.Deliver(t.Context(), items(1, "example.org")[0]).Err, carrier.ErrPaused); got != tc.paused[b]["example.org"] {
				t.Errorf("after restore, %s to example.org paused %v, want %v", b, got, tc.paused[b]["example.org"])
			}
		})
	}
}

func TestARetriedOverrideIsOne(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	var ids []string
	for round := range 30 {
		req := carrier.Override{Key: fmt.Sprintf("ticket-%d", round), Provider: "mx.example.com", Pause: true, Reason: "abuse report", Actor: "agent:triage", Until: clk.Now().Add(time.Hour)}
		var wg sync.WaitGroup
		ids = make([]string, 20)
		for i := range ids {
			wg.Go(func() {
				o, err := e.Override(req)
				if err != nil {
					t.Error(err)
				}
				ids[i] = o.ID
			})
		}
		wg.Wait()
		got := e.Overrides()
		if len(got) != 1 || slices.ContainsFunc(ids, func(id string) bool { return id != got[0].ID }) {
			t.Fatalf("round %d: overrides %+v, ids %v; want one override for one key", round, got, ids)
		}
		if err := e.CancelOverride(ids[0], "operator", "resolved"); err != nil {
			t.Fatal(err)
		}
	}
	if tr := rec.All(); len(tr) != 60 {
		t.Errorf("%d transitions, want a pause and its cancel per round", len(tr))
	}
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Errorf("outcome after cancelling the one override: %+v", out)
	}
}

func TestAnOverrideWithAKeyInForceChangesIt(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	for _, src := range []netip.Addr{a, b} {
		e.Route = func(context.Context, carrier.Item) (carrier.Source, error) { return carrier.Source{Addr: src}, nil }
		e.Deliver(t.Context(), items(1, "example.com")[0])
	}
	first, err := e.Override(carrier.Override{Key: "k", Source: a, Connections: 1, Reason: "x", Actor: "agent", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.Override(carrier.Override{Key: "k", Source: b, Connections: 2, Reason: "x", Actor: "operator", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || len(e.Overrides()) != 1 || e.Overrides()[0].Source != b {
		t.Fatalf("overrides %+v, want the one override moved to %s under its ID", e.Overrides(), b)
	}
	ps := e.Paths()
	if ps[0].Limit != carrier.InitialConnections || ps[1].Limit != 2 {
		t.Errorf("limits %d and %d, want the first path released and the second held at 2", ps[0].Limit, ps[1].Limit)
	}
	tr := rec.All()
	if len(tr) != 3 || tr[0].Cause != carrier.CauseOverrideSet || tr[1].Cause != carrier.CauseOverrideChanged || tr[1].Source != a || tr[1].NewLimit != carrier.InitialConnections || tr[2].Source != b || tr[2].NewLimit != 2 || tr[2].Actor != "operator" || tr[2].Override != first.ID {
		t.Errorf("transitions %+v, want the hold of a, then its release and the hold of b by the operator", tr)
	}
}

func TestSetOverridesReconciles(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	until := clk.Now().Add(time.Hour)
	unkeyed, err := e.Override(carrier.Override{Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: until})
	if err != nil {
		t.Fatal(err)
	}
	set, err := e.SetOverrides("operator", []carrier.Override{
		{Key: "cap", Provider: "mx.example.com", Connections: 3, Actor: "operator", Reason: "x", Until: until},
		{Key: "gone", Provider: "yahoo", Pause: true, Actor: "operator", Reason: "x", Until: until},
	})
	if err != nil || len(set) != 2 || set[0].ID == "" {
		t.Fatalf("SetOverrides = %+v, %v", set, err)
	}
	before := e.Overrides()
	for _, bad := range [][]carrier.Override{
		{{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: until}},
		{{Key: "a", Pause: true, Actor: "operator", Reason: "x", Until: until}, {Key: "a", Pause: true, Actor: "operator", Reason: "x", Until: until}},
		{{Key: "a", Pause: true, Actor: "operator", Reason: "x", Until: until}, {Key: "b", Rate: math.NaN(), Actor: "operator", Reason: "x", Until: until}},
		{{Key: "a", Provider: "mx.unknown.example", Pause: true, Actor: "operator", Reason: "x", Until: until}},
	} {
		if _, err := e.SetOverrides("operator", bad); err == nil {
			t.Errorf("SetOverrides(%+v) succeeded", bad)
		}
	}
	if got := e.Overrides(); !slices.EqualFunc(got, before, func(a, b carrier.Override) bool { return a.ID == b.ID }) {
		t.Fatalf("overrides %+v after refused lists, want %+v", got, before)
	}

	n := len(rec.All())
	again, err := e.SetOverrides("operator", []carrier.Override{
		{Key: "cap", Provider: "mx.example.com", Connections: 2, Actor: "operator", Reason: "x", Until: until},
		{Key: "new", Provider: "outlook", Rate: 1, Actor: "operator", Reason: "x", Until: until},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := e.Overrides()
	keys := map[string]string{}
	for _, o := range got {
		keys[o.Key] = o.ID
	}
	if len(got) != 3 || keys["cap"] != set[0].ID || keys["new"] != again[1].ID || keys[""] != unkeyed.ID {
		t.Fatalf("overrides %+v, want cap changed under its ID, gone cancelled, new added, the unkeyed one left", got)
	}
	if p := path(t, e); p.Limit != 2 {
		t.Errorf("limit %d, want the changed cap", p.Limit)
	}
	if tr := rec.All()[n:]; len(tr) != 1 || tr[0].NewLimit != 2 || tr[0].Override != set[0].ID {
		t.Errorf("transitions %+v, want one for the path in use", tr)
	}
	if _, err := e.SetOverrides("operator", nil); err != nil || len(e.Overrides()) != 1 {
		t.Errorf("SetOverrides(nil): %v, overrides %+v; want only the unkeyed one", err, e.Overrides())
	}
}

func TestCancellingNeedsAnActorAndAReason(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	o, err := e.Override(carrier.Override{Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][2]string{{"", "resolved"}, {"agent", ""}} {
		if err := e.CancelOverride(o.ID, args[0], args[1]); err == nil {
			t.Errorf("CancelOverride by %q for %q succeeded", args[0], args[1])
		}
	}
	if _, err := e.SetOverrides("", nil); err == nil {
		t.Error("SetOverrides without an actor succeeded")
	}
	if len(e.Overrides()) != 1 {
		t.Errorf("overrides %+v, want the override still in force", e.Overrides())
	}
}

func TestSetOverridesCancelsAsItsActor(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if _, err := e.SetOverrides("sync", []carrier.Override{{Key: "k", Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetOverrides("sync", nil); err != nil {
		t.Fatal(err)
	}
	tr := rec.All()
	if len(tr) != 2 || tr[0].Actor != "operator" || tr[1].Cause != carrier.CauseOverrideCancelled || tr[1].Actor != "sync" || tr[1].Reason == "" {
		t.Errorf("transitions %+v, want the set by the operator and the cancel by the sync", tr)
	}
}

func TestTransitionCauses(t *testing.T) {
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
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Deliver(t.Context(), items(1, "example.com")[0])
	clk.Add(10 * time.Minute)
	e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Deliver(t.Context(), items(1, "example.com")[0])
	var got []carrier.Cause
	for _, x := range rec.All() {
		got = append(got, x.Cause)
	}
	want := []carrier.Cause{carrier.CauseSignal, carrier.CausePauseEnded, carrier.CauseRamp}
	if !slices.Equal(got, want) {
		t.Errorf("causes %q, want %q", got, want)
	}
	if tr := rec.All(); tr[0].Signal.Rule != "gmail-rate" || tr[0].Actor != "" {
		t.Errorf("signal transition %+v, want the rule and no actor", tr[0])
	}
}

func TestAConnectionSignalIsACause(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(mx, &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Deliver(t.Context(), items(1, "example.com")[0])
	mx.Greeting = "421 4.7.0 too many connections, try later"
	e.Close()
	e.Deliver(t.Context(), items(1, "example.com")[0])
	tr := rec.All()
	if len(tr) != 1 || tr[0].Cause != carrier.CauseSignal || tr[0].NewLimit != tr[0].OldLimit-1 || tr[0].To == carrier.StatePaused {
		t.Errorf("transitions %+v, want one fewer connection caused by the signal", tr)
	}
}

func TestAKeyedRequestWithNewFieldsChangesTheOverride(t *testing.T) {
	clk := newClock()
	base := carrier.Override{Key: "k", Provider: "google", Connections: 2, Rate: 1, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)}
	for name, edit := range map[string]func(*carrier.Override){
		"connections": func(o *carrier.Override) { o.Connections = 3 },
		"rate":        func(o *carrier.Override) { o.Rate = 2 },
		"pause":       func(o *carrier.Override) { o.Pause = true },
		"until":       func(o *carrier.Override) { o.Until = o.Until.Add(time.Minute) },
		"reason":      func(o *carrier.Override) { o.Reason = "y" },
		"actor":       func(o *carrier.Override) { o.Actor = "agent" },
		"provider":    func(o *carrier.Override) { o.Provider = "yahoo" },
		"source":      func(o *carrier.Override) { o.Source = netip.MustParseAddr("192.0.2.1") },
	} {
		e := engine(carriertest.NewMX(t), &memQueue{})
		e.Now = clk.Now
		first, err := e.Override(base)
		if err != nil {
			t.Fatal(err)
		}
		next := base
		edit(&next)
		got, err := e.Override(next)
		if err != nil {
			t.Fatal(err)
		}
		if o := e.Overrides(); got.ID != first.ID || len(o) != 1 || !o[0].Until.Equal(next.Until) || o[0].Connections != next.Connections ||
			o[0].Rate != next.Rate || o[0].Pause != next.Pause || o[0].Reason != next.Reason || o[0].Actor != next.Actor ||
			o[0].Provider != next.Provider || o[0].Source != next.Source {
			t.Errorf("%s: overrides %+v, want the new fields under ID %s", name, o, first.ID)
		}
	}
}

func TestPreviewOverrideChangesNothing(t *testing.T) {
	throttle := func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && strings.Contains(line, "pause") {
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	}
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(carriertest.NewMX(t, throttle), &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	e.Rate = func(netip.Addr, string) float64 { return 10 }
	r := e.Resolver.(carriertest.Resolver)
	r.MX["example.org"] = []*net.MX{{Host: "mx.example.org.", Pref: 10}}
	r.IP["mx.example.org"] = []netip.Addr{local}
	e.Deliver(t.Context(), items(1, "example.org")[0])
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 1, Actor: "agent", Reason: "short", Until: clk.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	clk.Add(2 * time.Minute)
	if got, err := e.PreviewOverride(carrier.Override{Provider: "mx.example.com", Connections: 3, Actor: "agent", Reason: "x", Until: clk.Now().Add(time.Hour)}); err != nil || len(got) != 1 || len(got[0].Overrides) != 1 || got[0].Limit != 3 {
		t.Fatalf("preview %+v, %v; want only the previewed override past the expired one, on the one path it holds", got, err)
	}
	before, transitions := e.Paths(), len(rec.All())
	until := clk.Now().Add(time.Hour)
	o := carrier.Override{Provider: "mx.example.com", Connections: 2, Rate: 1, Actor: "agent", Reason: "x", Until: until}

	got, err := e.PreviewOverride(o)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Limit != 2 || got[0].LimitBy != carrier.BoundOverride || got[0].LimitOverride != carrier.PreviewID ||
		got[0].Rate != 1 || got[0].RateBy != carrier.BoundOverride || got[0].State != carrier.StateRamping || len(got[0].Overrides) != 1 || !got[0].Overrides[0].Until.Equal(until) {
		t.Fatalf("preview %+v, want the path capped at 2 and 1/s by the previewed override", got)
	}
	if after := e.Paths(); !reflect.DeepEqual(after, before) || len(e.Overrides()) != 0 || len(rec.All()) != transitions {
		t.Errorf("after the preview: paths %+v, %d overrides, %d transitions; want nothing changed", after, len(e.Overrides()), len(rec.All())-transitions)
	}

	for _, bad := range []carrier.Override{
		{Provider: "mx.example.com", Connections: 2, Actor: "agent", Until: until},
		{Provider: "mx.example.net", Connections: 2, Actor: "agent", Reason: "x", Until: until},
		{Provider: "mx.example.com", Connections: 2, Actor: "agent", Reason: "x", Until: clk.Now().Add(carrier.MaxOverride + time.Minute)},
	} {
		_, perr := e.PreviewOverride(bad)
		_, oerr := e.Override(bad)
		if perr == nil || oerr == nil || perr.Error() != oerr.Error() {
			t.Errorf("preview %v, Override %v; want the same refusal", perr, oerr)
		}
	}

	keyed, err := e.Override(carrier.Override{Key: "k", Provider: "mx.example.com", Connections: 1, Actor: "operator", Reason: "x", Until: until})
	if err != nil {
		t.Fatal(err)
	}
	got, err = e.PreviewOverride(carrier.Override{Key: "k", Provider: "mx.example.com", Connections: 3, Actor: "operator", Reason: "y", Until: until})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Provider != "mx.example.com" || got[0].Limit != 3 || got[0].LimitOverride != keyed.ID || len(got[0].Overrides) != 1 {
		t.Errorf("preview %+v, want the keyed override replaced at 3 under its ID", got)
	}
	if p := e.Paths(); p[0].Provider != "mx.example.com" || p[0].Limit != 1 {
		t.Errorf("paths %+v after previewing a change, want the keyed override's 1", p)
	}

	if err := e.CancelOverride(keyed.ID, "operator", "x"); err != nil {
		t.Fatal(err)
	}
	pause := items(1, "example.com")[0]
	pause.Message.To = []string{"pause@example.com"}
	e.Deliver(t.Context(), pause)
	got, err = e.PreviewOverride(carrier.Override{Provider: "mx.example.com", Rate: 5, Actor: "agent", Reason: "x", Until: until})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].State != carrier.StatePaused || got[0].SignalUntil.IsZero() || !got[0].OverrideUntil.IsZero() {
		t.Errorf("preview %+v, want the signal's pause shown as still in force", got)
	}
}

func TestPreviewOverrideSeesOneStateOfTheOverrides(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	e.Deliver(t.Context(), items(1, "example.com")[0])
	keyed := func(n int) carrier.Override {
		return carrier.Override{Key: "k", Provider: "mx.example.com", Connections: n, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)}
	}
	if _, err := e.Override(keyed(1)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(done)
		for range 2000 {
			cur := e.Overrides()
			if len(cur) == 1 {
				_ = e.CancelOverride(cur[0].ID, "operator", "x")
			}
			_, _ = e.Override(keyed(1))
		}
	})
	for {
		select {
		case <-done:
			wg.Wait()
			return
		default:
		}
		got, err := e.PreviewOverride(keyed(2))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || len(got[0].Overrides) != 1 || got[0].Limit != 2 {
			t.Fatalf("preview %+v, want only the previewed override under the key", got)
		}
	}
}
