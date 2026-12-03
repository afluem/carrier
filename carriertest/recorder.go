package carriertest

import (
	"sync"

	"github.com/afluem/carrier"
)

// Recorder keeps the transitions it is handed; its Add is an
// Engine.OnTransition.
type Recorder struct {
	mu   sync.Mutex
	list []carrier.Transition
}

// Add records t.
func (r *Recorder) Add(t carrier.Transition) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, t)
}

// All returns the transitions recorded, in order.
func (r *Recorder) All() []carrier.Transition {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]carrier.Transition(nil), r.list...)
}
