package spoolqueue

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
	"github.com/afluem/carrier/queuetest"
)

func open(t *testing.T, dir string) *Queue {
	t.Helper()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func item(domain string) carrier.Item {
	return carrier.Item{Domain: domain, Message: carrier.Message{From: "a@example.org", To: []string{"b@" + domain}, Raw: []byte("Subject: x\r\n\r\nx\r\n")}}
}

func add(t *testing.T, q *Queue, it carrier.Item) carrier.Item {
	t.Helper()
	it, err := q.Add(t.Context(), it)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func claim(t *testing.T, q *Queue, n int) []carrier.Item {
	t.Helper()
	got, err := q.Claim(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func record(t *testing.T, q *Queue, it carrier.Item, out carrier.Outcome) {
	t.Helper()
	if err := q.Record(t.Context(), it, out); err != nil {
		t.Fatal(err)
	}
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	ds, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range ds {
		if d.Name() != lockName {
			names = append(names, d.Name())
		}
	}
	return names
}

func TestContract(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) queuetest.Harness {
		q := open(t, t.TempDir())
		q.PerDomain = -1
		return queuetest.Harness{
			Queue: q,
			Add:   q.Add,
			Expire: func(_ context.Context, id string) error {
				q.mu.Lock()
				defer q.mu.Unlock()
				e, ok := q.items[id]
				if !ok {
					return errors.New("no item " + id)
				}
				e.until = q.now().Add(-time.Second)
				q.unlease(e)
				return nil
			},
		}
	})
}

func TestARestartKeepsEveryItemAndFreesTheClaimed(t *testing.T) {
	dir := t.TempDir()
	clk := newClock()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q.Now = clk.now
	want := item("example.com")
	want.Force = true
	want.Message.To = append(want.Message.To, "c@example.com")
	a := add(t, q, want)
	b := add(t, q, item("example.net"))
	gone := add(t, q, item("example.org"))
	got := claim(t, q, 3)
	record(t, q, got[slices.IndexFunc(got, func(it carrier.Item) bool { return it.ID == b.ID })], carrier.Outcome{
		Status: carrier.StatusDeferred, Reason: carrier.ReasonRefused, NotBefore: clk.now().Add(time.Hour),
		Err: &carrier.Error{Temporary: true, Err: errors.New("try later")},
	})
	record(t, q, got[slices.IndexFunc(got, func(it carrier.Item) bool { return it.ID == gone.ID })], carrier.Outcome{Status: carrier.StatusDelivered})
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	r := open(t, dir)
	r.Now = clk.now
	if r.Len() != 2 {
		t.Fatalf("Len after the restart = %d, want the claimed and the deferred items", r.Len())
	}
	again := claim(t, r, 10)
	if len(again) != 1 || again[0].ID != a.ID || !again[0].Force || string(again[0].Message.Raw) != string(want.Message.Raw) ||
		!slices.Equal(again[0].Message.To, want.Message.To) || again[0].Message.From != want.Message.From || again[0].Domain != want.Domain {
		t.Fatalf("claimed %+v after the restart, want %s, in flight before it, as it was added", again, a.ID)
	}
	r.mu.Lock()
	m := r.items[b.ID].meta
	r.mu.Unlock()
	if m.Attempts != 1 || !m.Due.Equal(clk.now().Add(time.Hour)) || m.LastReason != "refused" || !strings.Contains(m.LastError, "try later") {
		t.Errorf("deferred item after the restart = %+v", m)
	}
}

func TestOpenCleansWhatACrashLeft(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	kept := add(t, q, item("example.com"))
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		tmpPrefix + "123":    "half",
		"bad" + ext:          "{not json\nbody",
		"noline" + ext:       `{"version":1,"domain":"example.com"}`,
		"newer" + ext:        "{\"version\":99}\nbody",
		"unrelated-file.txt": "kept",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := open(t, dir)
	if r.Len() != 1 {
		t.Errorf("Len = %d, want only %s", r.Len(), kept.ID)
	}
	got := files(t, dir)
	want := []string{"bad" + ext + badExt, kept.ID + ext, "newer" + ext + badExt, "noline" + ext + badExt, "unrelated-file.txt"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("files after Open = %v, want %v", got, want)
	}
}

func TestOpenReadsManyFilesAtOnce(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	const n = 2000
	for i := range n {
		name := fmt.Sprintf("i%05d", i)
		body := fmt.Sprintf("{\"version\":1,\"domain\":\"d%d.example\",\"to\":[\"a@d%d.example\"],\"created\":%q,\"due\":%q}\nx\r\n",
			i%7, i%7, base.Format(time.RFC3339Nano), base.Add(-time.Duration(i)*time.Second).Format(time.RFC3339Nano))
		switch i % 100 {
		case 1:
			name, body = tmpPrefix+name, "half"
		case 2:
			body = "{not json\nx"
		}
		if !strings.HasPrefix(name, tmpPrefix) {
			name += ext
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	q := open(t, dir)
	q.Now = func() time.Time { return base }
	q.PerDomain = -1
	if want := n - 2*n/100; q.Len() != want {
		t.Fatalf("Len = %d, want %d: every item but the temporary and the unreadable", q.Len(), want)
	}
	corrupt, tmp := 0, 0
	for _, f := range files(t, dir) {
		switch {
		case strings.HasSuffix(f, badExt):
			corrupt++
		case strings.HasPrefix(f, tmpPrefix):
			tmp++
		}
	}
	if corrupt != n/100 || tmp != 0 {
		t.Errorf("%d files set aside and %d temporary left, want %d and 0", corrupt, tmp, n/100)
	}
	got := claim(t, q, 5)
	want := []string{"i01999", "i01998", "i01997", "i01996", "i01995"}
	for i, it := range got {
		if it.ID != want[i] {
			t.Fatalf("Claim after Open = %v at %d, want the items due longest first %v", it.ID, i, want)
		}
	}
}

func TestOneOwnerAtATime(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	if _, err := Open(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open = %v, want ErrLocked", err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
	if _, err := q.Add(t.Context(), item("example.com")); !errors.Is(err, ErrClosed) {
		t.Errorf("Add after Close = %v, want ErrClosed", err)
	}
	open(t, dir)
}

func TestNothingTouchesTheSpoolAfterClose(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	added, err := q.Add(t.Context(), item("example.com"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := q.Claim(t.Context(), 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("Claim = %v, %v", claimed, err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	next := open(t, dir)
	if err := q.Record(t.Context(), claimed[0], carrier.Outcome{Status: carrier.StatusDelivered}); !errors.Is(err, ErrClosed) {
		t.Errorf("Record after Close = %v, want ErrClosed", err)
	}
	if got, err := q.Claim(t.Context(), 1); !errors.Is(err, ErrClosed) || len(got) != 0 {
		t.Errorf("Claim after Close = %v, %v; want ErrClosed", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, added.ID+ext)); err != nil {
		t.Fatalf("the late Record removed the item the next owner holds: %v", err)
	}
	again, err := next.Claim(t.Context(), 1)
	if err != nil || len(again) != 1 || again[0].ID != added.ID {
		t.Fatalf("the next owner's Claim = %v, %v; want the item again", again, err)
	}
}

func TestCloseWaitsForACallUnderWay(t *testing.T) {
	q := open(t, t.TempDir())
	q.life.RLock()
	closed := make(chan error, 1)
	go func() { closed <- q.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while a call held the spool")
	case <-time.After(50 * time.Millisecond):
	}
	q.life.RUnlock()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the call ended")
	}
}

func TestFinalOutcomesRemoveTheFiles(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	var seen []carrier.Status
	var mu sync.Mutex
	q.OnRecord = func(_ context.Context, _ carrier.Item, out carrier.Outcome) {
		mu.Lock()
		seen = append(seen, out.Status)
		mu.Unlock()
	}
	add(t, q, item("example.com"))
	add(t, q, item("example.net"))
	got := claim(t, q, 2)
	record(t, q, got[0], carrier.Outcome{Status: carrier.StatusDelivered})
	record(t, q, got[1], carrier.Outcome{Status: carrier.StatusBounced})
	record(t, q, got[1], carrier.Outcome{Status: carrier.StatusBounced})
	if f := files(t, dir); len(f) != 0 || q.Len() != 0 {
		t.Errorf("files %v, Len %d; want none", f, q.Len())
	}
	if len(seen) != 2 {
		t.Errorf("OnRecord saw %v, want each final outcome once", seen)
	}
}

func TestAStaleDeferralWritesNothing(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	var calls atomic.Int32
	q.OnRecord = func(context.Context, carrier.Item, carrier.Outcome) { calls.Add(1) }
	it := add(t, q, item("example.com"))
	c := claim(t, q, 1)[0]
	before, err := os.ReadFile(filepath.Join(dir, it.ID+ext))
	if err != nil {
		t.Fatal(err)
	}
	stale := c
	stale.Claim = "0"
	record(t, q, stale, carrier.Outcome{Status: carrier.StatusDeferred})
	after, err := os.ReadFile(filepath.Join(dir, it.ID+ext))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || calls.Load() != 0 {
		t.Errorf("a stale deferral changed the file or called OnRecord %d times", calls.Load())
	}
}

func TestAClaimNotRecordedComesBackAfterTheLease(t *testing.T) {
	clk := newClock()
	q := open(t, t.TempDir())
	q.Now = clk.now
	add(t, q, item("example.com"))
	first := claim(t, q, 10)
	clk.add(DefaultLease - time.Second)
	if got := claim(t, q, 10); len(got) != 0 {
		t.Fatalf("claimed %d within the lease, want none", len(got))
	}
	clk.add(time.Second)
	again := claim(t, q, 10)
	if len(again) != 1 || again[0].Claim == first[0].Claim {
		t.Fatalf("claimed %+v after the lease, want the item under a new claim", again)
	}
}

func TestADeferralWithoutNotBeforeBacksOff(t *testing.T) {
	clk := newClock()
	q := open(t, t.TempDir())
	q.Now = clk.now
	q.Backoff = func(n int) time.Duration { return time.Duration(n) * time.Minute }
	add(t, q, item("example.com"))
	for n := 1; n <= 3; n++ {
		it := claim(t, q, 1)
		if len(it) != 1 {
			t.Fatalf("nothing due before deferral %d", n)
		}
		record(t, q, it[0], carrier.Outcome{Status: carrier.StatusDeferred})
		wait := time.Duration(n) * time.Minute
		clk.add(wait - time.Second)
		if got := claim(t, q, 1); len(got) != 0 {
			t.Fatalf("claimed before the backoff of %s", wait)
		}
		clk.add(time.Second)
	}
}

func TestDefaultBackoff(t *testing.T) {
	q := &Queue{}
	for _, tc := range []struct {
		attempts int
		base     time.Duration
	}{{1, time.Minute}, {2, 2 * time.Minute}, {4, 8 * time.Minute}, {7, time.Hour}, {40, time.Hour}} {
		for range 50 {
			if d := q.backoff(tc.attempts); d < tc.base || d >= tc.base+tc.base/10 {
				t.Fatalf("backoff(%d) = %s, want in [%s, %s)", tc.attempts, d, tc.base, tc.base+tc.base/10)
			}
		}
	}
}

func TestADeferralPastGiveUpAfterBounces(t *testing.T) {
	clk := newClock()
	dir := t.TempDir()
	q := open(t, dir)
	q.Now, q.GiveUpAfter = clk.now, time.Hour
	var got []carrier.Outcome
	q.OnRecord = func(_ context.Context, _ carrier.Item, out carrier.Outcome) { got = append(got, out) }
	add(t, q, item("example.com"))
	clk.add(time.Hour - time.Second)
	record(t, q, claim(t, q, 1)[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now()})
	clk.add(time.Second)
	record(t, q, claim(t, q, 1)[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now().Add(time.Minute)})
	if len(got) != 2 || got[0].Status != carrier.StatusDeferred || got[1].Status != carrier.StatusBounced || got[1].Reason != carrier.ReasonExpired || !got[1].NotBefore.IsZero() {
		t.Fatalf("OnRecord saw %+v, want a deferral then a bounce with reason expired", got)
	}
	if f := files(t, dir); len(f) != 0 {
		t.Errorf("files %v left, want the expired item gone", f)
	}
}

func TestClaimCapsADomainInFlight(t *testing.T) {
	clk := newClock()
	q := open(t, t.TempDir())
	q.Now, q.PerDomain = clk.now, 2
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
	record(t, q, got[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now().Add(time.Hour)})
	if more := claim(t, q, 10); len(more) != 1 || more[0].Domain != got[0].Domain {
		t.Fatalf("claimed %+v after one deferral, want one more of %s", more, got[0].Domain)
	}
	if (&Queue{}).perDomain() != DefaultPerDomain || (&Queue{PerDomain: -1}).perDomain() > 0 {
		t.Error("PerDomain defaults")
	}
}

func TestClaimHandsOutTheOldestDueFirst(t *testing.T) {
	clk := newClock()
	q := open(t, t.TempDir())
	q.Now = clk.now
	a := add(t, q, item("example.com"))
	clk.add(time.Second)
	b := add(t, q, item("example.net"))
	first := claim(t, q, 1)
	if len(first) != 1 || first[0].ID != a.ID {
		t.Fatalf("claimed %+v, want the first added", first)
	}
	record(t, q, first[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now().Add(time.Second)})
	clk.add(time.Minute)
	if got := claim(t, q, 1); len(got) != 1 || got[0].ID != b.ID {
		t.Errorf("claimed %+v, want the item due longest, not the first added", got)
	}
}

func TestAnUnreadableItemDoesNotHoldTheOthers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, path string)
		left   int
		files  []string
	}{
		{"missing", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, 1, nil},
		{"no state line", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, 1, []string{ext + badExt}},
		{"not a file", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, 2, []string{ext}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clk := newClock()
			q := open(t, dir)
			q.Now = clk.now
			a := add(t, q, item("example.com"))
			clk.add(time.Second)
			b := add(t, q, item("example.net"))
			tc.damage(t, filepath.Join(dir, a.ID+ext))
			for i := range 2 {
				got, err := q.Claim(t.Context(), 2)
				if (i == 0 || tc.left == 2) && (err == nil || !strings.Contains(err.Error(), a.ID)) {
					t.Errorf("Claim error = %v, want one naming %s", err, a.ID)
				}
				if len(got) != 1 || got[0].ID != b.ID || string(got[0].Message.Raw) == "" {
					t.Fatalf("Claim = %+v, want %s with its body past the unreadable item", got, b.ID)
				}
				record(t, q, got[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now()})
			}
			if q.Len() != tc.left {
				t.Errorf("Len = %d, want %d", q.Len(), tc.left)
			}
			for _, suffix := range tc.files {
				if _, err := os.Stat(filepath.Join(dir, a.ID+suffix)); err != nil {
					t.Errorf("%s%s: %v", a.ID, suffix, err)
				}
			}
		})
	}
}

func TestADeferralRecordedTwiceCountsOnce(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	var calls atomic.Int32
	q.OnRecord = func(context.Context, carrier.Item, carrier.Outcome) { calls.Add(1) }
	add(t, q, item("example.com"))
	it := claim(t, q, 1)[0]
	out := carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: time.Now().Add(time.Hour)}
	record(t, q, it, out)
	record(t, q, it, out)
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open(t, dir)
	for _, e := range reopened.items {
		if e.meta.Attempts != 1 || calls.Load() != 1 {
			t.Errorf("attempts %d, OnRecord ran %d times; want the repeated deferral stored once", e.meta.Attempts, calls.Load())
		}
	}
}

func TestConcurrentRecordsOfOneItemStoreOnce(t *testing.T) {
	dir := t.TempDir()
	q := open(t, dir)
	var calls atomic.Int32
	q.OnRecord = func(context.Context, carrier.Item, carrier.Outcome) { calls.Add(1) }
	q.PerDomain = -1
	for range 20 {
		add(t, q, item("example.com"))
	}
	var wg sync.WaitGroup
	for _, it := range claim(t, q, 20) {
		for _, st := range []carrier.Status{carrier.StatusDelivered, carrier.StatusDeferred, carrier.StatusDelivered} {
			wg.Go(func() {
				if err := q.Record(context.Background(), it, carrier.Outcome{Status: st, NotBefore: time.Now().Add(time.Hour)}); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open(t, dir)
	if f := files(t, dir); len(f) != 0 || reopened.Len() != 0 {
		t.Errorf("files %v, Len %d after delivering every item; a deferral raced back a delivered item", f, reopened.Len())
	}
	if n := calls.Load(); n < 20 || n > 40 {
		t.Errorf("OnRecord ran %d times, want one delivery per item and at most one deferral before it", n)
	}
}

func TestAnEngineRunsOnTheQueue(t *testing.T) {
	mx := carriertest.NewMX(t)
	q := open(t, t.TempDir())
	var delivered atomic.Int32
	q.OnRecord = func(_ context.Context, _ carrier.Item, out carrier.Outcome) {
		if out.Status == carrier.StatusDelivered {
			delivered.Add(1)
		}
	}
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

func TestClaimSkipsAnItemWhileItsRecordWrites(t *testing.T) {
	q := open(t, t.TempDir())
	it := add(t, q, item("example.com"))
	q.mu.Lock()
	e := q.items[it.ID]
	e.writing = true
	q.place(e)
	q.mu.Unlock()
	if got := claim(t, q, 1); len(got) != 0 {
		t.Errorf("claimed %+v while its outcome was being written", got)
	}
}

func BenchmarkAddClaimDeliver(b *testing.B) {
	q, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	q.PerDomain = -1
	ctx := context.Background()
	b.ResetTimer()
	for b.Loop() {
		if _, err := q.Add(ctx, item("example.com")); err != nil {
			b.Fatal(err)
		}
		got, err := q.Claim(ctx, 1)
		if err != nil || len(got) != 1 {
			b.Fatal(err)
		}
		if err := q.Record(ctx, got[0], carrier.Outcome{Status: carrier.StatusDelivered}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAddClaimDeliverParallel(b *testing.B) {
	q, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	q.PerDomain = -1
	ctx := context.Background()
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			it, err := q.Add(ctx, item("example.com"))
			if err != nil {
				b.Error(err)
				return
			}
			if err := q.Record(ctx, carrier.Item{ID: it.ID}, carrier.Outcome{Status: carrier.StatusDelivered}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestAQueueNotOpenedRefusesAdd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var q Queue
	if _, err := q.Add(context.Background(), carrier.Item{Domain: "example.com"}); !errors.Is(err, ErrClosed) {
		t.Errorf("Add on a zero Queue = %v, want ErrClosed", err)
	}
	if err := q.Close(); err != nil {
		t.Errorf("Close on a zero Queue = %v", err)
	}
	if names, _ := os.ReadDir(dir); len(names) != 0 {
		t.Errorf("Add on a zero Queue wrote %d files in the working directory", len(names))
	}
}

func TestAddRefusesAnItemThatFailsCheck(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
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
	names, err := filepath.Glob(filepath.Join(dir, "*.msg"))
	if err != nil || len(names) != 0 {
		t.Errorf("files %v, %v; want none", names, err)
	}
}
