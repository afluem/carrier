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
)

type resolver struct {
	mx    map[string][]*net.MX
	mxErr error
	ip    map[string][]netip.Addr
	ipErr error
}

func notFound(name string) error {
	return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}

func (r resolver) LookupMX(_ context.Context, name string) ([]*net.MX, error) {
	if r.mxErr != nil {
		return nil, r.mxErr
	}
	mxs, ok := r.mx[name]
	if !ok {
		return nil, notFound(name)
	}
	out := make([]*net.MX, len(mxs))
	for i, m := range mxs {
		out[i] = &net.MX{Host: m.Host, Pref: m.Pref}
	}
	return out, nil
}

func (r resolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	if r.ipErr != nil {
		return nil, r.ipErr
	}
	var addrs []netip.Addr
	for _, a := range r.ip[host] {
		if network == "ip" || (network == "ip4") == a.Is4() {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return nil, notFound(host)
	}
	return addrs, nil
}

func TestMailHostsByPreference(t *testing.T) {
	r := resolver{mx: map[string][]*net.MX{"example.com": {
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

func TestMailHostsWithoutMX(t *testing.T) {
	r := resolver{ip: map[string][]netip.Addr{"example.net": {netip.MustParseAddr("192.0.2.1")}}}
	hosts, err := carrier.MailHosts(t.Context(), r, "example.net")
	if err != nil || !slices.Equal(hosts, []string{"example.net"}) {
		t.Errorf("MailHosts = %q, %v; want the domain itself", hosts, err)
	}
}

func TestMailHostsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		r        resolver
		code     int
		category bounce.Category
	}{
		{"null MX", resolver{mx: map[string][]*net.MX{"example.com": {{Host: ".", Pref: 0}}}}, 556, bounce.CategoryDomainUnknown},
		{"no MX and no address", resolver{}, 550, bounce.CategoryDomainUnknown},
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
		r    resolver
	}{
		{"MX", resolver{mxErr: timeout}},
		{"address", resolver{ipErr: timeout}},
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
