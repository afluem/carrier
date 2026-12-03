package queuetest_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/queuetest"
)

type entry struct {
	item    carrier.Item
	due     time.Time
	claimed bool
	done    bool
	claims  int
	claim   string
}

type memory struct {
	mu      sync.Mutex
	entries []*entry
}

func (m *memory) add(_ context.Context, it carrier.Item) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it.ID = fmt.Sprint(len(m.entries))
	m.entries = append(m.entries, &entry{item: it, due: time.Now()})
	return it.ID, nil
}

func (m *memory) Claim(_ context.Context, n int) ([]carrier.Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []carrier.Item
	for _, e := range m.entries {
		if len(out) == n {
			break
		}
		if !e.claimed && !e.done && !e.due.After(time.Now()) {
			e.claimed = true
			e.claims++
			e.claim = fmt.Sprint(e.claims)
			it := e.item
			it.Claim = e.claim
			out = append(out, it)
		}
	}
	return out, nil
}

func (m *memory) Record(_ context.Context, it carrier.Item, out carrier.Outcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.item.ID != it.ID {
			continue
		}
		if e.done || (out.Status == carrier.StatusDeferred && it.Claim != e.claim) {
			return nil
		}
		e.claimed = false
		e.done = out.Status != carrier.StatusDeferred
		e.due = out.NotBefore
		return nil
	}
	return fmt.Errorf("no item %s", it.ID)
}

func (m *memory) expire(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.item.ID == id {
			e.claimed, e.claim = false, ""
			return nil
		}
	}
	return fmt.Errorf("no item %s", id)
}

func TestMemory(t *testing.T) {
	queuetest.Run(t, func(*testing.T) queuetest.Harness {
		m := &memory{}
		return queuetest.Harness{Queue: m, Add: m.add, Expire: m.expire}
	})
}
