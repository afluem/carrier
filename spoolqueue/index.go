package spoolqueue

import (
	"cmp"
	"container/heap"
	"strings"
	"time"
)

// domain is the index of one recipient domain: its items free to claim,
// earliest due first, and how many of its items are in flight, claimed
// under a live lease or being written by Record.
type domain struct {
	name     string
	ready    readyHeap
	inflight int
	at       int
}

func newEntry(id string, m meta) *entry {
	return &entry{id: id, meta: m, at: -1, leaseAt: -1}
}

// domainOf returns the index of name, creating it.
func (q *Queue) domainOf(name string) *domain {
	d, ok := q.domains[name]
	if !ok {
		d = &domain{name: name, at: -1}
		q.domains[name] = d
	}
	return d
}

// place puts e where its state says, held under q.mu: counted in flight
// while leased or writing, else in its domain's ready heap until gone.
func (q *Queue) place(e *entry) {
	d := q.domainOf(e.meta.Domain)
	busy := e.leaseAt >= 0 || e.writing
	if busy != e.counted {
		e.counted = busy
		if busy {
			d.inflight++
		} else {
			d.inflight--
		}
	}
	switch want := !busy && !e.gone; {
	case want && e.at < 0:
		heap.Push(&d.ready, e)
	case want:
		heap.Fix(&d.ready, e.at)
	case e.at >= 0:
		heap.Remove(&d.ready, e.at)
	}
	q.placeDomain(d)
}

// placeDomain keeps d in the domain heap while it has an item free to
// claim, and forgets it once it has none and none in flight.
func (q *Queue) placeDomain(d *domain) {
	switch {
	case d.ready.Len() > 0 && d.at < 0:
		heap.Push(&q.heads, d)
	case d.ready.Len() > 0:
		heap.Fix(&q.heads, d.at)
	case d.at >= 0:
		heap.Remove(&q.heads, d.at)
	}
	if d.ready.Len() == 0 && d.inflight == 0 {
		delete(q.domains, d.name)
	}
}

// hold claims e until at.
func (q *Queue) hold(e *entry, at time.Time) {
	e.until = at
	if e.leaseAt < 0 {
		heap.Push(&q.leases, e)
	} else {
		heap.Fix(&q.leases, e.leaseAt)
	}
	q.place(e)
}

// unlease ends e's lease; e.until keeps its value, so a deferral from the
// claim still counts until another claim takes the item.
func (q *Queue) unlease(e *entry) {
	if e.leaseAt >= 0 {
		heap.Remove(&q.leases, e.leaseAt)
	}
	q.place(e)
}

// drop takes e out of the queue.
func (q *Queue) drop(e *entry) {
	e.gone, e.writing = true, false
	if e.leaseAt >= 0 {
		heap.Remove(&q.leases, e.leaseAt)
	}
	q.place(e)
	delete(q.items, e.id)
}

// expire ends the leases that ran out by now.
func (q *Queue) expire(now time.Time) {
	for len(q.leases) > 0 && !q.leases[0].until.After(now) {
		q.unlease(q.leases[0])
	}
}

func before(a, b *entry) bool {
	return cmp.Or(a.meta.Due.Compare(b.meta.Due), a.meta.Created.Compare(b.meta.Created), strings.Compare(a.id, b.id)) < 0
}

type readyHeap []*entry

func (h readyHeap) Len() int           { return len(h) }
func (h readyHeap) Less(i, j int) bool { return before(h[i], h[j]) }
func (h readyHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].at, h[j].at = i, j
}
func (h *readyHeap) Push(x any) {
	e := x.(*entry)
	e.at = len(*h)
	*h = append(*h, e)
}
func (h *readyHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	e.at = -1
	return e
}

type headHeap []*domain

func (h headHeap) Len() int           { return len(h) }
func (h headHeap) Less(i, j int) bool { return before(h[i].ready[0], h[j].ready[0]) }
func (h headHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].at, h[j].at = i, j
}
func (h *headHeap) Push(x any) {
	d := x.(*domain)
	d.at = len(*h)
	*h = append(*h, d)
}
func (h *headHeap) Pop() any {
	old := *h
	d := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	d.at = -1
	return d
}

type leaseHeap []*entry

func (h leaseHeap) Len() int           { return len(h) }
func (h leaseHeap) Less(i, j int) bool { return h[i].until.Before(h[j].until) }
func (h leaseHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].leaseAt, h[j].leaseAt = i, j
}
func (h *leaseHeap) Push(x any) {
	e := x.(*entry)
	e.leaseAt = len(*h)
	*h = append(*h, e)
}
func (h *leaseHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	e.leaseAt = -1
	return e
}
