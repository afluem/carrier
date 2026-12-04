package carrier_test

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestScenarioThrottlePauseRampWithoutSockets(t *testing.T) {
	var throttle atomic.Bool
	throttle.Store(true)
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && throttle.CompareAndSwap(true, false) {
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	if err := mx.Close(); err != nil {
		t.Fatal(err)
	}
	clk := newClock()
	var rec carriertest.Recorder
	e := &carrier.Engine{
		Queue: &memQueue{},
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
		},
		Dialer:       carrier.Dialer{HELO: "o1.example.org", DialContext: mx.Dial},
		Destination:  carriertest.AnyDestination,
		Clock:        clk,
		OnTransition: rec.Add,
	}
	defer e.Close()
	deliver := func() carrier.Outcome { return e.Deliver(t.Context(), items(1, "example.com")[0]) }

	if out := deliver(); out.Status != carrier.StatusDeferred || !out.NotBefore.Equal(clk.Now().Add(10*time.Minute)) {
		t.Fatalf("outcome %+v, want the throttle deferred until the end of its pause", out)
	}
	if out := deliver(); out.Reason != carrier.ReasonSignalPause {
		t.Fatalf("outcome %+v, want the path paused", out)
	}
	clk.Add(10 * time.Minute)
	for range 20 {
		if out := deliver(); out.Status != carrier.StatusDelivered {
			t.Fatalf("outcome %+v, want delivered after the pause", out)
		}
	}
	var got []string
	for _, x := range rec.All() {
		got = append(got, fmt.Sprintf("%s %s->%s %d->%d", x.Cause, x.From, x.To, x.OldLimit, x.NewLimit))
	}
	want := []string{
		"signal normal->paused 5->1",
		"pause-ended paused->ramping 1->1",
		"ramp ramping->ramping 1->2",
		"ramp ramping->ramping 2->3",
		"ramp ramping->ramping 3->4",
		"ramp ramping->normal 4->5",
	}
	if !slices.Equal(got, want) {
		t.Errorf("transitions\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if p := path(t, e); p.Limit != carrier.DefaultConnections || p.State != carrier.StateNormal {
		t.Errorf("path %+v, want back at the ceiling", p)
	}
	if n := mx.Connections(); n == 0 || len(mx.Messages()) != 20 {
		t.Errorf("connections %d, messages %d; want 20 messages served in memory", n, len(mx.Messages()))
	}
}
