package carrier_test

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestTLSPolicyMatches(t *testing.T) {
	p := &carrier.TLSPolicy{MX: []string{"mx1.example.com", "*.mail.example.net."}}
	for host, want := range map[string]bool{
		"MX1.example.com.":         true,
		"a.mail.example.net":       true,
		"mail.example.net":         false,
		"a.b.mail.example.net":     false,
		".mail.example.net":        false,
		"mx2.example.com":          false,
		"evilmx1.example.com":      false,
		"a.mail.example.net.other": false,
		"m\u212Ax1.example.com":    false,
		"a.mail.e\u212Aample.net":  false,
	} {
		if got := p.Matches(host); got != want {
			t.Errorf("Matches(%q) = %v, want %v", host, got, want)
		}
	}
	if w := (&carrier.TLSPolicy{MX: []string{"*.exa*mple.com"}}); w.Matches("x.exa*mple.com") {
		t.Error("a pattern with a second * matched; want no match")
	}
	k := &carrier.TLSPolicy{MX: []string{"key.example.org", "*.mx.example.org"}}
	for _, host := range []string{"\u212Aey.example.org", "a.mx.e\u212Aample.org"} {
		if k.Matches(host) {
			t.Errorf("Matches(%q) under %q, want no match: a Kelvin sign is not a K in a host name", host, k.MX)
		}
	}
	if (&carrier.TLSPolicy{MX: []string{"\u212Aey.example.org"}}).Matches("key.example.org") {
		t.Error("an ASCII host matches a pattern that only folds to it under Unicode")
	}
	bad := &carrier.TLSPolicy{MX: []string{"*.", "*", "."}}
	for _, host := range []string{"*", "*.", ".", "a.", "a.."} {
		if bad.Matches(host) {
			t.Errorf("Matches(%q) under the patterns %q, want no match", host, bad.MX)
		}
	}
}

func policyFor(p *carrier.TLSPolicy) func(context.Context, string) (*carrier.TLSPolicy, error) {
	return func(context.Context, string) (*carrier.TLSPolicy, error) { return p, nil }
}

func TestTLSResults(t *testing.T) {
	testing_ := &carrier.TLSPolicy{Type: carrier.PolicySTS, ID: "20261202", MX: []string{"mx.example.com"}}
	enforce := &carrier.TLSPolicy{Type: carrier.PolicySTS, ID: "20261202", Enforce: true, MX: []string{"*.example.com"}}
	otherMX := &carrier.TLSPolicy{Type: carrier.PolicySTS, ID: "20261202", MX: []string{"mx.example.org"}}
	valid := func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
		cfg, roots := certificate(t, "mx.example.com")
		return func(m *carriertest.MX) { m.TLS = cfg }, roots
	}
	for _, tc := range []struct {
		name    string
		server  func(t *testing.T) (func(*carriertest.MX), *x509.CertPool)
		policy  *carrier.TLSPolicy
		status  carrier.Status
		results []carrier.TLSResult
	}{
		{"no starttls", func(*testing.T) (func(*carriertest.MX), *x509.CertPool) {
			return func(*carriertest.MX) {}, x509.NewCertPool()
		}, nil, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSStartTLSNotSupported}},
		{"verified", valid, nil, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSSuccess}},
		{"verified under testing", valid, testing_, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSSuccess}},
		{"untrusted without a policy", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, _ := certificate(t, "mx.example.com")
			return func(m *carriertest.MX) { m.TLS = cfg }, x509.NewCertPool()
		}, nil, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSSuccess}},
		{"untrusted under testing", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, _ := certificate(t, "mx.example.com")
			return func(m *carriertest.MX) { m.TLS = cfg }, x509.NewCertPool()
		}, testing_, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSCertificateNotTrusted}},
		{"another host under testing", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, roots := certificate(t, "other.example.net")
			return func(m *carriertest.MX) { m.TLS = cfg }, roots
		}, testing_, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSCertificateHostMismatch}},
		{"expired under testing", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, roots := carriertest.Certificate(t, "mx.example.com", func(l *carriertest.Leaf) { l.NotAfter = time.Now().Add(-time.Hour) })
			return func(m *carriertest.MX) { m.TLS = cfg }, roots
		}, testing_, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSCertificateExpired}},
		{"host outside the testing policy", valid, otherMX, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSValidationFailure}},
		{"untrusted under enforce", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, _ := certificate(t, "mx.example.com")
			return func(m *carriertest.MX) { m.TLS = cfg }, x509.NewCertPool()
		}, enforce, carrier.StatusDeferred, []carrier.TLSResult{carrier.TLSCertificateNotTrusted}},
		{"no starttls under enforce", func(*testing.T) (func(*carriertest.MX), *x509.CertPool) {
			return func(*carriertest.MX) {}, x509.NewCertPool()
		}, enforce, carrier.StatusDeferred, []carrier.TLSResult{carrier.TLSStartTLSNotSupported}},
		{"verified under enforce", valid, enforce, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSSuccess}},
		{"broken handshake falls back", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, roots := certificate(t, "mx.example.com")
			return func(m *carriertest.MX) { m.TLS, m.BreakTLS = cfg, true }, roots
		}, nil, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSValidationFailure, carrier.TLSUnreported}},
		{"broken handshake under testing", func(t *testing.T) (func(*carriertest.MX), *x509.CertPool) {
			cfg, roots := certificate(t, "mx.example.com")
			return func(m *carriertest.MX) { m.TLS, m.BreakTLS = cfg, true }, roots
		}, testing_, carrier.StatusDelivered, []carrier.TLSResult{carrier.TLSValidationFailure, carrier.TLSUnreported}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opt, roots := tc.server(t)
			mx := carriertest.NewMX(t, opt)
			e := engine(mx, &memQueue{})
			e.Dialer.RootCAs = roots
			e.TLSPolicy = policyFor(tc.policy)
			out := e.Deliver(t.Context(), items(1, "example.com")[0])
			if out.Status != tc.status || len(out.Sessions) != len(tc.results) {
				t.Fatalf("outcome %+v, want %s over %d sessions", out, tc.status, len(tc.results))
			}
			for i, want := range tc.results {
				if l := out.Sessions[i]; l.TLSResult != want || l.Policy != tc.policy {
					t.Errorf("session %d: result %q, policy %+v; want %q under %+v", i, l.TLSResult, l.Policy, want, tc.policy)
				}
			}
		})
	}
}

func TestEnforcedPolicyLimitsHosts(t *testing.T) {
	cfg, roots := certificate(t, "mx.example.com")
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
	e := engine(mx, &memQueue{})
	e.Dialer.RootCAs = roots
	e.Dialer.DialTimeout = 200 * time.Millisecond
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "rogue.example.net.", Pref: 5}, {Host: "mx.example.com.", Pref: 10}}},
		IP: map[string][]netip.Addr{"rogue.example.net": {dead}, "mx.example.com": {local}},
	}
	e.TLSPolicy = policyFor(&carrier.TLSPolicy{Type: carrier.PolicySTS, Enforce: true, MX: []string{"mx.example.com"}})
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDelivered || len(out.Sessions) != 1 || out.Sessions[0].Host != "mx.example.com" {
		t.Errorf("outcome %+v, want delivery to the policy's host only", out)
	}
	e.TLSPolicy = policyFor(&carrier.TLSPolicy{Type: carrier.PolicySTS, Enforce: true, MX: []string{"mx.example.org"}})
	out = e.Deliver(t.Context(), items(1, "example.com")[0])
	if !errors.Is(out.Err, carrier.ErrPolicyHosts) || out.Status != carrier.StatusDeferred || len(out.Sessions) != 0 {
		t.Errorf("outcome %+v, want ErrPolicyHosts without a session", out)
	}
	e.TLSPolicy = policyFor(&carrier.TLSPolicy{Type: carrier.PolicySTS, MX: []string{"mx.example.org"}})
	if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
		t.Errorf("outcome %+v, want a testing policy to limit nothing", out)
	}
}

func TestPolicyLookupFails(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	cache := errors.New("policy cache unavailable")
	e.TLSPolicy = func(context.Context, string) (*carrier.TLSPolicy, error) { return nil, cache }
	out := e.Deliver(t.Context(), items(1, "example.com")[0])
	if out.Status != carrier.StatusDeferred || !errors.Is(out.Err, cache) || mx.Connections() != 0 || out.Signal.Class != carrier.ClassNone {
		t.Errorf("outcome %+v, want deferred without a session or signal", out)
	}
}

func TestEnforcedPolicyNeedsAVerifiedSession(t *testing.T) {
	cfg, _ := certificate(t, "mx.example.com")
	mx := carriertest.NewMX(t, func(m *carriertest.MX) { m.TLS = cfg })
	e := engine(mx, &memQueue{})
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}, "example.net": {{Host: "mx.example.com.", Pref: 10}}},
		IP: map[string][]netip.Addr{"mx.example.com": {local}},
	}
	e.TLSPolicy = func(_ context.Context, domain string) (*carrier.TLSPolicy, error) {
		if domain == "example.net" {
			return &carrier.TLSPolicy{Type: carrier.PolicySTS, Enforce: true, MX: []string{"mx.example.com"}}, nil
		}
		return nil, nil
	}
	first := e.Deliver(t.Context(), items(1, "example.com")[0])
	second := e.Deliver(t.Context(), items(1, "example.com")[0])
	if first.Status != carrier.StatusDelivered || !second.Sessions[0].Reused || second.Sessions[0].TLSResult != carrier.TLSUnreported {
		t.Fatalf("second outcome %+v, want a reused session left out of TLS reports", second)
	}
	out := e.Deliver(t.Context(), items(1, "example.net")[0])
	if out.Status != carrier.StatusDeferred || out.Sessions[0].Reused || mx.Connections() != 2 {
		t.Errorf("outcome %+v with %d connections, want a new, failed session instead of the unverified one", out, mx.Connections())
	}
}
