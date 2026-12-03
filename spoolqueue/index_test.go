package spoolqueue

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/afluem/carrier"
)

// scan is the order a Claim of max hands out by a full scan of every item,
// as Claim worked before the index.
func scan(q *Queue, max int) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	busy := map[string]int{}
	var ready []*entry
	for _, e := range q.items {
		switch {
		case e.until.After(now) || e.writing:
			busy[e.meta.Domain]++
		case !e.meta.Due.After(now):
			ready = append(ready, e)
		}
	}
	slices.SortFunc(ready, func(a, b *entry) int {
		return cmp.Or(a.meta.Due.Compare(b.meta.Due), a.meta.Created.Compare(b.meta.Created), strings.Compare(a.id, b.id))
	})
	limit := q.perDomain()
	var out []string
	for _, e := range ready {
		if len(out) == max {
			break
		}
		if limit > 0 && busy[e.meta.Domain] >= limit {
			continue
		}
		busy[e.meta.Domain]++
		out = append(out, e.id)
	}
	return out
}

// checkIndex fails t when the index disagrees with the items it indexes.
func checkIndex(t *testing.T, q *Queue) {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	inflight := map[string]int{}
	ready := map[string]int{}
	for _, e := range q.items {
		if e.leaseAt >= 0 || e.writing {
			inflight[e.meta.Domain]++
			if e.at >= 0 {
				t.Fatalf("item %s is in flight and in the ready heap", e.id)
			}
			continue
		}
		ready[e.meta.Domain]++
		if e.at < 0 {
			t.Fatalf("item %s is free and out of the ready heap", e.id)
		}
	}
	heads := 0
	for name, d := range q.domains {
		if d.inflight != inflight[name] || d.ready.Len() != ready[name] {
			t.Fatalf("domain %s: inflight %d ready %d, want %d and %d", name, d.inflight, d.ready.Len(), inflight[name], ready[name])
		}
		if d.at >= 0 {
			heads++
		}
	}
	if heads != len(q.heads) || len(q.domains) != len(mapsKeys(inflight, ready)) {
		t.Fatalf("%d domains in the head heap of %d indexed, %d with items", len(q.heads), len(q.domains), len(mapsKeys(inflight, ready)))
	}
}

func mapsKeys(a, b map[string]int) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func TestClaimMatchesAFullScan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	clk := newClock()
	q := open(t, t.TempDir())
	q.Now = clk.now
	q.PerDomain = 3
	q.Lease = 10 * time.Minute
	q.Backoff = func(int) time.Duration { return time.Duration(r.IntN(20)) * time.Minute }
	var claimed []carrier.Item
	for step := range 3000 {
		switch op := r.IntN(10); {
		case op < 3 && q.Len() < 300:
			add(t, q, item("d"+strconv.Itoa(r.IntN(8))+".example"))
		case op < 5:
			max := 1 + r.IntN(6)
			want := scan(q, max)
			got := claim(t, q, max)
			ids := make([]string, len(got))
			for i, it := range got {
				ids[i] = it.ID
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("step %d: Claim(%d) = %v, a full scan hands out %v", step, max, ids, want)
			}
			claimed = append(claimed, got...)
		case op < 8 && len(claimed) > 0:
			i := r.IntN(len(claimed))
			it := claimed[i]
			claimed = slices.Delete(claimed, i, i+1)
			out := carrier.Outcome{Status: carrier.StatusDeferred}
			switch r.IntN(4) {
			case 0:
				out.Status = carrier.StatusDelivered
			case 1:
				out.NotBefore = clk.now().Add(time.Duration(r.IntN(30)) * time.Minute)
			}
			record(t, q, it, out)
		default:
			clk.add(time.Duration(r.IntN(8)) * time.Minute)
		}
		checkIndex(t, q)
	}
}
