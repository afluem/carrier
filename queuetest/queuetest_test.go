package queuetest_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/memqueue"
	"github.com/afluem/carrier/queuetest"
)

const mutantEnv = "QUEUETEST_MUTANT"

var mutants = []struct {
	kind  string
	fails []string
}{
	{"overclaims", []string{"at_most_max"}},
	{"hands-out-twice", []string{"at_most_max", "claimed_once"}},
	{"loses-the-body", []string{"round_trip"}},
	{"revives-final", []string{"delivered_ends", "bounced_ends"}},
	{"not-idempotent", []string{"recorded_twice"}},
	{"retries-early", []string{"deferred_waits_for_NotBefore"}},
	{"never-retries", []string{"deferred_due_again"}},
	{"no-fencing", []string{"a_stale_claim's_deferral"}},
}

var failed = regexp.MustCompile(`--- FAIL: TestRunOnMutant/(\S+)`)

func TestRunCatchesBrokenQueues(t *testing.T) {
	if os.Getenv(mutantEnv) != "" {
		t.Skip("running as a mutant")
	}
	run := func(t *testing.T, kind string) ([]string, string, error) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunOnMutant$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), mutantEnv+"="+kind)
		out, err := cmd.CombinedOutput()
		var subtests []string
		for _, m := range failed.FindAllStringSubmatch(string(out), -1) {
			subtests = append(subtests, m[1])
		}
		return subtests, string(out), err
	}
	t.Run("control", func(t *testing.T) {
		t.Parallel()
		got, out, err := run(t, "none")
		if err != nil || len(got) != 0 {
			t.Fatalf("the unchanged memqueue failed %v (%v):\n%s", got, err, out)
		}
	})
	for _, m := range mutants {
		t.Run(m.kind, func(t *testing.T) {
			t.Parallel()
			got, out, err := run(t, m.kind)
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("the suite passed a queue that %s (%v):\n%s", m.kind, err, out)
			}
			for _, want := range m.fails {
				if !slices.Contains(got, want) {
					t.Errorf("%s did not fail; failed: %v", want, got)
				}
			}
		})
	}
}

func TestRunOnMutant(t *testing.T) {
	kind := os.Getenv(mutantEnv)
	if kind == "" {
		t.Skip("run by TestRunCatchesBrokenQueues")
	}
	queuetest.Run(t, func(*testing.T) queuetest.Harness {
		var mu sync.Mutex
		var offset time.Duration
		q := &memqueue.Queue{PerDomain: -1, Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return time.Now().Add(offset)
		}}
		return queuetest.Harness{
			Queue: &mutant{q: q, kind: kind, claimed: map[string]carrier.Item{}, again: map[string]bool{}, final: map[string]bool{}},
			Add:   func(_ context.Context, it carrier.Item) (string, error) { return q.Add(it).ID, nil },
			Expire: func(context.Context, string) error {
				mu.Lock()
				defer mu.Unlock()
				offset += memqueue.DefaultLease + time.Second
				return nil
			},
		}
	})
}

type mutant struct {
	q    *memqueue.Queue
	kind string

	mu      sync.Mutex
	claimed map[string]carrier.Item
	again   map[string]bool
	final   map[string]bool
}

func (m *mutant) Claim(ctx context.Context, max int) ([]carrier.Item, error) {
	if m.kind == "overclaims" {
		max++
	}
	got, err := m.q.Claim(ctx, max)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.kind == "hands-out-twice" {
		for id, it := range m.claimed {
			if len(got) >= max {
				break
			}
			if !m.again[id] && !slices.ContainsFunc(got, func(x carrier.Item) bool { return x.ID == id }) {
				m.again[id] = true
				got = append(got, it)
			}
		}
	}
	for i := range got {
		if m.kind == "loses-the-body" {
			got[i].Message.Raw = nil
		}
		m.claimed[got[i].ID] = got[i]
	}
	return got, err
}

func (m *mutant) Record(ctx context.Context, it carrier.Item, out carrier.Outcome) error {
	m.mu.Lock()
	final := out.Status != carrier.StatusDeferred
	switch m.kind {
	case "revives-final":
		if final {
			out = carrier.Outcome{Status: carrier.StatusDeferred, Err: out.Err, NotBefore: time.Now().Add(-time.Minute)}
		}
	case "not-idempotent":
		if final && m.final[it.ID] {
			m.mu.Unlock()
			return errors.New("outcome already recorded")
		}
		m.final[it.ID] = m.final[it.ID] || final
	case "retries-early":
		if !final {
			out.NotBefore = time.Now().Add(-time.Second)
		}
	case "never-retries":
		if !final {
			out.Status = carrier.StatusBounced
		}
	case "no-fencing":
		it.Claim = m.claimed[it.ID].Claim
	}
	m.mu.Unlock()
	return m.q.Record(ctx, it, out)
}
