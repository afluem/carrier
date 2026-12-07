// Package memqueue is a carrier.Queue in memory, for development, tests
// and examples: an Engine runs on it with no database. It loses every item
// when the process ends, so production needs a durable Queue.
//
//	q := &memqueue.Queue{OnRecord: func(_ context.Context, it carrier.Item, out carrier.Outcome) {
//		log.Println(it.ID, out.Status, out.Reason)
//	}}
//	_, err := q.Add(ctx, carrier.Item{Domain: "example.com", Message: msg})
//	e := &carrier.Engine{Queue: q, Resolver: net.DefaultResolver, Dialer: d}
//	err = e.Run(ctx)
package memqueue

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/afluem/carrier"
)

// DefaultLease is how long a claimed item stays claimed when Queue.Lease
// is 0: more than carrier.DefaultAttemptTimeout plus one transaction at
// its timeouts (10m30s for one recipient, 30s more for each other one).
const DefaultLease = 15 * time.Minute

// DefaultPerDomain is how many items of one recipient domain may be
// claimed and not yet recorded when Queue.PerDomain is 0: the Engine's own
// cap, carrier.DefaultPerDomain.
const DefaultPerDomain = carrier.DefaultPerDomain

// Queue keeps items in memory. Its zero value is ready to use, and its
// fields are read on each call. Claim hands out due items oldest first,
// at most PerDomain of one domain in flight, so a backlog to one domain
// does not fill the Engine's batch.
type Queue struct {
	// Lease is how long a claimed item waits for its outcome before a
	// later Claim takes it again; 0 is DefaultLease.
	Lease time.Duration
	// Backoff is the wait after the attempts-th deferral without
	// Outcome.NotBefore; nil doubles from one minute up to one hour.
	Backoff func(attempts int) time.Duration
	// PerDomain caps the items of one Item.Domain claimed and not yet
	// recorded; 0 is DefaultPerDomain, below 0 sets no cap.
	PerDomain int
	// OnRecord, when set, receives each outcome Record stores, with
	// Record's ctx, after the
	// item's new state, outside the queue's lock; the Engine records
	// items in parallel, so it may run from several goroutines at once. A
	// delivered or bounced item has left the queue by then.
	OnRecord func(context.Context, carrier.Item, carrier.Outcome)
	// Now is the queue's clock; nil is time.Now.
	Now func() time.Time

	mu    sync.Mutex
	seq   int
	items map[string]*entry
}

type entry struct {
	item     carrier.Item
	seq      int
	due      time.Time
	until    time.Time
	claims   int
	attempts int
}

// Add stores item, due now, and returns it with the ID the queue gave it.
// It refuses an item that carrier.Item.Check refuses, with that error
// (carrier.ErrItem), and stores nothing then.
func (q *Queue) Add(_ context.Context, item carrier.Item) (carrier.Item, error) {
	if err := item.Check(); err != nil {
		return carrier.Item{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.items == nil {
		q.items = map[string]*entry{}
	}
	q.seq++
	item.ID, item.Claim = strconv.Itoa(q.seq), ""
	q.items[item.ID] = &entry{item: item, seq: q.seq, due: q.now()}
	return item, nil
}

// Len returns how many items are in the queue: due, waiting or claimed.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Claim hands out up to max due items, oldest first, each under a new
// Item.Claim, skipping a domain with PerDomain items in flight.
func (q *Queue) Claim(_ context.Context, max int) ([]carrier.Item, error) {
	if max <= 0 {
		return nil, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	busy := map[string]int{}
	var due []*entry
	for _, e := range q.items {
		switch {
		case e.until.After(now):
			busy[e.item.Domain]++
		case !e.due.After(now):
			due = append(due, e)
		}
	}
	slices.SortFunc(due, func(a, b *entry) int {
		return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.seq, b.seq))
	})
	limit := q.perDomain()
	var out []carrier.Item
	for _, e := range due {
		if len(out) == max {
			break
		}
		if limit > 0 && busy[e.item.Domain] >= limit {
			continue
		}
		busy[e.item.Domain]++
		e.claims++
		e.until = now.Add(q.lease())
		e.item.Claim = strconv.Itoa(e.claims)
		out = append(out, e.item)
	}
	return out, nil
}

// Record stores out for item: a delivery or a bounce removes the item, a
// deferral makes it due again at Outcome.NotBefore, else after Backoff. A
// deferral under a claim the item no longer has changes nothing, and an
// outcome for an item no longer in the queue is ignored, so the same
// outcome may arrive twice.
func (q *Queue) Record(ctx context.Context, item carrier.Item, out carrier.Outcome) error {
	q.mu.Lock()
	e, ok := q.items[item.ID]
	switch {
	case !ok, out.Status == carrier.StatusDeferred && item.Claim != e.item.Claim:
		q.mu.Unlock()
		return nil
	case out.Status == carrier.StatusDeferred:
		e.attempts++
		e.until, e.item.Claim = time.Time{}, ""
		e.due = out.NotBefore
		if e.due.IsZero() {
			e.due = q.now().Add(q.backoff(e.attempts))
		}
	default:
		delete(q.items, item.ID)
	}
	q.mu.Unlock()
	if q.OnRecord != nil {
		q.OnRecord(ctx, item, out)
	}
	return nil
}

func (q *Queue) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

func (q *Queue) lease() time.Duration {
	if q.Lease > 0 {
		return q.Lease
	}
	return DefaultLease
}

func (q *Queue) perDomain() int {
	if q.PerDomain == 0 {
		return DefaultPerDomain
	}
	return q.PerDomain
}

func (q *Queue) backoff(attempts int) time.Duration {
	if q.Backoff != nil {
		return q.Backoff(attempts)
	}
	return min(time.Minute<<min(attempts-1, 6), time.Hour)
}
