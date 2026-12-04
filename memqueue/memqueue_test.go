package memqueue

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
	"github.com/afluem/carrier/queuetest"
)

func TestContract(t *testing.T) {
	queuetest.Run(t, func(*testing.T) queuetest.Harness {
		q := &Queue{PerDomain: -1}
		expire := func(_ context.Context, id string) error {
			q.mu.Lock()
			defer q.mu.Unlock()
			e, ok := q.items[id]
			if !ok {
				return fmt.Errorf("no item %s", id)
			}
			e.until = time.Time{}
			return nil
		}
		return queuetest.Harness{Queue: q, Add: q.Add, Expire: expire}
	})
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func item(domain string) carrier.Item {
	return carrier.Item{Domain: domain, Message: carrier.Message{From: "a@example.org", To: []string{"b@" + domain}, Raw: []byte("Subject: x\r\n\r\nx\r\n")}}
}

func claim(t *testing.T, q *Queue, n int) []carrier.Item {
	t.Helper()
	got, err := q.Claim(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAClaimNotRecordedComesBackAfterTheLease(t *testing.T) {
	clk := &clock{time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	q := &Queue{Now: clk.now}
	add(t, q, item("example.com"))
	first := claim(t, q, 10)
	clk.t = clk.t.Add(DefaultLease - time.Second)
	if got := claim(t, q, 10); len(got) != 0 {
		t.Fatalf("claimed %d within the lease, want none", len(got))
	}
	clk.t = clk.t.Add(time.Second)
	again := claim(t, q, 10)
	if len(again) != 1 || again[0].Claim == first[0].Claim {
		t.Fatalf("claimed %+v after the lease, want the item under a new claim", again)
	}
}

func TestADeferralWithoutNotBeforeBacksOff(t *testing.T) {
	clk := &clock{time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	q := &Queue{Now: clk.now}
	add(t, q, item("example.com"))
	for _, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		it := claim(t, q, 1)
		if len(it) != 1 {
			t.Fatalf("nothing due before a deferral of %s", wait)
		}
		if err := q.Record(t.Context(), it[0], carrier.Outcome{Status: carrier.StatusDeferred}); err != nil {
			t.Fatal(err)
		}
		clk.t = clk.t.Add(wait - time.Second)
		if got := claim(t, q, 1); len(got) != 0 {
			t.Fatalf("claimed before the backoff of %s", wait)
		}
		clk.t = clk.t.Add(time.Second)
	}
	if b := q.backoff(20); b != time.Hour {
		t.Errorf("backoff after 20 deferrals = %s, want the cap of one hour", b)
	}
}

func TestClaimCapsADomainInFlight(t *testing.T) {
	q := &Queue{PerDomain: 2}
	for range 5 {
		add(t, q, item("example.com"))
	}
	add(t, q, item("example.net"))
	got := claim(t, q, 10)
	per := map[string]int{}
	for _, it := range got {
		per[it.Domain]++
	}
	if per["example.com"] != 2 || per["example.net"] != 1 {
		t.Fatalf("claimed %v, want 2 of example.com and the example.net item behind them", per)
	}
	if more := claim(t, q, 10); len(more) != 0 {
		t.Fatalf("claimed %d more with example.com at its cap", len(more))
	}
	if err := q.Record(t.Context(), got[0], carrier.Outcome{Status: carrier.StatusDelivered}); err != nil {
		t.Fatal(err)
	}
	if more := claim(t, q, 10); len(more) != 1 || more[0].Domain != "example.com" {
		t.Fatalf("claimed %+v after one delivery, want one more of example.com", more)
	}
	if (&Queue{}).perDomain() != DefaultPerDomain || (&Queue{PerDomain: -1}).perDomain() > 0 {
		t.Error("PerDomain defaults")
	}
}

func TestRecordReportsAndForgetsTheItem(t *testing.T) {
	var seen []carrier.Status
	q := &Queue{OnRecord: func(_ context.Context, _ carrier.Item, out carrier.Outcome) { seen = append(seen, out.Status) }}
	add(t, q, item("example.com"))
	it := claim(t, q, 1)[0]
	if err := q.Record(t.Context(), it, carrier.Outcome{Status: carrier.StatusBounced}); err != nil {
		t.Fatal(err)
	}
	if err := q.Record(t.Context(), it, carrier.Outcome{Status: carrier.StatusBounced}); err != nil {
		t.Fatal(err)
	}
	if q.Len() != 0 || len(seen) != 1 || seen[0] != carrier.StatusBounced {
		t.Errorf("Len %d, OnRecord saw %v; want the bounced item gone and reported once", q.Len(), seen)
	}
}

func TestAnEngineRunsOnTheQueue(t *testing.T) {
	mx := carriertest.NewMX(t)
	var delivered atomic.Int32
	q := &Queue{OnRecord: func(_ context.Context, _ carrier.Item, out carrier.Outcome) {
		if out.Status == carrier.StatusDelivered {
			delivered.Add(1)
		}
	}}
	for range 3 {
		add(t, q, item("example.com"))
	}
	e := &carrier.Engine{
		Queue: q,
		Resolver: carriertest.Resolver{
			MX: map[string][]*net.MX{"example.com": {{Host: "mx.example.com.", Pref: 10}}},
			IP: map[string][]netip.Addr{"mx.example.com": {netip.MustParseAddr("192.0.2.25")}},
		},
		Dialer:      carrier.Dialer{HELO: "o1.example.org", DialContext: mx.Dial},
		Destination: carriertest.AnyDestination,
	}
	defer e.Close()
	if n, err := e.Once(t.Context()); n != 3 || err != nil {
		t.Fatalf("Once = %d, %v; want 3", n, err)
	}
	if delivered.Load() != 3 || q.Len() != 0 || len(mx.Messages()) != 3 {
		t.Errorf("delivered %d, %d left, the MX took %d; want all 3 delivered and gone", delivered.Load(), q.Len(), len(mx.Messages()))
	}
}

func TestClaimHandsOutTheOldestDueFirst(t *testing.T) {
	clk := &clock{time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	q := &Queue{Now: clk.now}
	a := add(t, q, item("example.com"))
	clk.t = clk.t.Add(time.Second)
	b := add(t, q, item("example.net"))
	first := claim(t, q, 1)
	if len(first) != 1 || first[0].ID != a.ID {
		t.Fatalf("claimed %+v, want the first added", first)
	}
	if err := q.Record(t.Context(), first[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.t.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(time.Minute)
	if got := claim(t, q, 1); len(got) != 1 || got[0].ID != b.ID {
		t.Errorf("claimed %+v, want the item due longest, not the first added", got)
	}
}

func TestClaimOfNoItemsTakesNone(t *testing.T) {
	q := &Queue{}
	add(t, q, item("example.com"))
	for _, max := range []int{0, -1} {
		if got, err := q.Claim(context.Background(), max); err != nil || len(got) != 0 {
			t.Errorf("Claim(%d) = %d items, %v; want none", max, len(got), err)
		}
	}
}

func add(t *testing.T, q *Queue, it carrier.Item) carrier.Item {
	t.Helper()
	it, err := q.Add(t.Context(), it)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func TestAddRefusesAnItemThatFailsCheck(t *testing.T) {
	var q Queue
	for _, it := range []carrier.Item{
		{Message: carrier.Message{To: []string{"b@example.com"}}},
		{Domain: "example.com"},
		{Domain: "example.com", Message: carrier.Message{To: []string{"b@example.net"}}},
	} {
		if got, err := q.Add(context.Background(), it); !errors.Is(err, carrier.ErrItem) || got.ID != "" {
			t.Errorf("Add(%+v) = %+v, %v; want ErrItem", it, got, err)
		}
	}
	if q.Len() != 0 {
		t.Errorf("Len = %d, want 0", q.Len())
	}
}
