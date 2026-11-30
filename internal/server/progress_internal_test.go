package server

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

func TestEstimatePercent(t *testing.T) {
	for _, c := range []struct {
		files, prevFiles, scanned, prevBytes uint64
		want                                 int
		ok                                   bool
	}{
		{4, 10, 0, 0, 40, true},        // agent before 0.44: files only
		{4, 10, 800, 1000, 60, true},   // average of 40% and 80%
		{12, 10, 500, 1000, 75, true},  // more files than before: size still counts
		{12, 10, 1200, 1000, 0, false}, // both past the previous backup
		{0, 10, 0, 1000, 0, false},     // nothing yet
		{9, 10, 990, 1000, 94, true},   // average 94.5 → 94
		{10, 10, 999, 1000, 99, true},  // never 100 before the end
		{3, 0, 300, 0, 0, false},       // no previous backup
	} {
		got, ok := estimatePercent(c.files, c.prevFiles, c.scanned, c.prevBytes)
		if got != c.want || ok != c.ok {
			t.Errorf("%+v: got %d %v", c, got, ok)
		}
	}
}

// The speed is measured over the last few minutes of reports, from the same
// agent only, and needs at least 20 seconds of them.
func TestProgressRate(t *testing.T) {
	var p liveProgress
	t0 := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	report := func(agent int64, done uint64, at time.Duration) {
		p.set(agent, []api.RunProgress{{RunID: 6, Done: done, Total: 1000 << 20}}, t0.Add(at))
	}
	report(1, 0, 0)
	report(1, 50<<20, 10*time.Second)
	if x, _ := p.snapshot(1, 6); x.known {
		t.Fatalf("rate after 10 s: %d", x.rate)
	}
	report(1, 120<<20, 30*time.Second)
	if x, _ := p.snapshot(1, 6); !x.known || x.rate != 4<<20 {
		t.Fatalf("rate: %d, want 4 MiB/s", x.rate)
	}
	// Samples older than the window are left out: 12 MiB/s over the last 3 minutes.
	report(1, 120<<20+2160<<20, 210*time.Second)
	if x, _ := p.snapshot(1, 6); x.rate != 12<<20 {
		t.Fatalf("rate over the window: %d, want 12 MiB/s", x.rate)
	}
	if _, ok := p.snapshot(2, 6); ok {
		t.Fatal("another agent's run is shown")
	}
	// Going back (the run started again) starts the history again.
	report(1, 10<<20, 220*time.Second)
	if x, _ := p.snapshot(1, 6); x.known {
		t.Fatalf("rate after going back: %d", x.rate)
	}
}

// However often an agent reports, a run keeps a bounded history, one
// sample per few seconds; a known speed can be 0.
func TestProgressSamplesBounded(t *testing.T) {
	var p liveProgress
	t0 := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	many := make([]api.RunProgress, 5000)
	for i := range many {
		many[i] = api.RunProgress{RunID: 7, Done: uint64(i)}
	}
	for i := range 2000 {
		p.set(1, many, t0.Add(time.Duration(i)*time.Second))
	}
	if n := len(p.m[7].samples); n > maxSamples {
		t.Fatalf("%d samples, at most %d", n, maxSamples)
	}
	if len(p.m) != 1 {
		t.Fatalf("%d entries", len(p.m))
	}
	// Nothing went forward for minutes: a known speed of 0.
	if x, _ := p.snapshot(1, 7); !x.known || x.rate != 0 {
		t.Fatalf("stalled run: known %v rate %d", x.known, x.rate)
	}
}

// Reports a few seconds apart give the speed of their own times and counts;
// a poll with many reports of one run still leaves room for the others.
func TestProgressCloseReports(t *testing.T) {
	var p liveProgress
	t0 := time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)
	for _, r := range []struct {
		at   time.Duration
		done uint64
	}{{0, 0}, {20 * time.Second, 100 << 20}, {24 * time.Second, 200 << 20}} {
		p.set(1, []api.RunProgress{{RunID: 8, Done: r.done}}, t0.Add(r.at))
	}
	if x, _ := p.snapshot(1, 8); !x.known || x.rate != (200<<20)/24 {
		t.Fatalf("rate %d, want %d", x.rate, (200<<20)/24)
	}
	list := make([]api.RunProgress, 100)
	for i := range list {
		list[i] = api.RunProgress{RunID: 9, Done: uint64(i)}
	}
	list = append(list, api.RunProgress{RunID: 10, Done: 5})
	p.set(1, list, t0)
	if x, ok := p.snapshot(1, 10); !ok || x.Done != 5 {
		t.Fatal("the second run of a long poll was dropped")
	}
	if x, _ := p.snapshot(1, 9); x.Done != 99 {
		t.Fatalf("run 9: %d, want its last report", x.Done)
	}
}
