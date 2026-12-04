package carrier_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/afluem/bounce"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestMailHostsByPreference(t *testing.T) {
	r := carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {
		{Host: "c.mx.example.com.", Pref: 20},
		{Host: "a.mx.example.com.", Pref: 10},
		{Host: "b.mx.example.com.", Pref: 10},
	}}}
	seen := map[string]bool{}
	for range 50 {
		hosts, err := carrier.MailHosts(t.Context(), r, "example.com")
		if err != nil {
			t.Fatal(err)
		}
		if len(hosts) != 3 || hosts[2] != "c.mx.example.com" {
			t.Fatalf("hosts %q, want the preference 10 hosts first and c last", hosts)
		}
		seen[hosts[0]] = true
	}
	if !seen["a.mx.example.com"] || !seen["b.mx.example.com"] {
		t.Errorf("first hosts over 50 lookups %v, want both hosts of preference 10", seen)
	}
}

func TestMailHostsSkipsInvalidNames(t *testing.T) {
	r := carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {
		{Host: "..", Pref: 10}, {Host: ".mx.example.com", Pref: 10}, {Host: ".", Pref: 10}, {Host: "mx.example.com.", Pref: 20},
	}}}
	hosts, err := carrier.MailHosts(t.Context(), r, "example.com")
	if err != nil || len(hosts) != 1 || hosts[0] != "mx.example.com" {
		t.Errorf("hosts %q, %v; want only the valid name", hosts, err)
	}
}

type partialResolver struct{ carriertest.Resolver }

func (r partialResolver) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	mxs, _ := r.Resolver.LookupMX(ctx, name)
	return mxs, &net.DNSError{Err: "DNS response contained records which contain invalid names", Name: name}
}

func TestMailHostsKeepsTheRecordsReturnedWithAnError(t *testing.T) {
	r := partialResolver{carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}}}}
	hosts, err := carrier.MailHosts(t.Context(), r, "example.com")
	if err != nil || !slices.Equal(hosts, []string{"mx.example.com"}) {
		t.Errorf("MailHosts = %q, %v; want the valid record the resolver returned with its error", hosts, err)
	}
}

func TestMailHostsWithoutMX(t *testing.T) {
	r := carriertest.Resolver{IP: map[string][]netip.Addr{"example.net": {netip.MustParseAddr("192.0.2.1")}}}
	hosts, err := carrier.MailHosts(t.Context(), r, "example.net")
	if err != nil || !slices.Equal(hosts, []string{"example.net"}) {
		t.Errorf("MailHosts = %q, %v; want the domain itself", hosts, err)
	}
}

func TestMailHostsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		r        carriertest.Resolver
		code     int
		category bounce.Category
	}{
		{"null MX", carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {{Host: ".", Pref: 0}}}}, 556, bounce.CategoryDomainUnknown},
		{"null MX twice", carriertest.Resolver{MX: map[string][]*net.MX{"example.com": {{Host: ".", Pref: 0}, {Host: ".", Pref: 10}}}}, 556, bounce.CategoryDomainUnknown},
		{"no MX and no address", carriertest.Resolver{}, 550, bounce.CategoryDomainUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := carrier.MailHosts(t.Context(), tc.r, "example.com")
			e := asError(t, err)
			if e.Temporary || e.Reply.Code != tc.code || e.Result.Category != tc.category || e.Stage != bounce.StageRCPT {
				t.Errorf("error %+v, want a permanent %d %s", e, tc.code, tc.category)
			}
		})
	}
}

func TestMailHostsLookupFails(t *testing.T) {
	timeout := &net.DNSError{Err: "i/o timeout", Name: "example.com", IsTimeout: true}
	for _, tc := range []struct {
		name string
		r    carriertest.Resolver
	}{
		{"MX", carriertest.Resolver{MXErr: timeout}},
		{"address", carriertest.Resolver{IPErr: timeout}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := carrier.MailHosts(t.Context(), tc.r, "example.com")
			e := asError(t, err)
			var dnsErr *net.DNSError
			if !e.Temporary || e.Reply.Code != 0 || !errors.As(err, &dnsErr) {
				t.Errorf("error %+v, want a temporary failure wrapping the DNS error", e)
			}
		})
	}
}
