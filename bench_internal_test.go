package carrier

import (
	"testing"
	"time"
)

func BenchmarkTake(b *testing.B) {
	var tat time.Time
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		now = now.Add(time.Millisecond)
		take(&tat, now, 500)
	}
}
