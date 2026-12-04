package carrier_test

import (
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func BenchmarkDeliverOnePath(b *testing.B) {
	mx := carriertest.NewMX(b)
	e := &carrier.Engine{
		Queue: &memQueue{},
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
		},
		Dialer:             carrier.Dialer{HELO: "o1.example.org", DialContext: mx.Dial},
		Destination:        carriertest.AnyDestination,
		MessagesPerSession: func(netip.Addr, string) int { return 1 << 30 },
	}
	defer e.Close()
	it := items(1, "example.com")[0]
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if out := e.Deliver(b.Context(), it); out.Status != carrier.StatusDelivered {
				b.Errorf("outcome %s %v", out.Status, out.Err)
				return
			}
		}
	})
}

func BenchmarkPathsWithOverrides(b *testing.B) {
	for _, n := range []int{1, 100} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			clk := newClock()
			e := &carrier.Engine{Clock: clk}
			s := carrier.Snapshot{Version: carrier.SnapshotVersion, At: clk.Now()}
			for i := range 1000 {
				s.Paths = append(s.Paths, carrier.PathState{Source: netip.MustParseAddr("192.0.2.1"), Provider: fmt.Sprintf("site%d.example.net", i), Limit: 2})
			}
			if _, err := e.Restore(s); err != nil {
				b.Fatal(err)
			}
			for i := range n {
				if _, err := e.Override(carrier.Override{Provider: fmt.Sprintf("site%d.example.net", i), Connections: 1, Actor: "bench", Reason: "bench", Until: clk.Now().Add(time.Hour)}); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				if len(e.Paths()) != 1000 {
					b.Fatal("paths lost")
				}
			}
		})
	}
}
