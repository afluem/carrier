// Package queuetest checks that a carrier.Queue keeps the contract the
// Engine relies on. A Queue implementation runs it from its own tests:
//
//	func TestQueue(t *testing.T) {
//		queuetest.Run(t, func(t *testing.T) queuetest.Harness {
//			q := newQueue(t)
//			return queuetest.Harness{Queue: q, Add: q.Add}
//		})
//	}
package queuetest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/afluem/carrier"
)

// Harness is one empty Queue under test and the way to fill it. Run adds
// each item for a domain of its own, so a cap on the items of one domain
// in flight does not hold any back.
type Harness struct {
	Queue carrier.Queue
	// Add stores item, due now, and returns it with the ID the queue gave
	// it, as the Add method of memqueue, spoolqueue and sqlqueue does.
	Add func(ctx context.Context, item carrier.Item) (carrier.Item, error)
	// Expire ends the lease of a claimed item now, as its timeout would,
	// so it can be claimed again. Nil skips the subtests that need it:
	// a late delivery, and a stale claim's deferral, which also needs
	// Item.Claim.
	Expire func(ctx context.Context, id string) error
}

// Run checks the contract on a new Harness from open for each subtest:
// Claim hands out at most max due items and never one item to two
// claimers; an item comes back as it was added; a delivered or bounced
// item is never claimed again; a deferred item is claimed again from its
// Outcome.NotBefore, not before; a delivered outcome recorded twice is
// accepted both times and the item stays ended; and, with Expire, a delivered outcome recorded after the
// lease ran out ends the item, past a deferred one from the later claim,
// and a deferral from the earlier claim changes nothing while the later
// one holds the item.
func Run(t *testing.T, open func(t *testing.T) Harness) {
	t.Run("empty", func(t *testing.T) {
		h := open(t)
		if got := claim(t, h, 10); len(got) != 0 {
			t.Errorf("Claim on an empty queue = %d items", len(got))
		}
	})
	t.Run("at most max", func(t *testing.T) {
		h := open(t)
		add(t, h, 3)
		if got := claim(t, h, 2); len(got) != 2 {
			t.Fatalf("Claim(2) of 3 = %d items", len(got))
		}
		if got := claim(t, h, 2); len(got) != 1 {
			t.Fatalf("second Claim(2) = %d items, want the one left", len(got))
		}
		if got := claim(t, h, 2); len(got) != 0 {
			t.Errorf("third Claim(2) = %d items, want none while the others are claimed", len(got))
		}
	})
	t.Run("round trip", func(t *testing.T) {
		h := open(t)
		want := add(t, h, 1)[0]
		got := claim(t, h, 1)
		if len(got) != 1 || got[0].ID != want.ID || got[0].Domain != want.Domain || got[0].Message.From != want.Message.From ||
			!slices.Equal(got[0].Message.To, want.Message.To) || string(got[0].Message.Raw) != string(want.Message.Raw) {
			t.Errorf("Claim = %+v, want %+v", got, want)
		}
	})
	t.Run("claimed once", func(t *testing.T) {
		h := open(t)
		add(t, h, 40)
		var mu sync.Mutex
		seen := map[string]int{}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for {
					got, err := h.Queue.Claim(t.Context(), 3)
					if err != nil {
						t.Error(err)
						return
					}
					if len(got) == 0 {
						return
					}
					mu.Lock()
					for _, it := range got {
						seen[it.ID]++
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		for id, n := range seen {
			if n != 1 {
				t.Errorf("item %s claimed %d times", id, n)
			}
		}
		if len(seen) != 40 {
			t.Errorf("claimed %d distinct items, want 40", len(seen))
		}
	})
	for _, status := range []carrier.Status{carrier.StatusDelivered, carrier.StatusBounced} {
		t.Run(string(status)+" ends", func(t *testing.T) {
			h := open(t)
			add(t, h, 1)
			it := claim(t, h, 1)[0]
			record(t, h, it, carrier.Outcome{Status: status, NotBefore: time.Now().Add(-time.Minute)})
			if got := claim(t, h, 1); len(got) != 0 {
				t.Errorf("Claim after %s = %+v", status, got)
			}
		})
	}
	t.Run("recorded twice", func(t *testing.T) {
		h := open(t)
		add(t, h, 1)
		it := claim(t, h, 1)[0]
		out := carrier.Outcome{Status: carrier.StatusDelivered}
		record(t, h, it, out)
		record(t, h, it, out)
		if got := claim(t, h, 1); len(got) != 0 {
			t.Errorf("Claim after a delivery recorded twice = %+v", got)
		}
	})
	t.Run("delivered after the lease", func(t *testing.T) {
		h := open(t)
		if h.Expire == nil {
			t.Skip("Harness.Expire is nil")
		}
		add(t, h, 1)
		it := claim(t, h, 1)[0]
		if err := h.Expire(t.Context(), it.ID); err != nil {
			t.Fatal(err)
		}
		again := claim(t, h, 1)
		if len(again) != 1 || again[0].ID != it.ID {
			t.Fatalf("Claim after Expire = %+v, want %s again", again, it.ID)
		}
		record(t, h, it, carrier.Outcome{Status: carrier.StatusDelivered})
		record(t, h, again[0], deferred(time.Now().Add(-time.Minute)))
		if got := claim(t, h, 1); len(got) != 0 {
			t.Errorf("Claim after a late delivery and a deferral = %+v, want the delivery to end the item", got)
		}
	})
	t.Run("a stale claim's deferral", func(t *testing.T) {
		h := open(t)
		if h.Expire == nil {
			t.Skip("Harness.Expire is nil")
		}
		add(t, h, 1)
		stale := claim(t, h, 1)[0]
		if err := h.Expire(t.Context(), stale.ID); err != nil {
			t.Fatal(err)
		}
		current := claim(t, h, 1)
		if len(current) != 1 || current[0].Claim == "" || current[0].Claim == stale.Claim {
			t.Fatalf("Claim after Expire = %+v, want the item again under a new Item.Claim (was %q)", current, stale.Claim)
		}
		record(t, h, stale, deferred(time.Now().Add(-time.Minute)))
		if got := claim(t, h, 1); len(got) != 0 {
			t.Fatalf("Claim after the stale claim's deferral = %+v, want the item kept by the current claim", got)
		}
		record(t, h, current[0], deferred(time.Now().Add(-time.Minute)))
		if got := claim(t, h, 1); len(got) != 1 || got[0].ID != stale.ID {
			t.Errorf("Claim after the current claim's deferral = %+v, want %s again", got, stale.ID)
		}
	})
	t.Run("deferred waits for NotBefore", func(t *testing.T) {
		h := open(t)
		add(t, h, 1)
		it := claim(t, h, 1)[0]
		record(t, h, it, deferred(time.Now().Add(time.Hour)))
		if got := claim(t, h, 1); len(got) != 0 {
			t.Errorf("Claim before NotBefore = %+v", got)
		}
	})
	t.Run("deferred due again", func(t *testing.T) {
		h := open(t)
		add(t, h, 1)
		it := claim(t, h, 1)[0]
		record(t, h, it, deferred(time.Now().Add(-time.Minute)))
		if got := claim(t, h, 1); len(got) != 1 || got[0].ID != it.ID {
			t.Errorf("Claim after NotBefore = %+v, want %s again", got, it.ID)
		}
	})
}

func deferred(at time.Time) carrier.Outcome {
	return carrier.Outcome{
		Status:    carrier.StatusDeferred,
		Err:       &carrier.Error{Temporary: true, Err: carrier.ErrPaused},
		NotBefore: at,
	}
}

func add(t *testing.T, h Harness, n int) []carrier.Item {
	t.Helper()
	items := make([]carrier.Item, n)
	for i := range items {
		domain := fmt.Sprintf("d%d.example.com", i)
		it := carrier.Item{Domain: domain, Message: carrier.Message{
			From: "sender@example.org",
			To:   []string{"user@" + domain},
			Raw:  fmt.Appendf(nil, "Subject: %d\r\n\r\nbody\r\n", i),
		}}
		added, err := h.Add(t.Context(), it)
		if err != nil {
			t.Fatal(err)
		}
		it.ID = added.ID
		items[i] = it
	}
	return items
}

func claim(t *testing.T, h Harness, n int) []carrier.Item {
	t.Helper()
	got, err := h.Queue.Claim(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func record(t *testing.T, h Harness, it carrier.Item, out carrier.Outcome) {
	t.Helper()
	if err := h.Queue.Record(t.Context(), it, out); err != nil {
		t.Fatal(err)
	}
}
