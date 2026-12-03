package spoolqueue

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

// BenchmarkClaimAtScale claims 100 items from a spool of n items held in
// memory: all due, 1% due, or all due with 99% of them in one domain at
// its PerDomain cap. Only the items a claim reads have a file.
func BenchmarkClaimAtScale(b *testing.B) {
	for _, n := range []int{10_000, 1_000_000} {
		for _, shape := range []string{"due=100%", "due=1%", "one-domain-full"} {
			b.Run(fmt.Sprintf("items=%d/%s", n, shape), func(b *testing.B) {
				q, err := Open(b.TempDir())
				if err != nil {
					b.Fatal(err)
				}
				defer q.Close()
				base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
				q.Now = func() time.Time { return base }
				q.PerDomain = 10
				files := 0
				q.mu.Lock()
				for i := range n {
					id := fmt.Sprintf("i%08d", i)
					due := base.Add(-time.Duration(n-i) * time.Millisecond)
					dom := "d" + strconv.Itoa(i%5000) + ".example"
					switch {
					case shape == "due=1%" && i%100 != 0:
						due = base.Add(time.Hour)
					case shape == "one-domain-full" && i%100 != 0:
						dom = "full.example"
					}
					e := newEntry(id, meta{Version: FormatVersion, Domain: dom, From: "a@example.org", To: []string{"b@" + dom}, Created: due, Due: due})
					q.items[id] = e
					q.place(e)
					if shape == "one-domain-full" && dom == "full.example" && i < 1000 {
						q.hold(e, base.Add(time.Hour))
						continue
					}
					if !due.After(base) && dom != "full.example" && files < 100 {
						files++
						if err := os.WriteFile(q.path(id+ext), []byte("{}\nSubject: x\r\n\r\nx\r\n"), 0o600); err != nil {
							b.Fatal(err)
						}
					}
				}
				q.mu.Unlock()
				for b.Loop() {
					got, err := q.Claim(b.Context(), 100)
					if err != nil || len(got) != 100 {
						b.Fatalf("Claim = %d items, %v", len(got), err)
					}
					b.StopTimer()
					q.mu.Lock()
					for _, it := range got {
						e := q.items[it.ID]
						e.until = time.Time{}
						q.unlease(e)
					}
					q.mu.Unlock()
					b.StartTimer()
				}
			})
		}
	}
}
