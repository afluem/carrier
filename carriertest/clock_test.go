package carriertest_test

import (
	"testing"
	"time"

	"github.com/afluem/carrier/carriertest"
)

func TestClockFiresWhenDue(t *testing.T) {
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	c := carriertest.NewClock(start)
	ch := c.After(time.Hour)
	c.Add(30 * time.Minute)
	select {
	case <-ch:
		t.Fatal("After(1h) fired after 30 minutes")
	default:
	}
	if c.Waiting() != 1 {
		t.Fatalf("waiting %d, want 1", c.Waiting())
	}
	c.Add(30 * time.Minute)
	select {
	case at := <-ch:
		if !at.Equal(start.Add(time.Hour)) {
			t.Errorf("fired at %s, want %s", at, start.Add(time.Hour))
		}
	default:
		t.Fatal("After(1h) did not fire after an hour")
	}
	if c.Waiting() != 0 || !c.Now().Equal(start.Add(time.Hour)) {
		t.Errorf("waiting %d at %s, want none at %s", c.Waiting(), c.Now(), start.Add(time.Hour))
	}
	select {
	case <-c.After(0):
	default:
		t.Error("After(0) did not fire at once")
	}
}
