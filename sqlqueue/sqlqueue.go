// Package sqlqueue is a durable carrier.Queue on PostgreSQL 13 or later,
// through database/sql with the caller's driver. Items live in the table
// carrier_queue of the connection's search_path; Migrate creates it.
//
// A delivered or bounced item leaves the table: the history is the
// caller's, written by OnRecord in the transaction that records the
// outcome. AddTx queues an item in the caller's own transaction.
//
//	if err := sqlqueue.Migrate(ctx, db); err != nil {
//		return err
//	}
//	q := &sqlqueue.Queue{DB: db}
//	_, err := q.Add(ctx, carrier.Item{Domain: "example.com", Message: msg})
//	e := &carrier.Engine{Queue: q, Resolver: net.DefaultResolver, Dialer: d}
//	err = e.Run(ctx)
package sqlqueue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/afluem/carrier"
)

// DefaultLease is how long a claimed item stays claimed when Queue.Lease
// is 0: more than carrier.DefaultAttemptTimeout plus one transaction at
// its timeouts (10m30s for one recipient, 30s more for each other one).
const DefaultLease = 15 * time.Minute

// DefaultPerDomain is how many items of one recipient domain may be
// claimed and not yet recorded when Queue.PerDomain is 0: twice
// carrier.DefaultConnections.
const DefaultPerDomain = 2 * carrier.DefaultConnections

// DefaultGiveUpAfter is the age after which a deferred item is bounced
// when Queue.GiveUpAfter is 0, as RFC 5321 section 4.5.4.1 suggests.
const DefaultGiveUpAfter = 5 * 24 * time.Hour

// scanFactor bounds the due items one Claim reads to scanFactor times
// max, so a backlog of one domain larger than that, at its PerDomain
// cap, can hold other domains back until some of it is recorded.
const scanFactor = 8

// Queue is a carrier.Queue on the carrier_queue table. Its fields are
// read on each call; only DB is required.
type Queue struct {
	DB *sql.DB
	// Lease is how long a claimed item waits for its outcome before a
	// later Claim takes it again; 0 is DefaultLease.
	Lease time.Duration
	// PerDomain caps the items of one Item.Domain claimed and not yet
	// recorded; 0 is DefaultPerDomain, below 0 sets no cap. Two Claims
	// at the same moment may each fill the cap.
	PerDomain int
	// Backoff is the wait after the attempts-th deferral without
	// Outcome.NotBefore; nil doubles from one minute up to one hour and
	// adds up to a tenth at random.
	Backoff func(attempts int) time.Duration
	// GiveUpAfter is the age, from Add, after which a deferral bounces
	// the item with carrier.ReasonExpired; 0 is DefaultGiveUpAfter.
	GiveUpAfter time.Duration
	// OnRecord, when set, runs in the transaction that stores each
	// outcome, after the item's new state and before the commit; an error
	// rolls both back and Record returns it. A deferral from a stale
	// claim, a deferral already stored, or an outcome for an item no
	// longer queued, stores nothing and does not call it.
	OnRecord func(ctx context.Context, tx *sql.Tx, item carrier.Item, out carrier.Outcome) error
	// Now is the queue's clock; nil is the database's now(), so nodes
	// whose clocks differ share one clock for leases, due times and ages.
	// Outcome.NotBefore is a time on the caller's clock either way.
	Now func() time.Time
}

type execer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Add stores item, due now, and returns it with the ID the queue gave it.
func (q *Queue) Add(ctx context.Context, item carrier.Item) (carrier.Item, error) {
	return q.add(ctx, q.DB, item)
}

// AddTx stores item in tx, so it is queued only if tx commits.
func (q *Queue) AddTx(ctx context.Context, tx *sql.Tx, item carrier.Item) (carrier.Item, error) {
	return q.add(ctx, tx, item)
}

func (q *Queue) add(ctx context.Context, db execer, item carrier.Item) (carrier.Item, error) {
	to, err := json.Marshal(append([]string{}, item.Message.To...))
	if err != nil {
		return carrier.Item{}, fmt.Errorf("sqlqueue: add: %w", err)
	}
	var id int64
	err = db.QueryRowContext(ctx, `
INSERT INTO carrier_queue (domain, mail_from, recipients, raw, force, next_attempt_at, created_at)
VALUES ($1, $2, ARRAY(SELECT jsonb_array_elements_text($3::jsonb)), $4, $5, coalesce($6::timestamptz, now()), coalesce($6::timestamptz, now()))
RETURNING id`,
		item.Domain, item.Message.From, string(to), item.Message.Raw, item.Force, q.now()).Scan(&id)
	if err != nil {
		return carrier.Item{}, fmt.Errorf("sqlqueue: add: %w", err)
	}
	item.ID, item.Claim = strconv.FormatInt(id, 10), ""
	return item, nil
}

// Claim hands out up to max due items, oldest due first, each under a new
// Item.Claim, skipping a domain with PerDomain items in flight. An item
// whose lease ran out is due again.
func (q *Queue) Claim(ctx context.Context, max int) ([]carrier.Item, error) {
	if max <= 0 {
		return nil, nil
	}
	rows, err := q.DB.QueryContext(ctx, `
WITH clock AS (
	SELECT coalesce($1::timestamptz, now()) AS now
), busy AS (
	SELECT domain, count(*) AS n FROM carrier_queue
	WHERE state = 'sending' AND next_attempt_at > (SELECT now FROM clock)
	GROUP BY domain
), due AS (
	SELECT id, domain, next_attempt_at FROM carrier_queue
	WHERE next_attempt_at <= (SELECT now FROM clock)
	ORDER BY next_attempt_at, id
	LIMIT $3
	FOR UPDATE SKIP LOCKED
), ranked AS (
	SELECT due.id, due.next_attempt_at, row_number() OVER (PARTITION BY due.domain ORDER BY due.next_attempt_at, due.id) + coalesce(busy.n, 0) AS r
	FROM due LEFT JOIN busy ON busy.domain = due.domain
), picked AS (
	SELECT id FROM ranked WHERE $4 <= 0 OR r <= $4
	ORDER BY next_attempt_at, id
	LIMIT $2
)
UPDATE carrier_queue c
SET state = 'sending', claims = c.claims + 1, next_attempt_at = (SELECT now FROM clock) + $5 * interval '1 microsecond'
FROM picked WHERE c.id = picked.id
RETURNING c.id, c.domain, c.mail_from, array_to_json(c.recipients)::text, c.raw, c.force, c.claims`,
		q.now(), max, max*scanFactor, q.perDomain(), q.lease().Microseconds())
	if err != nil {
		return nil, fmt.Errorf("sqlqueue: claim: %w", err)
	}
	defer rows.Close()
	var items []carrier.Item
	for rows.Next() {
		var (
			it         carrier.Item
			id, claims int64
			to         string
		)
		if err := rows.Scan(&id, &it.Domain, &it.Message.From, &to, &it.Message.Raw, &it.Force, &claims); err != nil {
			return nil, fmt.Errorf("sqlqueue: claim: %w", err)
		}
		if err := json.Unmarshal([]byte(to), &it.Message.To); err != nil {
			return nil, fmt.Errorf("sqlqueue: claim: recipients of %d: %w", id, err)
		}
		it.ID, it.Claim = strconv.FormatInt(id, 10), strconv.FormatInt(claims, 10)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlqueue: claim: %w", err)
	}
	return items, nil
}

// Record stores out for item in one transaction: a delivery or a bounce
// deletes the item; a deferral makes it due again at Outcome.NotBefore,
// else after Backoff, or bounces it with carrier.ReasonExpired once it is
// older than GiveUpAfter. A deferral under a claim the item no longer has,
// or under one whose deferral is already stored, changes nothing, and an
// outcome for an item no longer queued is ignored, so the same outcome
// may arrive twice.
func (q *Queue) Record(ctx context.Context, item carrier.Item, out carrier.Outcome) error {
	id, err := strconv.ParseInt(item.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("sqlqueue: record: item ID %q: %w", item.ID, err)
	}
	tx, err := q.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlqueue: record: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var (
		claims   int64
		attempts int
		created  time.Time
		state    string
		now      time.Time
	)
	err = tx.QueryRowContext(ctx, `SELECT claims, attempts, created_at, state, coalesce($2::timestamptz, now()) FROM carrier_queue WHERE id = $1 FOR UPDATE`, id, q.now()).
		Scan(&claims, &attempts, &created, &state, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sqlqueue: record: %w", err)
	}
	if out.Status == carrier.StatusDeferred {
		if item.Claim != strconv.FormatInt(claims, 10) || state != "sending" {
			return nil
		}
		if now.Sub(created) >= q.giveUpAfter() {
			out.Status, out.Reason, out.NotBefore = carrier.StatusBounced, carrier.ReasonExpired, time.Time{}
		}
	}
	if out.Status == carrier.StatusDeferred {
		attempts++
		due := out.NotBefore
		if due.IsZero() {
			due = now.Add(q.backoff(attempts))
		}
		var last sql.NullString
		if out.Err != nil {
			last = sql.NullString{String: out.Err.Error(), Valid: true}
		}
		_, err = tx.ExecContext(ctx, `
UPDATE carrier_queue
SET state = 'queued', attempts = $2, next_attempt_at = $3, last_reason = $4, last_error = $5
WHERE id = $1`, id, attempts, due, string(out.Reason), last)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM carrier_queue WHERE id = $1`, id)
	}
	if err != nil {
		return fmt.Errorf("sqlqueue: record: %w", err)
	}
	if q.OnRecord != nil {
		if err := q.OnRecord(ctx, tx, item, out); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlqueue: record: %w", err)
	}
	return nil
}

// now is Now as a query argument, or NULL for the database's clock.
func (q *Queue) now() sql.NullTime {
	if q.Now != nil {
		return sql.NullTime{Time: q.Now(), Valid: true}
	}
	return sql.NullTime{}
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

func (q *Queue) giveUpAfter() time.Duration {
	if q.GiveUpAfter > 0 {
		return q.GiveUpAfter
	}
	return DefaultGiveUpAfter
}

func (q *Queue) backoff(attempts int) time.Duration {
	if q.Backoff != nil {
		return q.Backoff(attempts)
	}
	d := min(time.Minute<<min(max(attempts, 1)-1, 6), time.Hour)
	return d + rand.N(d/10)
}
