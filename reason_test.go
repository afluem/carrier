package carrier_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestEveryOutcomeSaysWhy(t *testing.T) {
	replyTo := func(prefix, reply string) func(*carriertest.MX) {
		return func(m *carriertest.MX) {
			m.Reply = func(line string) string {
				if strings.HasPrefix(line, prefix) {
					return reply
				}
				return ""
			}
		}
	}
	throttleOnce := func(m *carriertest.MX) {
		done := false
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && !done {
				done = true
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	}
	pause := func(d time.Duration) func(*carrier.Engine, *carriertest.Clock) string {
		return func(e *carrier.Engine, clk *carriertest.Clock) string {
			o, err := e.Override(carrier.Override{Provider: "mx.example.com", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(d)})
			if err != nil {
				panic(err)
			}
			return o.ID
		}
	}
	for _, tc := range []struct {
		name     string
		mx       func(*carriertest.MX)
		setup    func(*carrier.Engine, *carriertest.Clock) string
		domain   string
		ctx      func(context.Context) context.Context
		reason   carrier.Reason
		provider string
		override bool
		cold     bool
	}{
		{name: "delivered", reason: carrier.ReasonDelivered, provider: "mx.example.com"},
		{name: "refused", mx: replyTo("RCPT", "550 5.1.1 no such user"), reason: carrier.ReasonRefused, provider: "mx.example.com"},
		{name: "session", mx: replyTo("MAIL", "close"), reason: carrier.ReasonSession, provider: "mx.example.com"},
		{name: "unconfirmed", mx: replyTo(".", "close"), reason: carrier.ReasonUnconfirmed, provider: "mx.example.com"},
		{name: "paused by a signal", mx: throttleOnce, reason: carrier.ReasonSignalPause, provider: "mx.example.com"},
		{name: "a signal pause outlasts an override's", mx: throttleOnce, setup: pause(5 * time.Minute), reason: carrier.ReasonSignalPause, provider: "mx.example.com"},
		{name: "an override's pause outlasts a signal's", mx: throttleOnce, setup: pause(time.Hour), reason: carrier.ReasonOverridePause, provider: "mx.example.com", override: true},
		{name: "paused by an override", setup: pause(time.Hour), reason: carrier.ReasonOverridePause, provider: "mx.example.com", override: true},
		{name: "the path's rate", setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.Rate = func(netip.Addr, string) float64 { return 0.1 }
			return ""
		}, reason: carrier.ReasonRate, provider: "mx.example.com"},
		{name: "an override's rate", setup: func(e *carrier.Engine, clk *carriertest.Clock) string {
			o, err := e.Override(carrier.Override{Provider: "mx.example.com", Rate: 0.1, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)})
			if err != nil {
				panic(err)
			}
			return o.ID
		}, reason: carrier.ReasonRate, provider: "mx.example.com", override: true},
		{name: "the path's rate below an override's", setup: func(e *carrier.Engine, clk *carriertest.Clock) string {
			e.Rate = func(netip.Addr, string) float64 { return 0.1 }
			if _, err := e.Override(carrier.Override{Provider: "mx.example.com", Rate: 1, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)}); err != nil {
				panic(err)
			}
			return ""
		}, reason: carrier.ReasonRate, provider: "mx.example.com"},
		{name: "a failed session, then a mail host without an address", mx: replyTo("MAIL", "close"), setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.Resolver = carriertest.Resolver{
				MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}, {Host: "gone.example.com.", Pref: 20}}},
				IP: map[string][]netip.Addr{"mx.example.com": {local}},
			}
			return ""
		}, reason: carrier.ReasonDNS, provider: "gone.example.com,mx.example.com", cold: true},
		{name: "route", setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
				return carrier.Source{}, errors.New("no address ready")
			}
			return ""
		}, reason: carrier.ReasonRoute},
		{name: "dns", domain: "example.net", reason: carrier.ReasonDNS},
		{name: "admit", setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.Admit = func(context.Context, netip.Addr, string, carrier.Item) error { return errors.New("budget spent") }
			return ""
		}, reason: carrier.ReasonAdmit, provider: "mx.example.com"},
		{name: "timeout", setup: func(e *carrier.Engine, clk *carriertest.Clock) string {
			e.AttemptTimeout = time.Nanosecond
			e.Now = func() time.Time {
				clk.Add(time.Millisecond)
				return clk.Now()
			}
			return ""
		}, reason: carrier.ReasonTimeout, provider: "mx.example.com"},
		{name: "tls policy lookup", setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.TLSPolicy = func(context.Context, string) (*carrier.TLSPolicy, error) { return nil, errors.New("cache down") }
			return ""
		}, reason: carrier.ReasonPolicyLookup, provider: "mx.example.com"},
		{name: "tls policy", setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.TLSPolicy = func(context.Context, string) (*carrier.TLSPolicy, error) {
				return &carrier.TLSPolicy{Type: carrier.PolicySTS, ID: "p1", Enforce: true, MX: []string{"*.other.example"}}, nil
			}
			return ""
		}, reason: carrier.ReasonPolicy, provider: "mx.example.com"},
		{name: "invalid", setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.Route = func(context.Context, carrier.Item) (carrier.Source, error) {
				return carrier.Source{HELO: "o1.example.org\r\nRSET"}, nil
			}
			return ""
		}, reason: carrier.ReasonInvalid, provider: "mx.example.com", cold: true},
		{name: "destination", cold: true, setup: func(e *carrier.Engine, _ *carriertest.Clock) string {
			e.Destination = nil
			return ""
		}, reason: carrier.ReasonDestination, provider: "mx.example.com"},
		{name: "canceled on a new session", cold: true, ctx: func(ctx context.Context) context.Context {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx
		}, reason: carrier.ReasonCanceled, provider: "mx.example.com"},
		{name: "canceled on a reused session", ctx: func(ctx context.Context) context.Context {
			ctx, cancel := context.WithCancel(ctx)
			cancel()
			return ctx
		}, reason: carrier.ReasonCanceled, provider: "mx.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []func(*carriertest.MX)
			if tc.mx != nil {
				opts = append(opts, tc.mx)
			}
			mx := carriertest.NewMX(t, opts...)
			clk := newClock()
			e := engine(mx, &memQueue{})
			e.Now = clk.Now
			if !tc.cold {
				e.Deliver(t.Context(), items(1, "example.com")[0])
			}
			var id string
			if tc.setup != nil {
				id = tc.setup(e, clk)
			}
			if strings.Contains(tc.name, "rate") {
				e.Deliver(t.Context(), items(1, "example.com")[0])
			}
			ctx := t.Context()
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			domain := cmpOr(tc.domain, "example.com")
			out := e.Deliver(ctx, items(1, domain)[0])
			if tc.name == "delivered" || tc.name == "refused" {
				out = e.Deliver(ctx, items(1, domain)[0])
			}
			want := ""
			if tc.override {
				want = id
			}
			if out.Reason != tc.reason || out.Provider != tc.provider || out.Override != want {
				t.Fatalf("reason %q, provider %q, override %q (%v); want %q, %q, %q", out.Reason, out.Provider, out.Override, out.Err, tc.reason, tc.provider, want)
			}
			raw, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			var back carrier.Outcome
			if err := json.Unmarshal(raw, &back); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
			if back.Reason != out.Reason || back.Provider != out.Provider || back.Override != out.Override {
				t.Errorf("decoded %q %q %q, want %q %q %q", back.Reason, back.Provider, back.Override, out.Reason, out.Provider, out.Override)
			}
			if out.Err != nil && (back.Err == nil || back.Err.Error() != out.Err.Error() || back.Err.Temporary != out.Err.Temporary) {
				t.Errorf("decoded error %v, want %v", back.Err, out.Err)
			}
		})
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
