// Package spoolqueue is a durable carrier.Queue in a local directory, with
// no database: each item is one file, its state as a JSON line and then
// the message, written with fsync before Add returns, and every outcome is
// on disk before Record returns. One process
// owns a spool at a time; a restart reads it back, and the items that were
// in flight are due again.
//
//	q, err := spoolqueue.Open("/var/spool/carrier")
//	if err != nil {
//		return err
//	}
//	defer q.Close()
//	_, err = q.Add(ctx, carrier.Item{Domain: "example.com", Message: msg})
//	e := &carrier.Engine{Queue: q, Resolver: net.DefaultResolver, Dialer: d}
//	err = e.Run(ctx)
package spoolqueue

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// DefaultGiveUpAfter is the age after which a deferred item is bounced
// when Queue.GiveUpAfter is 0, as RFC 5321 section 4.5.4.1 suggests.
const DefaultGiveUpAfter = 5 * 24 * time.Hour

// FormatVersion is the version of the item files this package writes.
const FormatVersion = 1

// ErrLocked is returned by Open when another Queue, in this process or
// another, holds the spool.
var ErrLocked = errors.New("spoolqueue: the spool is open elsewhere")

// ErrClosed is returned by Add, Claim and Record after Close, and by Add
// on a Queue that Open did not return.
var ErrClosed = errors.New("spoolqueue: closed")

const (
	ext       = ".msg"
	tmpPrefix = "tmp-"
	badExt    = ".corrupt"
	lockName  = "lock"
)

// Queue is a carrier.Queue on a spool directory. Open returns one; its
// fields are read on each call. Claim hands out due items oldest first, at
// most PerDomain of one domain in flight; a claim's lease lives in memory
// only.
type Queue struct {
	// Lease is how long a claimed item waits for its outcome before a
	// later Claim takes it again; 0 is DefaultLease.
	Lease time.Duration
	// PerDomain caps the items of one Item.Domain claimed and not yet
	// recorded; 0 is DefaultPerDomain, below 0 sets no cap.
	PerDomain int
	// Backoff is the wait after the attempts-th deferral without
	// Outcome.NotBefore; nil doubles from one minute up to one hour and
	// adds up to a tenth at random.
	Backoff func(attempts int) time.Duration
	// GiveUpAfter is the age, from Add, after which a deferral bounces
	// the item with carrier.ReasonExpired; 0 is DefaultGiveUpAfter.
	GiveUpAfter time.Duration
	// OnRecord, when set, receives each outcome Record stores, with
	// Record's ctx, once it is
	// on disk, outside the queue's lock; the Engine records items in
	// parallel, so it may run from several goroutines at once. A
	// deferral from a stale claim or for an item not claimed (its deferral
	// already stored), or an outcome for an item no longer queued, stores
	// nothing and does not call it.
	OnRecord func(context.Context, carrier.Item, carrier.Outcome)
	// Now is the queue's clock; nil is time.Now.
	Now func() time.Time

	dir    string
	unlock func() error

	// life is held for reading by Add, Claim and Record while they touch
	// the spool, and for writing by Close, which waits for them before it
	// releases the lock on the directory.
	life sync.RWMutex

	mu      sync.Mutex
	items   map[string]*entry
	domains map[string]*domain
	heads   headHeap
	leases  leaseHeap
	closed  bool
}

type entry struct {
	io      sync.Mutex
	id      string
	meta    meta
	until   time.Time
	claims  int
	writing bool
	gone    bool
	// counted, at and leaseAt are the entry's place in the index: counted
	// in its domain's inflight, its position in the domain's ready heap
	// and in the lease heap, -1 when out of them.
	counted bool
	at      int
	leaseAt int
}

type meta struct {
	Version    int       `json:"version"`
	Domain     string    `json:"domain"`
	From       string    `json:"from"`
	To         []string  `json:"to"`
	Force      bool      `json:"force,omitempty"`
	Created    time.Time `json:"created"`
	Due        time.Time `json:"due"`
	Attempts   int       `json:"attempts"`
	LastReason string    `json:"last_reason,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
}

// Open takes the spool in dir, creating dir when missing, and reads the
// state line of each item. It removes the files a crash left half written
// and renames an unreadable item file with the suffix ".corrupt", out of
// the queue; other files in dir are left alone. Until
// Close, another Open of dir returns ErrLocked: an flock on Linux, macOS
// and the BSDs, which a crash releases; elsewhere a lock file that a crash
// leaves behind, to remove by hand.
func Open(dir string) (*Queue, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("spoolqueue: %w", err)
	}
	unlock, err := lock(filepath.Join(dir, lockName))
	if err != nil {
		return nil, err
	}
	q := &Queue{dir: dir, unlock: unlock, items: map[string]*entry{}, domains: map[string]*domain{}}
	if err := q.load(); err != nil {
		_ = unlock()
		return nil, err
	}
	return q, nil
}

// loadWorkers is how many files Open reads at once. One million items
// open in 115s one by one, 16.5s with 8 readers and 14s with 32, which
// spend three times the system CPU of 8.
const loadWorkers = 8

func (q *Queue) load() error {
	names, err := os.ReadDir(q.dir)
	if err != nil {
		return fmt.Errorf("spoolqueue: %w", err)
	}
	type result struct {
		entries []*entry
		err     error
	}
	work := make(chan string)
	results := make([]result, loadWorkers)
	var failed atomic.Bool
	var wg sync.WaitGroup
	for w := range results {
		wg.Go(func() {
			r := &results[w]
			for name := range work {
				if failed.Load() {
					continue
				}
				e, err := q.loadFile(name)
				switch {
				case err != nil:
					r.err = err
					failed.Store(true)
				case e != nil:
					r.entries = append(r.entries, e)
				}
			}
		})
	}
	for _, d := range names {
		work <- d.Name()
	}
	close(work)
	wg.Wait()
	for _, r := range results {
		if r.err != nil {
			return r.err
		}
	}
	for _, r := range results {
		for _, e := range r.entries {
			q.items[e.id] = e
			q.place(e)
		}
	}
	return syncDir(q.dir)
}

// loadFile reads the item file name for Open: nil for a file that is not
// an item, after removing a temporary file or setting aside an unreadable
// one.
func (q *Queue) loadFile(name string) (*entry, error) {
	if strings.HasPrefix(name, tmpPrefix) {
		if err := os.Remove(q.path(name)); err != nil {
			return nil, fmt.Errorf("spoolqueue: %w", err)
		}
		return nil, nil
	}
	id, ok := strings.CutSuffix(name, ext)
	if !ok {
		return nil, nil
	}
	m, err := q.readMeta(id)
	if err != nil {
		if err := os.Rename(q.path(name), q.path(name+badExt)); err != nil {
			return nil, fmt.Errorf("spoolqueue: %w", err)
		}
		return nil, nil
	}
	return newEntry(id, m), nil
}

func (q *Queue) readMeta(id string) (meta, error) {
	var m meta
	f, err := os.Open(q.path(id + ext))
	if err != nil {
		return m, err
	}
	defer f.Close()
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(line, &m); err != nil {
		return m, err
	}
	if m.Version != FormatVersion {
		return m, fmt.Errorf("format version %d", m.Version)
	}
	return m, nil
}

// Close waits for the Add, Claim and Record calls under way, then
// releases the spool. Items in flight stay on disk and are due again at
// the next Open, which another process may hold from then on, so Add,
// Claim and Record after Close return ErrClosed and touch no file: an
// outcome recorded too late is lost, and its item is delivered again.
func (q *Queue) Close() error {
	q.life.Lock()
	defer q.life.Unlock()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.unlock == nil {
		return nil
	}
	q.closed = true
	return q.unlock()
}

// Len returns how many items are in the queue: due, waiting or claimed.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Add stores item, due now, on disk and returns it with the ID the queue
// gave it. It refuses an item that carrier.Item.Check refuses, with that
// error (carrier.ErrItem), and writes nothing then.
func (q *Queue) Add(_ context.Context, item carrier.Item) (carrier.Item, error) {
	q.life.RLock()
	defer q.life.RUnlock()
	q.mu.Lock()
	closed := q.closed || q.dir == ""
	q.mu.Unlock()
	if closed {
		return carrier.Item{}, ErrClosed
	}
	if err := item.Check(); err != nil {
		return carrier.Item{}, err
	}
	id := newID()
	now := q.now()
	m := meta{
		Version: FormatVersion, Domain: item.Domain, From: item.Message.From,
		To: append([]string{}, item.Message.To...), Force: item.Force, Created: now, Due: now,
	}
	if err := q.writeItem(id, m, item.Message.Raw); err != nil {
		return carrier.Item{}, err
	}
	q.mu.Lock()
	e := newEntry(id, m)
	q.items[id] = e
	q.place(e)
	q.mu.Unlock()
	item.ID, item.Claim = id, ""
	return item, nil
}

// Claim hands out up to max due items, oldest due first, each under a new
// Item.Claim and with its body read from disk, skipping a domain with
// PerDomain items in flight. An item whose file cannot be read is left
// out and named in the error, which comes with the items that could be:
// a missing file takes the item out of the queue, a file without a state
// line is renamed with the suffix ".corrupt", and any other error frees
// the item for a later Claim.
func (q *Queue) Claim(_ context.Context, max int) ([]carrier.Item, error) {
	q.life.RLock()
	defer q.life.RUnlock()
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, ErrClosed
	}
	now := q.now()
	q.expire(now)
	limit := q.perDomain()
	var out []carrier.Item
	var full []*domain
	for len(out) < max && len(q.heads) > 0 {
		d := q.heads[0]
		e := d.ready[0]
		if e.meta.Due.After(now) {
			break
		}
		if limit > 0 && d.inflight >= limit {
			full = append(full, heap.Pop(&q.heads).(*domain))
			continue
		}
		e.claims++
		q.hold(e, now.Add(q.lease()))
		out = append(out, carrier.Item{
			ID: e.id, Domain: e.meta.Domain, Claim: strconv.Itoa(e.claims), Force: e.meta.Force,
			Message: carrier.Message{From: e.meta.From, To: slices.Clone(e.meta.To)},
		})
	}
	for _, d := range full {
		q.placeDomain(d)
	}
	q.mu.Unlock()
	kept := out[:0]
	var errs []error
	for _, it := range out {
		raw, err := q.readRaw(it.ID)
		if err != nil {
			errs = append(errs, q.unreadable(it, err))
			continue
		}
		it.Message.Raw = raw
		kept = append(kept, it)
	}
	return kept, errors.Join(errs...)
}

// unreadable takes item, whose file could not be read, out of its claim:
// a missing file leaves the queue, a file without a state line is
// renamed with the suffix ".corrupt" and leaves it, and any other error
// frees the item for a later Claim.
func (q *Queue) unreadable(it carrier.Item, err error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	e, ok := q.items[it.ID]
	if !ok || strconv.Itoa(e.claims) != it.Claim {
		return nil
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		q.drop(e)
		return fmt.Errorf("spoolqueue: claim %s: the file is gone, the item leaves the queue: %w", it.ID, err)
	case errors.Is(err, errNoStateLine):
		if rerr := os.Rename(q.path(it.ID+ext), q.path(it.ID+ext+badExt)); rerr != nil {
			e.until = time.Time{}
			q.unlease(e)
			return fmt.Errorf("spoolqueue: claim %s: %w; %w", it.ID, err, rerr)
		}
		q.drop(e)
		return fmt.Errorf("spoolqueue: claim %s: renamed %s%s: %w", it.ID, ext, badExt, err)
	}
	e.until = time.Time{}
	q.unlease(e)
	return fmt.Errorf("spoolqueue: claim %s: %w", it.ID, err)
}

var errNoStateLine = errors.New("no state line")

// Record stores out for item on disk: a delivery or a bounce removes the
// item's files; a deferral makes it due again at Outcome.NotBefore, else
// after Backoff, or bounces it with carrier.ReasonExpired once it is older
// than GiveUpAfter. A deferral under a claim the item no longer has, or
// under one whose deferral is already stored, changes nothing, and an
// outcome for an item no longer queued is ignored, so the same outcome
// may arrive twice.
func (q *Queue) Record(ctx context.Context, item carrier.Item, out carrier.Outcome) error {
	q.life.RLock()
	defer q.life.RUnlock()
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return ErrClosed
	}
	e, ok := q.items[item.ID]
	q.mu.Unlock()
	if !ok {
		return nil
	}
	e.io.Lock()
	defer e.io.Unlock()
	q.mu.Lock()
	if e.gone || out.Status == carrier.StatusDeferred && (item.Claim != strconv.Itoa(e.claims) || e.until.IsZero()) {
		q.mu.Unlock()
		return nil
	}
	now := q.now()
	m := e.meta
	if out.Status == carrier.StatusDeferred && now.Sub(m.Created) >= q.giveUpAfter() {
		out.Status, out.Reason, out.NotBefore = carrier.StatusBounced, carrier.ReasonExpired, time.Time{}
	}
	if out.Status == carrier.StatusDeferred {
		m.Attempts++
		m.Due = out.NotBefore
		if m.Due.IsZero() {
			m.Due = now.Add(q.backoff(m.Attempts))
		}
		m.LastReason, m.LastError = string(out.Reason), ""
		if out.Err != nil {
			m.LastError = out.Err.Error()
		}
	}
	e.writing = true
	q.place(e)
	q.mu.Unlock()

	var err error
	if out.Status == carrier.StatusDeferred {
		var raw []byte
		if raw, err = q.readRaw(item.ID); err == nil {
			err = q.writeItem(item.ID, m, raw)
		}
	} else {
		err = q.remove(item.ID)
	}

	q.mu.Lock()
	e.writing = false
	switch {
	case err != nil:
		q.place(e)
	case out.Status == carrier.StatusDeferred:
		e.meta, e.until = m, time.Time{}
		q.unlease(e)
	default:
		q.drop(e)
	}
	q.mu.Unlock()
	if err != nil {
		return err
	}
	if q.OnRecord != nil {
		q.OnRecord(ctx, item, out)
	}
	return nil
}

func (q *Queue) remove(id string) error {
	if err := os.Remove(q.path(id + ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("spoolqueue: %w", err)
	}
	return syncDir(q.dir)
}

func (q *Queue) readRaw(id string) ([]byte, error) {
	b, err := os.ReadFile(q.path(id + ext))
	if err != nil {
		return nil, err
	}
	_, raw, ok := bytes.Cut(b, []byte("\n"))
	if !ok {
		return nil, errNoStateLine
	}
	return raw, nil
}

func (q *Queue) writeItem(id string, m meta, raw []byte) error {
	line, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("spoolqueue: %w", err)
	}
	f, err := os.CreateTemp(q.dir, tmpPrefix+"*")
	if err != nil {
		return fmt.Errorf("spoolqueue: %w", err)
	}
	tmp := f.Name()
	w := bufio.NewWriter(f)
	_, _ = w.Write(line)
	_ = w.WriteByte('\n')
	_, _ = w.Write(raw)
	err = w.Flush()
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, q.path(id+ext))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("spoolqueue: %w", err)
	}
	return syncDir(q.dir)
}

func (q *Queue) path(name string) string { return filepath.Join(q.dir, name) }

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("spoolqueue: %w", err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("spoolqueue: %w", err)
	}
	return nil
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + hex.EncodeToString(b[:])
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
	return d + mrand.N(d/10)
}
