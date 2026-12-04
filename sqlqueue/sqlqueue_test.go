package sqlqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
	"github.com/afluem/carrier/queuetest"
	_ "github.com/jackc/pgx/v5/stdlib"
)

var schemaSeq atomic.Int64

func open(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("CARRIER_TEST_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("CARRIER_TEST_DATABASE_URL is not set")
		}
		t.Skip("CARRIER_TEST_DATABASE_URL is not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("carrier_test_%d_%d", os.Getpid(), schemaSeq.Add(1))
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	v := u.Query()
	v.Set("search_path", schema)
	u.RawQuery = v.Encode()
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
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
	return carrier.Item{Domain: domain, Message: carrier.Message{From: "a@example.org", To: []string{"b@" + domain, "c@" + domain}, Raw: []byte("Subject: x\r\n\r\nx\r\n")}}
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

func count(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM carrier_queue`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestContract(t *testing.T) {
	queuetest.Run(t, func(t *testing.T) queuetest.Harness {
		db := open(t)
		q := &Queue{DB: db, PerDomain: -1}
		h := queuetest.Harness{Queue: q}
		h.Add = func(ctx context.Context, it carrier.Item) (string, error) {
			it, err := q.Add(ctx, it)
			return it.ID, err
		}
		h.Expire = func(ctx context.Context, id string) error {
			_, err := db.ExecContext(ctx, `UPDATE carrier_queue SET next_attempt_at = now() - interval '1 second' WHERE id = $1`, id)
			return err
		}
		return h
	})
}

func TestMigrateIsIdempotent(t *testing.T) {
	db := open(t)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var v int
	if err := db.QueryRowContext(t.Context(), `SELECT version FROM carrier_queue_version`).Scan(&v); err != nil || v != SchemaVersion || SchemaVersion != len(migrations) {
		t.Fatalf("version %d (%v), want SchemaVersion %d = %d migrations", v, err, SchemaVersion, len(migrations))
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE carrier_queue_version SET version = version + 1`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(t.Context(), db); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("Migrate on a newer schema = %v, want ErrSchemaVersion", err)
	}
}

func TestAnItemComesBackAsItWasAdded(t *testing.T) {
	q := &Queue{DB: open(t)}
	want := item("example.com")
	want.Force = true
	want.Message.To = append(want.Message.To, `"quoted,odd"@example.com`)
	want = add(t, q, want)
	got := claim(t, q, 1)
	if len(got) != 1 || got[0].ID != want.ID || got[0].Domain != want.Domain || !got[0].Force || got[0].Claim == "" ||
		fmt.Sprint(got[0].Message.To) != fmt.Sprint(want.Message.To) || string(got[0].Message.Raw) != string(want.Message.Raw) {
		t.Errorf("Claim = %+v, want %+v under a claim", got, want)
	}
}

func TestAClaimNotRecordedComesBackAfterTheLease(t *testing.T) {
	clk := newClock()
	q := &Queue{DB: open(t), Now: clk.now}
	add(t, q, item("example.com"))
	first := claim(t, q, 10)
	clk.add(DefaultLease - time.Second)
	if got := claim(t, q, 10); len(got) != 0 {
		t.Fatalf("claimed %d within the lease, want none", len(got))
	}
	clk.add(time.Second)
	again := claim(t, q, 10)
	if len(again) != 1 || again[0].ID != first[0].ID || again[0].Claim == first[0].Claim {
		t.Fatalf("claimed %+v after the lease, want the item under a new claim", again)
	}
}

func TestADeferralWithoutNotBeforeBacksOff(t *testing.T) {
	clk := newClock()
	db := open(t)
	q := &Queue{DB: db, Now: clk.now, Backoff: func(n int) time.Duration { return time.Duration(n) * time.Minute }}
	add(t, q, item("example.com"))
	for n := 1; n <= 3; n++ {
		it := claim(t, q, 1)
		if len(it) != 1 {
			t.Fatalf("nothing due before deferral %d", n)
		}
		record(t, q, it[0], carrier.Outcome{Status: carrier.StatusDeferred, Reason: carrier.ReasonRefused, Err: &carrier.Error{Temporary: true, Err: errors.New("421 try later")}})
		wait := time.Duration(n) * time.Minute
		clk.add(wait - time.Second)
		if got := claim(t, q, 1); len(got) != 0 {
			t.Fatalf("claimed before the backoff of %s", wait)
		}
		clk.add(time.Second)
	}
	var (
		attempts     int
		reason, last string
	)
	if err := db.QueryRowContext(t.Context(), `SELECT attempts, last_reason, last_error FROM carrier_queue`).Scan(&attempts, &reason, &last); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || reason != "refused" || last != "carrier: session: 421 try later" {
		t.Errorf("attempts %d, last_reason %q, last_error %q", attempts, reason, last)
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
	db := open(t)
	var got []carrier.Outcome
	q := &Queue{DB: db, Now: clk.now, GiveUpAfter: time.Hour, OnRecord: func(_ context.Context, _ *sql.Tx, _ carrier.Item, out carrier.Outcome) error {
		got = append(got, out)
		return nil
	}}
	add(t, q, item("example.com"))
	clk.add(time.Hour - time.Second)
	record(t, q, claim(t, q, 1)[0], carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now()})
	clk.add(time.Second)
	record(t, q, claim(t, q, 1)[0], carrier.Outcome{Status: carrier.StatusDeferred, Reason: carrier.ReasonRefused, NotBefore: clk.now().Add(time.Minute)})
	if len(got) != 2 || got[0].Status != carrier.StatusDeferred || got[1].Status != carrier.StatusBounced || got[1].Reason != carrier.ReasonExpired || !got[1].NotBefore.IsZero() {
		t.Fatalf("OnRecord saw %+v, want a deferral then a bounce with reason expired", got)
	}
	if n := count(t, db); n != 0 {
		t.Errorf("%d rows left, want the expired item gone", n)
	}
}

func TestClaimCapsADomainInFlight(t *testing.T) {
	q := &Queue{DB: open(t), PerDomain: 2}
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
	record(t, q, got[0], carrier.Outcome{Status: carrier.StatusDelivered})
	if more := claim(t, q, 10); len(more) != 1 || more[0].Domain != "example.com" {
		t.Fatalf("claimed %+v after one delivery, want one more of example.com", more)
	}
	if (&Queue{}).perDomain() != DefaultPerDomain || (&Queue{PerDomain: -1}).perDomain() > 0 {
		t.Error("PerDomain defaults")
	}
}

func TestClaimHandsOutTheOldestDueFirst(t *testing.T) {
	clk := newClock()
	q := &Queue{DB: open(t), Now: clk.now}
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

func TestOnRecordErrorRollsBack(t *testing.T) {
	db := open(t)
	fail := errors.New("history write failed")
	q := &Queue{DB: db, OnRecord: func(ctx context.Context, tx *sql.Tx, it carrier.Item, out carrier.Outcome) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE history (id text)`); err != nil {
			return err
		}
		return fail
	}}
	it := add(t, q, item("example.com"))
	c := claim(t, q, 1)[0]
	if err := q.Record(t.Context(), c, carrier.Outcome{Status: carrier.StatusDelivered}); !errors.Is(err, fail) {
		t.Fatalf("Record = %v, want the OnRecord error", err)
	}
	var history sql.NullString
	if err := db.QueryRowContext(t.Context(), `SELECT to_regclass('history')::text`).Scan(&history); err != nil || history.Valid {
		t.Errorf("history table %v (%v), want the OnRecord write rolled back", history, err)
	}
	if n := count(t, db); n != 1 {
		t.Fatalf("%d rows, want item %s still queued", n, it.ID)
	}
}

func TestOnRecordSkipsWhatItDoesNotStore(t *testing.T) {
	db := open(t)
	var calls atomic.Int32
	q := &Queue{DB: db, OnRecord: func(context.Context, *sql.Tx, carrier.Item, carrier.Outcome) error {
		calls.Add(1)
		return nil
	}}
	add(t, q, item("example.com"))
	c := claim(t, q, 1)[0]
	stale := c
	stale.Claim = "0"
	record(t, q, stale, carrier.Outcome{Status: carrier.StatusDeferred})
	record(t, q, c, carrier.Outcome{Status: carrier.StatusDelivered})
	record(t, q, c, carrier.Outcome{Status: carrier.StatusDelivered})
	if calls.Load() != 1 {
		t.Errorf("OnRecord ran %d times, want once: not for a stale deferral nor an item gone", calls.Load())
	}
	if err := q.Record(t.Context(), carrier.Item{ID: "x"}, carrier.Outcome{}); err == nil {
		t.Error("Record of a malformed ID succeeded")
	}
}

func TestADeferralRecordedTwiceCountsOnce(t *testing.T) {
	db := open(t)
	var calls atomic.Int32
	q := &Queue{DB: db, OnRecord: func(context.Context, *sql.Tx, carrier.Item, carrier.Outcome) error {
		calls.Add(1)
		return nil
	}}
	add(t, q, item("example.com"))
	c := claim(t, q, 1)[0]
	out := carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: time.Now().Add(time.Hour)}
	record(t, q, c, out)
	record(t, q, c, out)
	var attempts int
	if err := db.QueryRowContext(t.Context(), `SELECT attempts FROM carrier_queue`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || calls.Load() != 1 {
		t.Errorf("attempts %d, OnRecord ran %d times; want the repeated deferral stored once", attempts, calls.Load())
	}
}

func TestAddTxQueuesOnlyOnCommit(t *testing.T) {
	db := open(t)
	q := &Queue{DB: db}
	for _, commit := range []bool{false, true} {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.AddTx(t.Context(), tx, item("example.com")); err != nil {
			t.Fatal(err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, db); n != 1 {
		t.Errorf("%d rows, want only the committed item", n)
	}
}

func TestAnEngineRunsOnTheQueue(t *testing.T) {
	db := open(t)
	mx := carriertest.NewMX(t)
	var delivered atomic.Int32
	q := &Queue{DB: db, OnRecord: func(_ context.Context, _ *sql.Tx, _ carrier.Item, out carrier.Outcome) error {
		if out.Status == carrier.StatusDelivered {
			delivered.Add(1)
		}
		return nil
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
	if delivered.Load() != 3 || count(t, db) != 0 || len(mx.Messages()) != 3 {
		t.Errorf("delivered %d, %d left, the MX took %d; want all 3 delivered and gone", delivered.Load(), count(t, db), len(mx.Messages()))
	}
}

func TestConcurrentClaimsNeverShareAnItem(t *testing.T) {
	q := &Queue{DB: open(t), PerDomain: -1}
	for i := range 60 {
		add(t, q, item("d"+strconv.Itoa(i%6)+".example.com"))
	}
	var (
		mu   sync.Mutex
		seen = map[string]int{}
		wg   sync.WaitGroup
	)
	for range 6 {
		wg.Go(func() {
			for {
				got, err := q.Claim(context.Background(), 4)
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
	if len(seen) != 60 {
		t.Errorf("claimed %d distinct items, want 60", len(seen))
	}
}

func TestOnlyALiveClaimCountsAgainstPerDomain(t *testing.T) {
	clk := newClock()
	q := &Queue{DB: open(t), Now: clk.now, PerDomain: 1}
	add(t, q, item("example.com"))
	first := claim(t, q, 1)[0]
	record(t, q, first, carrier.Outcome{Status: carrier.StatusDeferred, NotBefore: clk.now().Add(time.Hour)})
	second := add(t, q, item("example.com"))
	got := claim(t, q, 1)
	if len(got) != 1 || got[0].ID != second.ID {
		t.Fatalf("claimed %+v, want %s: a deferred item is not in flight", got, second.ID)
	}
	clk.add(DefaultLease)
	again := claim(t, q, 1)
	if len(again) != 1 || again[0].ID != second.ID {
		t.Errorf("claimed %+v after the lease, want %s again: an expired lease is not in flight", again, second.ID)
	}
}

func TestClaimScansTheLongestDueFirst(t *testing.T) {
	db := open(t)
	q := &Queue{DB: db, PerDomain: -1}
	var last carrier.Item
	for range scanFactor + 2 {
		last = add(t, q, item("example.com"))
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE carrier_queue SET next_attempt_at = next_attempt_at - interval '1 hour' WHERE id = $1`, last.ID); err != nil {
		t.Fatal(err)
	}
	if got := claim(t, q, 1); len(got) != 1 || got[0].ID != last.ID {
		t.Errorf("claimed %+v, want %s, due longest though added last", got, last.ID)
	}
}

func TestWithoutNowTheDatabaseIsTheClock(t *testing.T) {
	db := open(t)
	q := &Queue{DB: db, Lease: time.Minute, Backoff: func(int) time.Duration { return time.Hour }}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var txNow time.Time
	if err := tx.QueryRowContext(t.Context(), `SELECT now()`).Scan(&txNow); err != nil {
		t.Fatal(err)
	}
	added, err := q.AddTx(t.Context(), tx, item("example.com"))
	if err != nil {
		t.Fatal(err)
	}
	var created, due time.Time
	if err := tx.QueryRowContext(t.Context(), `SELECT created_at, next_attempt_at FROM carrier_queue WHERE id = $1`, added.ID).Scan(&created, &due); err != nil {
		t.Fatal(err)
	}
	if !created.Equal(txNow) || !due.Equal(txNow) {
		t.Fatalf("created %v, due %v; want the transaction's now() %v", created, due, txNow)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	claimed, err := q.Claim(t.Context(), 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("Claim = %v, %v", claimed, err)
	}
	var lease time.Duration
	if err := db.QueryRowContext(t.Context(), `SELECT (extract(epoch FROM next_attempt_at - now()) * 1e9)::bigint FROM carrier_queue WHERE id = $1`, added.ID).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if lease <= 55*time.Second || lease > time.Minute {
		t.Fatalf("the lease ends %v after the database's now(), want about a minute", lease)
	}
	other := &Queue{DB: db}
	if got, err := other.Claim(t.Context(), 1); err != nil || len(got) != 0 {
		t.Fatalf("a second node claimed %v, %v under the lease", got, err)
	}

	if err := q.Record(t.Context(), claimed[0], carrier.Outcome{Status: carrier.StatusDeferred}); err != nil {
		t.Fatal(err)
	}
	var wait time.Duration
	if err := db.QueryRowContext(t.Context(), `SELECT (extract(epoch FROM next_attempt_at - now()) * 1e9)::bigint FROM carrier_queue WHERE id = $1`, added.ID).Scan(&wait); err != nil {
		t.Fatal(err)
	}
	if wait <= 59*time.Minute || wait > time.Hour {
		t.Fatalf("the deferral is due %v after the database's now(), want the hour of Backoff", wait)
	}
}
