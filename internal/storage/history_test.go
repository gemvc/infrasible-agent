package storage

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/gemvc/infrasible-agent/internal/collector"
)

func TestParseHistoryRange(t *testing.T) {
	cases := []struct {
		in      string
		wantDur time.Duration
		wantRes int64
		wantKey string
		wantErr bool
	}{
		{"15m", 15 * time.Minute, 60, "15m", false},
		{"1h", time.Hour, 60, "1h", false},
		{"6h", 6 * time.Hour, 900, "6h", false},
		{"24h", 24 * time.Hour, 900, "24h", false},
		{"", 24 * time.Hour, 900, "24h", false},
		{"7d", 7 * 24 * time.Hour, 900, "7d", false},
		{"30d", 30 * 24 * time.Hour, 3600, "30d", false},
		{"90d", 0, 0, "", true},
		{"bogus", 0, 0, "", true},
	}
	for _, tc := range cases {
		dur, res, key, err := ParseHistoryRange(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseHistoryRange(%q) expected error, got nil", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseHistoryRange(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if dur != tc.wantDur || res != tc.wantRes || key != tc.wantKey {
			t.Errorf("ParseHistoryRange(%q) = (%v,%d,%q), want (%v,%d,%q)", tc.in, dur, res, key, tc.wantDur, tc.wantRes, tc.wantKey)
		}
	}
}

func TestHistoryEmptyStore(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	res, err := s.History(context.Background(), "24h", now)
	if err != nil {
		t.Fatal(err)
	}
	if res.AgentID != s.AgentID() || res.Range != "24h" || res.ResolutionSeconds != 900 {
		t.Fatalf("unexpected header: %+v", res)
	}
	if res.Points == nil || len(res.Points) != 0 {
		t.Fatalf("expected non-nil empty points, got %#v", res.Points)
	}
	if res.CPU != nil || res.Memory != nil || res.Disk != nil || res.NetRX != nil || res.NetTX != nil {
		t.Fatalf("expected nil summaries on empty store, got %+v", res)
	}
}

func makeFrame(at time.Time, cpuPct float64, memAvail uint64, rxEth0, txEth0 float64) collector.Frame {
	ms := at.UTC().UnixMilli()
	return collector.Frame{
		ObservedAtMS: ms,
		ElapsedMS:    1000,
		Metrics: map[string]collector.Observation{
			"cpu": {
				MeasuredAtMS: ms, Unit: "percent", Status: "valid",
				Value: map[string]any{"total_pct": cpuPct, "user_pct": cpuPct * 0.7, "system_pct": cpuPct * 0.3, "iowait_pct": 0.0},
			},
			"memory": {
				MeasuredAtMS: ms, Unit: "bytes", Status: "valid",
				Value: map[string]any{"total": float64(1000), "available": float64(memAvail)},
			},
			"filesystem": {
				MeasuredAtMS: ms, Unit: "bytes", Status: "valid",
				Value: map[string]any{"/": map[string]any{"total": float64(10000), "available": float64(4000)}},
			},
			"network": {
				MeasuredAtMS: ms, Unit: "bytes_per_second", Status: "valid",
				Value: map[string]any{
					"lo":   map[string]any{"rx": 99999.0, "tx": 99999.0},
					"eth0": map[string]any{"rx": rxEth0, "tx": txEth0},
				},
			},
			"load": {
				MeasuredAtMS: ms, Unit: "load", Status: "valid",
				Value: map[string]any{"one": 1.5, "five": 1.2, "fifteen": 0.9},
			},
		},
	}
}

func approx(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestHistoryDailyWeeklyMonthlyRollups(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Create two 15-minute quarters inside the same UTC hour (10:00 and 10:15)
	// and a third quarter 10 days earlier (for 30d monthly view only).
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldQ := base.Add(-10 * 24 * time.Hour)

	samples := []collector.Frame{
		makeFrame(oldQ.Add(10*time.Second), 20.0, 500, 1000, 500),
		makeFrame(base.Add(10*time.Second), 30.0, 400, 2000, 1000),
		makeFrame(base.Add(20*time.Second), 90.0, 200, 4000, 2000),
		makeFrame(base.Add(15*time.Minute+10*time.Second), 40.0, 600, 3000, 1500),
	}
	for _, f := range samples {
		if err := s.Save(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	now := base.Add(2 * time.Hour)
	if err := s.Finalize(ctx, now); err != nil {
		t.Fatal(err)
	}

	// Daily (24h): should see the 2 recent 900s quarters (10:00 and 10:15), excluding 10-day-old quarter.
	res24h, err := s.History(ctx, "24h", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res24h.Points) != 2 {
		t.Fatalf("24h points = %d, want 2", len(res24h.Points))
	}
	p0 := res24h.Points[0]
	if p0.CPUPct == nil || !approx(*p0.CPUPct, 60.0, 0.01) {
		t.Fatalf("p0 cpu avg = %v, want 60", p0.CPUPct)
	}
	if p0.CPUMaxPct == nil || !approx(*p0.CPUMaxPct, 90.0, 0.01) {
		t.Fatalf("p0 cpu peak = %v, want 90", p0.CPUMaxPct)
	}
	// Memory: total=1000, avail avg=300 => used=70%, min avail=200 => peak=80%
	if p0.MemPct == nil || !approx(*p0.MemPct, 70.0, 0.01) {
		t.Fatalf("p0 mem avg = %v, want 70", p0.MemPct)
	}
	if p0.MemMaxPct == nil || !approx(*p0.MemMaxPct, 80.0, 0.01) {
		t.Fatalf("p0 mem peak = %v, want 80", p0.MemMaxPct)
	}
	// Disk: total=10000, avail=4000 => 60%
	if p0.DiskPct == nil || !approx(*p0.DiskPct, 60.0, 0.01) {
		t.Fatalf("p0 disk = %v, want 60", p0.DiskPct)
	}
	// Network: loopback ignored, eth0 avg rx = (2000+4000)/2 = 3000
	if p0.RXBytesPerSec == nil || !approx(*p0.RXBytesPerSec, 3000.0, 0.01) {
		t.Fatalf("p0 rx = %v, want 3000 (loopback must be ignored)", p0.RXBytesPerSec)
	}
	if res24h.CPU == nil || !approx(res24h.CPU.Min, 30.0, 0.01) || !approx(res24h.CPU.Max, 90.0, 0.01) {
		t.Fatalf("24h cpu summary = %+v, want min=30 max=90", res24h.CPU)
	}

	// Monthly (30d): rolls the two quarters in hour 10:00 into ONE 3600s bucket + 1 bucket for 10 days ago.
	res30d, err := s.History(ctx, "30d", now)
	if err != nil {
		t.Fatal(err)
	}
	if res30d.ResolutionSeconds != 3600 {
		t.Fatalf("30d resolution = %d, want 3600", res30d.ResolutionSeconds)
	}
	if len(res30d.Points) != 2 {
		t.Fatalf("30d points = %d, want 2 (10d-ago hour + merged 10:00 hour)", len(res30d.Points))
	}
	merged := res30d.Points[1]
	// Weighted CPU avg across 3 samples (30, 90, 40) = 160/3 = 53.333...
	if merged.CPUPct == nil || !approx(*merged.CPUPct, 160.0/3.0, 0.05) {
		t.Fatalf("30d merged cpu avg = %v, want 53.33", merged.CPUPct)
	}
	// Peak 90% must survive 1-hour rollup!
	if merged.CPUMaxPct == nil || !approx(*merged.CPUMaxPct, 90.0, 0.01) {
		t.Fatalf("30d merged cpu peak = %v, want 90", merged.CPUMaxPct)
	}
}
