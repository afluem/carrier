package carrier_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afluem/carrier"
	"github.com/afluem/carrier/carriertest"
)

func TestSnapshotRestoresPause(t *testing.T) {
	var mu sync.Mutex
	throttle := true
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			mu.Lock()
			defer mu.Unlock()
			if throttle && strings.HasPrefix(line, "RCPT") {
				return "421 4.7.28 unusual rate from your IP address"
			}
			return ""
		}
	})
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 10 }
	e.Deliver(t.Context(), items(1, "example.com")[0])
	o, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 1, Reason: "warm-up", Actor: "operator", Until: clk.Now().Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(e.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var states carrier.Snapshot
	if err := json.Unmarshal(raw, &states); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	throttle = false
	mu.Unlock()

	var rec carriertest.Recorder
	next := engine(mx, &memQueue{})
	next.Now, next.OnTransition = clk.Now, rec.Add
	next.Rate = e.Rate
	mustRestore(t, next, states)
	p := path(t, next)
	if p.State != carrier.StatePaused || p.Limit != 1 || !near(p.Rate, 5) || p.Last.Rule != "gmail-rate" || len(p.Overrides) != 1 || p.Overrides[0].ID != o.ID {
		t.Fatalf("restored path %+v, want the pause, halved rate and override", p)
	}
	if got := rec.All(); len(got) != 0 {
		t.Errorf("transitions on restore %+v, want none", got)
	}
	if out := next.Deliver(t.Context(), items(1, "example.com")[0]); !errors.Is(out.Err, carrier.ErrPaused) || mx.Connections() != 1 {
		t.Errorf("outcome %+v, want the restored pause to hold", out)
	}
	clk.Add(10*time.Minute + carrier.RampInterval)
	if p := path(t, next); p.State != carrier.StateRamping || !near(p.Rate, 6.25) || p.Limit != 1 {
		t.Errorf("path %+v, want the ramp to go on from the snapshot", p)
	}
}

func TestRestoreDropsBadOverrides(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	notes := mustRestore(t, e, carrier.Snapshot{
		Version: carrier.SnapshotVersion,
		Paths:   []carrier.PathState{{Provider: "mx.example.com", Limit: -3, Clean: -1, Rate: -1}},
		Overrides: []carrier.Override{
			{ID: "ended", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(-time.Minute)},
			{ID: "too-long", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(carrier.MaxOverride + time.Minute)},
			{ID: "no-reason", Pause: true, Until: clk.Now().Add(time.Hour)},
			{ID: "nan", Rate: math.NaN(), Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)},
			{ID: "under-the-floor", Rate: 1e-12, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)},
			{ID: "kept", Key: "k", Provider: "mx.example.com", Connections: 2, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)},
			{ID: "same-key", Key: "k", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)},
			{ID: "same-key, ended", Key: "k", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(-time.Hour)},
			{ID: "unkeyed", Rate: 1, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)},
			{ID: "unkeyed too", Rate: 2, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)},
		},
	})
	s := e.Snapshot()
	if len(s.Paths) != 1 || s.Paths[0].Limit != 0 || s.Paths[0].Clean != 0 || s.Paths[0].Rate != 0 || len(s.Overrides) != 3 || s.Overrides[0].ID != "kept" || s.Overrides[2].ID != "unkeyed too" {
		t.Fatalf("snapshot %+v, want negatives zeroed and only the valid override", s)
	}
	if p := path(t, e); p.Limit != 2 || p.State != carrier.StateRamping {
		t.Errorf("path %+v, want a new path held at 2 by the override", p)
	}
	var kinds []string
	for _, n := range notes {
		kinds = append(kinds, string(n.Kind)+" "+n.Override)
	}
	want := []string{"override-dropped ended", "override-dropped too-long", "override-dropped no-reason",
		"override-dropped nan", "override-dropped under-the-floor", "override-dropped same-key", "override-dropped same-key, ended", "limit-reset ", "rate-reset "}
	if !slices.Equal(kinds, want) || notes[7].Provider != "mx.example.com" || !strings.Contains(notes[5].Reason, "key") || !strings.Contains(notes[6].Reason, "end within") {
		t.Errorf("notes %q, want %q, each with its path or override and a reason", kinds, want)
	}
}

func TestRestoreClampsAPause(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	last := clk.Now().Add(carrier.MaxSignalPause)
	notes := mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{
		{Provider: "mx.example.com", Limit: 1, SignalUntil: clk.Now().Add(2400 * time.Hour)},
		{Provider: "mx.example.org", Limit: 1, SignalUntil: last},
	}})
	ps := e.Paths()
	if !ps[0].Until.Equal(last) || !ps[1].Until.Equal(last) {
		t.Errorf("pauses until %s and %s, want both at %s", ps[0].Until, ps[1].Until, last)
	}
	if len(notes) != 1 || notes[0].Kind != carrier.NotePauseClamped || notes[0].Provider != "mx.example.com" {
		t.Errorf("notes %+v, want the 100-day pause clamped", notes)
	}
	if carrier.MaxSignalPause != 2*time.Hour {
		t.Errorf("MaxSignalPause %s, want the longest rule pause, 2h", carrier.MaxSignalPause)
	}
}

func TestRestoreRefusesAnotherVersion(t *testing.T) {
	e := engine(carriertest.NewMX(t), &memQueue{})
	for _, v := range []int{0, carrier.SnapshotVersion + 1} {
		s := carrier.Snapshot{Version: v, Paths: []carrier.PathState{{Provider: "mx.example.com", Limit: 1}},
			Overrides: []carrier.Override{{ID: "o", Pause: true, Reason: "x", Until: time.Now().Add(time.Hour)}}}
		if _, err := e.Restore(s); !errors.Is(err, carrier.ErrSnapshotVersion) {
			t.Errorf("version %d: %v, want ErrSnapshotVersion", v, err)
		}
	}
	if len(e.Paths()) != 0 || len(e.Overrides()) != 0 {
		t.Errorf("paths %+v, overrides %+v after refused snapshots, want none", e.Paths(), e.Overrides())
	}
}

func TestSnapshotCarriesVersionAndTime(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	if s := e.Snapshot(); s.Version != carrier.SnapshotVersion || !s.At.Equal(clk.Now()) {
		t.Errorf("snapshot version %d at %s, want %d at %s", s.Version, s.At, carrier.SnapshotVersion, clk.Now())
	}
}

func TestSnapshotOrder(t *testing.T) {
	e := engine(carriertest.NewMX(t), &memQueue{})
	b, a := netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.1")
	mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{{Source: b, Provider: "a"}, {Source: a, Provider: "z"}, {Source: a, Provider: "b"}}})
	s := e.Snapshot().Paths
	if len(s) != 3 || s[0].Source != a || s[0].Provider != "b" || s[1].Provider != "z" || s[2].Source != b {
		t.Errorf("snapshot %+v, want ordered by source then provider", s)
	}
}

func TestRestoreKeepsCleanCount(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Deliver(t.Context(), items(1, "example.com")[0])
	var rec carriertest.Recorder
	e.OnTransition = rec.Add
	mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{{Provider: "mx.example.com", Limit: 2, Clean: 1}}})
	if p := path(t, e); p.Limit != 2 {
		t.Fatalf("path %+v, want the restored limit", p)
	}
	e.Deliver(t.Context(), items(1, "example.com")[0])
	tr := rec.All()
	if p := path(t, e); p.Limit != 3 || len(tr) != 1 || tr[0].OldLimit != 2 || tr[0].NewLimit != 3 {
		t.Errorf("path %+v, transitions %+v; want one rise from 2 to 3, none from the restore itself", p, tr)
	}
}

func TestSnapshotCarriesCleanCount(t *testing.T) {
	mx := carriertest.NewMX(t)
	e := engine(mx, &memQueue{})
	e.Deliver(t.Context(), items(1, "example.com")[0])
	if s := e.Snapshot().Paths; len(s) != 1 || s[0].Limit != carrier.InitialConnections || s[0].Clean != 1 {
		t.Errorf("snapshot %+v, want limit %d with one clean delivery", s, carrier.InitialConnections)
	}
}

func TestRestoreStartsANonFiniteRateAtTheCeiling(t *testing.T) {
	for _, rate := range []float64{math.NaN(), math.Inf(1)} {
		e := engine(carriertest.NewMX(t), &memQueue{})
		e.Rate = func(netip.Addr, string) float64 { return 10 }
		mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{{Provider: "mx.example.com", Rate: rate}}})
		if _, err := json.Marshal(e.Snapshot()); err != nil {
			t.Fatalf("rate %v: the snapshot does not marshal: %v", rate, err)
		}
		if p := path(t, e); p.Rate != 10 {
			t.Errorf("rate %v restored as %v, want the ceiling 10", rate, p.Rate)
		}
	}
}

func mustRestore(t *testing.T, e *carrier.Engine, s carrier.Snapshot) []carrier.RestoreNote {
	t.Helper()
	notes, err := e.Restore(s)
	if err != nil {
		t.Fatal(err)
	}
	return notes
}

func TestRestoreResetsANegativeCleanCount(t *testing.T) {
	e := engine(carriertest.NewMX(t), &memQueue{})
	notes := mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{{Provider: "mx.example.com", Limit: 2, Clean: -1}}})
	if len(notes) != 1 || notes[0].Kind != carrier.NoteLimitReset {
		t.Errorf("notes %+v, want the negative clean count reported", notes)
	}
}

func TestRestoreReportsWhatChangedWhileDown(t *testing.T) {
	throttled := false
	mx := carriertest.NewMX(t, func(m *carriertest.MX) {
		m.Reply = func(line string) string {
			if strings.HasPrefix(line, "RCPT") && !throttled {
				throttled = true
				return "421 4.7.28 unusual rate"
			}
			return ""
		}
	})
	clk := newClock()
	e := engine(mx, &memQueue{})
	e.Now = clk.Now
	e.Deliver(t.Context(), items(1, "example.com")[0])
	o, err := e.Override(carrier.Override{Provider: "mx.example.com", Connections: 1, Actor: "operator", Reason: "warm-up", Until: clk.Now().Add(30 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	snap := e.Snapshot()
	snap.Overrides = append(snap.Overrides, carrier.Override{ID: "no-actor", Provider: "mx.example.com", Pause: true, Reason: "x", Until: clk.Now().Add(10 * time.Minute)})

	clk.Add(time.Hour)
	var rec carriertest.Recorder
	next := engine(mx, &memQueue{})
	next.Now, next.OnTransition = clk.Now, rec.Add
	notes := mustRestore(t, next, snap)
	tr := rec.All()
	if len(notes) != 1 || notes[0].Override != "no-actor" || len(tr) != 1 || tr[0].Cause != carrier.CauseOverrideExpired || tr[0].Override != o.ID || tr[0].Actor != "operator" ||
		tr[0].From != carrier.StatePaused || tr[0].To == carrier.StatePaused || !tr[0].At.Equal(clk.Now()) {
		t.Fatalf("notes %+v, transitions %+v; want the expiry, out of the pause, as one transition at restore", notes, tr)
	}
	if p := path(t, next); p.State == carrier.StatePaused || len(rec.All()) != 1 {
		t.Errorf("path %+v, transitions %+v; want nothing more on the next look", p, rec.All())
	}

	clk.Add(-55 * time.Minute)
	var quiet carriertest.Recorder
	again := engine(mx, &memQueue{})
	again.Now, again.OnTransition = clk.Now, quiet.Add
	mustRestore(t, again, snap)
	if tr := quiet.All(); len(tr) != 0 {
		t.Errorf("transitions %+v, want none when nothing changed while down", tr)
	}

	clk.Add(-time.Hour)
	var skewed carriertest.Recorder
	early := engine(mx, &memQueue{})
	early.Now, early.OnTransition = clk.Now, skewed.Add
	mustRestore(t, early, snap)
	path(t, early)
	if tr := skewed.All(); len(tr) != 0 {
		t.Errorf("transitions %+v, want none from a snapshot taken after now", tr)
	}
}

func TestRestoreWithoutATimeEmitsNothing(t *testing.T) {
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{
		{Provider: "mx.example.com", Limit: 1, SignalUntil: clk.Now().Add(-time.Minute), Last: carrier.Signal{Class: carrier.ClassThrottle}},
	}})
	path(t, e)
	if tr := rec.All(); len(tr) != 0 {
		t.Errorf("transitions %+v, want none without Snapshot.At", tr)
	}
}

func TestRestoreFromTheFutureDoesNotRampTheRate(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	e.Rate = func(netip.Addr, string) float64 { return 10 }
	mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, At: clk.Now().Add(time.Hour), Paths: []carrier.PathState{
		{Provider: "mx.example.com", Limit: 1, Rate: 1, RateSince: clk.Now()},
	}})
	if p := path(t, e); !near(p.Rate, 1) {
		t.Errorf("rate %v, want 1: a snapshot taken after now must not step the rate", p.Rate)
	}
}

func TestSnapshotSourceKeepsOneSource(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	until := clk.Now().Add(time.Hour)
	mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{
		{Source: a, Provider: "google", Limit: 2},
		{Source: a, Provider: "yahoo", Limit: 3},
		{Source: b, Provider: "google", Limit: 4},
	}, Overrides: []carrier.Override{
		{ID: "on-a", Source: a, Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: until},
		{ID: "on-b", Source: b, Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: until},
		{ID: "on-all", Provider: "google", Connections: 1, Actor: "operator", Reason: "x", Until: until},
	}})
	s := e.SnapshotSource(a)
	var paths, ids []string
	for _, p := range s.Paths {
		paths = append(paths, fmt.Sprintf("%s %s %d", p.Source, p.Provider, p.Limit))
	}
	for _, o := range s.Overrides {
		ids = append(ids, o.ID)
	}
	if want := []string{"192.0.2.1 google 2", "192.0.2.1 yahoo 3"}; !slices.Equal(paths, want) || !slices.Equal(ids, []string{"on-a"}) ||
		s.Version != carrier.SnapshotVersion || !s.At.Equal(clk.Now()) {
		t.Errorf("snapshot paths %q, overrides %q, at %s; want the source's paths and overrides, at now", paths, ids, s.At)
	}
	if all := e.Snapshot(); len(all.Paths) != 3 || len(all.Overrides) != 3 {
		t.Errorf("snapshot %+v, want every path and override", all)
	}
}

func TestRestoreIntoARunningEngine(t *testing.T) {
	clk := newClock()
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now = clk.Now
	e.Deliver(t.Context(), items(1, "example.com")[0])
	held, err := e.Override(carrier.Override{Key: "k", Provider: "google", Connections: 2, Actor: "sync", Reason: "x", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	a := netip.MustParseAddr("192.0.2.1")
	moved := carrier.Override{ID: "moved", Source: a, Provider: "google", Pause: true, Actor: "operator", Reason: "x", Until: clk.Now().Add(time.Hour)}
	clash := held
	clash.ID = "other"
	notes := mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, Paths: []carrier.PathState{
		{Source: a, Provider: "google", Limit: 1, SignalUntil: clk.Now().Add(10 * time.Minute), Last: carrier.Signal{Class: carrier.ClassThrottle}},
	}, Overrides: []carrier.Override{held, moved, clash, moved}})
	if len(notes) != 1 || notes[0].Override != "other" || !strings.Contains(notes[0].Reason, "in force") {
		t.Errorf("notes %+v, want only the clashing key dropped", notes)
	}
	var ids []string
	for _, o := range e.Overrides() {
		ids = append(ids, o.ID)
	}
	slices.Sort(ids)
	if want := []string{held.ID, "moved"}; !slices.Equal(ids, want) {
		t.Errorf("overrides %q, want %q: the one in force kept and the moved one added", ids, want)
	}
	paths := e.Paths()
	if len(paths) != 2 || paths[0].Source.IsValid() || paths[0].Idle != 1 || paths[1].Source != a || paths[1].State != carrier.StatePaused {
		t.Errorf("paths %+v, want the live path untouched with its session and the moved one paused", paths)
	}
}

func TestRestoreCountsAnOverrideInForceAsHolding(t *testing.T) {
	clk := newClock()
	var rec carriertest.Recorder
	e := engine(carriertest.NewMX(t), &memQueue{})
	e.Now, e.OnTransition = clk.Now, rec.Add
	held, err := e.Override(carrier.Override{Provider: "google", Connections: 1, Actor: "sync", Reason: "x", Until: clk.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	mustRestore(t, e, carrier.Snapshot{Version: carrier.SnapshotVersion, At: clk.Now().Add(-time.Minute), Paths: []carrier.PathState{
		{Source: netip.MustParseAddr("192.0.2.1"), Provider: "google", Limit: 5},
	}, Overrides: []carrier.Override{held}})
	e.Paths()
	if tr := rec.All(); len(tr) != 0 {
		t.Errorf("transitions %+v, want none: the override in force held the path before and after", tr)
	}
}
