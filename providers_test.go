package carrier_test

import (
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestProviderOf(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hosts []string
		want  string
	}{
		{"gmail", []string{"gmail-smtp-in.l.google.com.", "alt1.gmail-smtp-in.l.google.com."}, "google"},
		{"google workspace on smtp.goog", []string{"smtp.google.com.", "mx1.smtp.goog.", "mx2.smtp.goog."}, "google"},
		{"aol on yahoo", []string{"mx-aol.mail.gm0.yahoodns.net."}, "yahoo"},
		{"outlook.com", []string{"outlook-com.olc.protection.outlook.com."}, "outlook"},
		{"microsoft 365 tenant", []string{"example-com.mail.protection.outlook.com."}, "microsoft365"},
		{"comcast", []string{"mx1.mxge.comcast.net.", "mx1a1.comcast.net."}, "comcast"},
		{"web.de", []string{"MX-HA02.WEB.DE"}, "gmx"},
		{"one host elsewhere", []string{"aspmx.l.google.com.", "mx.example.com."}, ""},
		{"suffix inside a name", []string{"mail.notgoogle.com."}, ""},
		{"no hosts", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := carrier.ProviderOf(carrier.DefaultProviders(), tc.hosts)
			if p.Name != tc.want || ok != (tc.want != "") {
				t.Errorf("ProviderOf(%q) = %q, %v; want %q", tc.hosts, p.Name, ok, tc.want)
			}
		})
	}
	for _, p := range carrier.DefaultProviders() {
		if p.Reference == "" || p.Connections == 0 || p.MessagesPerSession == 0 {
			t.Errorf("provider %+v lacks a source or a ceiling", p)
		}
	}
}

func TestSite(t *testing.T) {
	if got := carrier.Site([]string{"MX2.example.com.", "mx1.example.com", "mx2.example.com"}); got != "mx1.example.com,mx2.example.com" {
		t.Errorf("Site = %q", got)
	}
}

func providerEngine(mx *carriertest.MX) *carrier.Engine {
	e := engine(mx, &memQueue{})
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{
			"example.com": {{Host: "in1.tiny.example.", Pref: 10}},
			"example.net": {{Host: "in2.tiny.example.", Pref: 10}},
		},
		IP: map[string][]netip.Addr{"in1.tiny.example": {local}, "in2.tiny.example": {local}},
	}
	e.Providers = []carrier.Provider{{Name: "tiny", MXSuffixes: []string{".tiny.example"}, Connections: 2, MessagesPerSession: 2, Reference: "proposal"}}
	return e
}

func TestProviderCeilings(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := providerEngine(mx)
	for _, domain := range []string{"example.com", "example.net", "example.com", "example.com"} {
		if out := e.Deliver(t.Context(), items(1, domain)[0]); out.Status != carrier.StatusDelivered {
			t.Fatalf("%s: %+v", domain, out)
		}
	}
	p := path(t, e)
	if p.Provider != "tiny" || p.Ceiling != 2 || p.Limit != 2 {
		t.Errorf("path %+v, want one path to tiny with its ceiling of 2", p)
	}
	if mx.Connections() != 3 {
		t.Errorf("connections %d, want 3: two hosts, then a new session after 2 messages to in1", mx.Connections())
	}
}

func TestProviderRateAndOverrides(t *testing.T) {
	mx := carriertest.NewMX(t)
	clk := newClock()
	e := providerEngine(mx)
	e.Now = clk.Now
	e.Providers[0].Rate = 0.1
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if out := e.Deliver(t.Context(), items(1, "example.net")[0]); !errors.Is(out.Err, carrier.ErrRateLimited) {
		t.Errorf("outcome %+v, want the provider's rate shared by both domains", out)
	}
	e.Rate = func(netip.Addr, string) float64 { return 0 }
	if p := path(t, e); !near(p.RateCeiling, 0.1) {
		t.Errorf("path %+v, want the table's rate when Rate returns 0", p)
	}
	e.Connections = func(netip.Addr, string) int { return 7 }
	e.Rate = func(netip.Addr, string) float64 { return 3 }
	if p := path(t, e); p.Ceiling != 7 || !near(p.RateCeiling, 3) {
		t.Errorf("path %+v, want the Engine's functions over the table", p)
	}
}

func TestProviderFunc(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := providerEngine(mx)
	e.Provider = func(domain string, _ []string) string {
		if domain == "example.net" {
			return "custom"
		}
		return ""
	}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Deliver(t.Context(), items(1, "example.net")[0])
	paths := e.Paths()
	if len(paths) != 2 || paths[0].Provider != "custom" || paths[1].Provider != "tiny" || paths[0].Ceiling != carrier.DefaultConnections {
		t.Errorf("paths %+v, want custom with the default ceiling and tiny from the table", paths)
	}
}

func TestNoProviders(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := providerEngine(mx)
	e.Providers = []carrier.Provider{}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	e.Deliver(t.Context(), items(1, "example.net")[0])
	paths := e.Paths()
	if len(paths) != 2 || paths[0].Provider != "in1.tiny.example" || paths[1].Provider != "in2.tiny.example" {
		t.Errorf("paths %+v, want one site per MX set", paths)
	}
}

func TestDefaultProvidersApply(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Resolver = carriertest.Resolver{
		MX: map[string][]*net.MX{"example.com": {{Host: "gmail-smtp-in.l.google.com.", Pref: 5}}},
		IP: map[string][]netip.Addr{"gmail-smtp-in.l.google.com": {local}},
	}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if p := path(t, e); p.Provider != "google" || p.Ceiling != 5 {
		t.Errorf("path %+v, want google from DefaultProviders", p)
	}
}

func TestDefaultProvidersIsACopy(t *testing.T) {
	ps := carrier.DefaultProviders()
	ps[0].Connections = 0
	ps[0].MXSuffixes[0] = ".changed.example"
	again := carrier.DefaultProviders()
	if again[0].Connections == 0 || again[0].MXSuffixes[0] == ".changed.example" {
		t.Errorf("DefaultProviders()[0] = %+v after changing an earlier result", again[0])
	}
}

func TestEngineMessagesPerSessionOverridesTheProvider(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := providerEngine(mx)
	e.MessagesPerSession = func(_ netip.Addr, provider string) int {
		if provider == "tiny" {
			return 4
		}
		return 0
	}
	for range 4 {
		if out := e.Deliver(t.Context(), items(1, "example.com")[0]); out.Status != carrier.StatusDelivered {
			t.Fatalf("%+v", out)
		}
	}
	if mx.Connections() != 1 {
		t.Errorf("connections %d, want 1: 4 messages at the Engine's 4 per session, over the provider's 2", mx.Connections())
	}
}
