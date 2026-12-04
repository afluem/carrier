package carrier_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestPublicOnly(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":                  true,
		"2607:f8b0:4004:c1b::1a":   true,
		"64:ff9b::808:808":         true,
		"127.0.0.1":                false,
		"10.0.0.5":                 false,
		"172.16.0.1":               false,
		"192.168.1.1":              false,
		"169.254.169.254":          false,
		"100.64.0.1":               false,
		"0.0.0.0":                  false,
		"0.1.2.3":                  false,
		"192.0.2.25":               false,
		"198.18.0.1":               false,
		"224.0.0.1":                false,
		"240.0.0.1":                false,
		"255.255.255.255":          false,
		"::1":                      false,
		"::":                       false,
		"fe80::1":                  false,
		"fd00::1":                  false,
		"ff02::1":                  false,
		"2001:db8::1":              false,
		"3fff::1":                  false,
		"2002:c000:204::1":         false,
		"2001:0:4136:e378::1":      false,
		"::ffff:127.0.0.1":         false,
		"::ffff:169.254.169.254":   false,
		"::ffff:8.8.8.8":           true,
		"::ffff:100.64.0.1":        false,
		"192.0.0.8":                false,
		"100::1":                   false,
		"64:ff9b::a00:5":           false,
		"64:ff9b::a9fe:a9fe":       false,
		"64:ff9b:1::a00:5":         false,
		"fd00:ec2::254":            false,
		"2600:1f18:3fe:1100::1234": true,
	} {
		if got := carrier.PublicOnly(netip.MustParseAddr(addr)); got != want {
			t.Errorf("PublicOnly(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestEngineRefusesNonPublicAddresses(t *testing.T) {
	var dialed []string
	resolver := carriertest.Resolver{
		MX: map[string][]*net.MX{"example.org": {{Host: "mx.example.org.", Pref: 10}}},
		IP: map[string][]netip.Addr{"mx.example.org": {
			netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("127.0.0.1"),
		}},
	}
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("refused")
	}
	e := &carrier.Engine{Queue: &memQueue{}, Resolver: resolver, Dialer: carrier.Dialer{HELO: "o1.example.com", DialContext: dial}}
	out := e.Deliver(t.Context(), items(1, "example.org")[0])
	if out.Signal != (carrier.Signal{}) {
		t.Errorf("signal %+v, want none for an address no server answered at", out.Signal)
	}
	if len(dialed) != 0 || out.Status != carrier.StatusDeferred || out.Reason != carrier.ReasonDestination || !errors.Is(out.Err, carrier.ErrDestination) || len(out.Sessions) != 0 {
		t.Errorf("dialed %v, outcome %s %s %v, %d sessions; want no dial and a deferral for the destination", dialed, out.Status, out.Reason, out.Err, len(out.Sessions))
	}
	if p := e.Paths(); len(p) != 1 || p[0].Limit != carrier.InitialConnections || p[0].Last.Class != "" {
		t.Errorf("paths %+v, want no signal from a refused address", p)
	}

	e.Destination = func(a netip.Addr) bool { return a == netip.MustParseAddr("10.0.0.5") }
	out = e.Deliver(t.Context(), items(1, "example.org")[0])
	if len(dialed) != 1 || dialed[0] != "10.0.0.5:25" || out.Reason != carrier.ReasonSession {
		t.Errorf("dialed %v, reason %s; want only the allowed private relay dialed", dialed, out.Reason)
	}
}
