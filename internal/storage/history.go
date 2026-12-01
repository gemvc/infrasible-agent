package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// HistorySummary holds min/avg/max across the queried history window.
type HistorySummary struct {
	Min float64 `json:"min"`
	Avg float64 `json:"avg"`
	Max float64 `json:"max"`
}

// HistoryPoint is one time bucket derived from committed SQLite aggregates.
// Missing metrics remain nil so unobserved intervals are never fabricated as zero.
type HistoryPoint struct {
	PeriodStartMS     int64    `json:"period_start_ms"`
	ResolutionSeconds int64    `json:"resolution_seconds"`
	ExpectedSlots     int64    `json:"expected_slots"`
	ObservedSlots     int64    `json:"observed_slots"`
	CPUPct            *float64 `json:"cpu_pct,omitempty"`
	CPUMaxPct         *float64 `json:"cpu_max_pct,omitempty"`
	MemPct            *float64 `json:"mem_pct,omitempty"`
	MemMaxPct         *float64 `json:"mem_max_pct,omitempty"`
	MemUsedBytes      *uint64  `json:"mem_used_bytes,omitempty"`
	MemTotalBytes     *uint64  `json:"mem_total_bytes,omitempty"`
	DiskPct           *float64 `json:"disk_pct,omitempty"`
	DiskUsedBytes     *uint64  `json:"disk_used_bytes,omitempty"`
	DiskTotalBytes    *uint64  `json:"disk_total_bytes,omitempty"`
	RXBytesPerSec     *float64 `json:"rx_bps,omitempty"`
	TXBytesPerSec     *float64 `json:"tx_bps,omitempty"`
	Load1             *float64 `json:"load1,omitempty"`
	Load5             *float64 `json:"load5,omitempty"`
	Load15            *float64 `json:"load15,omitempty"`
}

// HistoryResult is the JSON envelope returned by `infrasible-agent history`.
type HistoryResult struct {
	AgentID           string          `json:"agent_id"`
	Range             string          `json:"range"`
	FromMS            int64           `json:"from_ms"`
	ToMS              int64           `json:"to_ms"`
	ResolutionSeconds int64           `json:"resolution_seconds"`
	Points            []HistoryPoint  `json:"points"`
	CPU               *HistorySummary `json:"cpu,omitempty"`
	Memory            *HistorySummary `json:"memory,omitempty"`
	Disk              *HistorySummary `json:"disk,omitempty"`
	NetRX             *HistorySummary `json:"net_rx,omitempty"`
	NetTX             *HistorySummary `json:"net_tx,omitempty"`
}

// ParseHistoryRange maps a range token to (window duration, bucket resolution in seconds, normalized token).
func ParseHistoryRange(raw string) (time.Duration, int64, string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "15m":
		return 15 * time.Minute, 60, "15m", nil
	case "1h":
		return time.Hour, 60, "1h", nil
	case "6h":
		return 6 * time.Hour, 900, "6h", nil
	case "", "24h":
		return 24 * time.Hour, 900, "24h", nil
	case "7d":
		return 7 * 24 * time.Hour, 900, "7d", nil
	case "30d":
		return 30 * 24 * time.Hour, 3600, "30d", nil
	default:
		return 0, 0, "", fmt.Errorf("unsupported history range %q (allowed: 15m, 1h, 6h, 24h, 7d, 30d)", raw)
	}
}

type aggRow struct {
	resolutionSec int64
	periodStartMS int64
	expectedSlots int64
	observedSlots int64
	summary       map[string]Statistic
}

type historyBucket struct {
	periodStartMS int64
	resolutionSec int64
	expectedSlots int64
	observedSlots int64
	summary       map[string]Statistic
}

// History queries committed aggregates in [now-range, now) and rolls them up into
// range-appropriate buckets while preserving true observed extrema and gaps.
func (s *Store) History(ctx context.Context, rangeKey string, now time.Time) (HistoryResult, error) {
	if s == nil || s.db == nil {
		return HistoryResult{}, errors.New("agent storage not ready")
	}
	dur, bucketSec, normRange, err := ParseHistoryRange(rangeKey)
	if err != nil {
		return HistoryResult{}, err
	}
	toMS := now.UTC().UnixMilli()
	fromMS := now.UTC().Add(-dur).UnixMilli()
	out := HistoryResult{
		AgentID:           s.id,
		Range:             normRange,
		FromMS:            fromMS,
		ToMS:              toMS,
		ResolutionSeconds: bucketSec,
		Points:            []HistoryPoint{},
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT resolution_seconds, period_start_ms, expected_slots, observed_slots, summary_json
		FROM aggregates
		WHERE period_start_ms + (resolution_seconds * 1000) > ? AND period_start_ms < ?
		ORDER BY period_start_ms ASC, resolution_seconds DESC`,
		fromMS, toMS,
	)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	var loaded []aggRow
	quartersPresent := map[int64]bool{}
	for rows.Next() {
		var r aggRow
		var rawSummary string
		if err := rows.Scan(&r.resolutionSec, &r.periodStartMS, &r.expectedSlots, &r.observedSlots, &rawSummary); err != nil {
			return out, err
		}
		if err := json.Unmarshal([]byte(rawSummary), &r.summary); err != nil {
			return out, fmt.Errorf("decode aggregate summary at %d: %w", r.periodStartMS, err)
		}
		if r.resolutionSec == 900 {
			quartersPresent[r.periodStartMS] = true
		}
		loaded = append(loaded, r)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// Group into output buckets, deduplicating any 60s row whose enclosing 900s quarter exists.
	bucketMap := map[int64]*historyBucket{}
	bucketKeys := []int64{}
	for _, r := range loaded {
		if r.resolutionSec == 60 && quartersPresent[aligned(r.periodStartMS, 900000)] {
			continue
		}
		bStart := r.periodStartMS
		bRes := r.resolutionSec
		bExpected := r.expectedSlots
		if bucketSec > r.resolutionSec {
			bStart = aligned(r.periodStartMS, bucketSec*1000)
			bRes = bucketSec
			bExpected = bucketSec
		}
		b, ok := bucketMap[bStart]
		if !ok {
			b = &historyBucket{
				periodStartMS: bStart,
				resolutionSec: bRes,
				expectedSlots: bExpected,
				summary:       map[string]Statistic{},
			}
			bucketMap[bStart] = b
			bucketKeys = append(bucketKeys, bStart)
		}
		b.observedSlots += r.observedSlots
		if b.observedSlots > b.expectedSlots {
			b.observedSlots = b.expectedSlots
		}
		for k, st := range r.summary {
			dst := b.summary[k]
			merge(&dst, st)
			b.summary[k] = dst
		}
	}
	sort.Slice(bucketKeys, func(i, j int) bool { return bucketKeys[i] < bucketKeys[j] })

	var cpuAcc, memAcc, diskAcc, rxAcc, txAcc summaryAccum
	out.Points = make([]HistoryPoint, 0, len(bucketKeys))
	for _, k := range bucketKeys {
		b := bucketMap[k]
		pt := bucketToHistoryPoint(b)
		out.Points = append(out.Points, pt)

		if st, ok := b.summary["cpu.total_pct"]; ok && st.Count > 0 {
			cpuAcc.addStat(st)
		}
		if pt.MemPct != nil {
			maxV := *pt.MemPct
			if pt.MemMaxPct != nil && *pt.MemMaxPct > maxV {
				maxV = *pt.MemMaxPct
			}
			memAcc.addPoint(*pt.MemPct, *pt.MemPct, maxV)
		}
		if pt.DiskPct != nil {
			diskAcc.addPoint(*pt.DiskPct, *pt.DiskPct, *pt.DiskPct)
		}
		if pt.RXBytesPerSec != nil {
			rxAcc.addPoint(*pt.RXBytesPerSec, *pt.RXBytesPerSec, *pt.RXBytesPerSec)
		}
		if pt.TXBytesPerSec != nil {
			txAcc.addPoint(*pt.TXBytesPerSec, *pt.TXBytesPerSec, *pt.TXBytesPerSec)
		}
	}

	out.CPU = cpuAcc.finish()
	out.Memory = memAcc.finish()
	out.Disk = diskAcc.finish()
	out.NetRX = rxAcc.finish()
	out.NetTX = txAcc.finish()
	return out, nil
}

func bucketToHistoryPoint(b *historyBucket) HistoryPoint {
	pt := HistoryPoint{
		PeriodStartMS:     b.periodStartMS,
		ResolutionSeconds: b.resolutionSec,
		ExpectedSlots:     b.expectedSlots,
		ObservedSlots:     b.observedSlots,
	}

	// CPU
	if st, ok := b.summary["cpu.total_pct"]; ok && st.Count > 0 {
		avg := clampPct(st.Sum / float64(st.Count))
		peak := clampPct(st.Max)
		pt.CPUPct = &avg
		pt.CPUMaxPct = &peak
	}

	// Memory
	if tot, okT := b.summary["memory.total"]; okT && tot.Count > 0 {
		totalAvg := tot.Sum / float64(tot.Count)
		if avail, okA := b.summary["memory.available"]; okA && avail.Count > 0 && totalAvg > 0 {
			availAvg := avail.Sum / float64(avail.Count)
			usedAvg := math.Max(0, totalAvg-availAvg)
			pct := clampPct(usedAvg * 100 / totalAvg)
			peakUsed := math.Max(0, tot.Max-avail.Min)
			peakPct := clampPct(peakUsed * 100 / totalAvg)
			uUsed := uint64(math.Round(usedAvg))
			uTot := uint64(math.Round(totalAvg))
			pt.MemPct = &pct
			pt.MemMaxPct = &peakPct
			pt.MemUsedBytes = &uUsed
			pt.MemTotalBytes = &uTot
		}
	}

	// Filesystem (prefer root "/", else first sorted mount)
	if diskTot, diskAvail, ok := selectFilesystemStats(b.summary); ok {
		totalAvg := diskTot.Sum / float64(diskTot.Count)
		availAvg := diskAvail.Sum / float64(diskAvail.Count)
		if totalAvg > 0 {
			usedAvg := math.Max(0, totalAvg-availAvg)
			pct := clampPct(usedAvg * 100 / totalAvg)
			uUsed := uint64(math.Round(usedAvg))
			uTot := uint64(math.Round(totalAvg))
			pt.DiskPct = &pct
			pt.DiskUsedBytes = &uUsed
			pt.DiskTotalBytes = &uTot
		}
	}

	// Network (sum of non-loopback interfaces)
	var rxSum, txSum float64
	var hasRX, hasTX bool
	for k, st := range b.summary {
		if st.Count <= 0 || !strings.HasPrefix(k, "network.") {
			continue
		}
		rest := strings.TrimPrefix(k, "network.")
		if strings.HasSuffix(rest, ".rx") {
			iface := strings.TrimSuffix(rest, ".rx")
			if iface != "" && iface != "lo" {
				rxSum += st.Sum / float64(st.Count)
				hasRX = true
			}
		} else if strings.HasSuffix(rest, ".tx") {
			iface := strings.TrimSuffix(rest, ".tx")
			if iface != "" && iface != "lo" {
				txSum += st.Sum / float64(st.Count)
				hasTX = true
			}
		}
	}
	if hasRX {
		v := math.Max(0, rxSum)
		pt.RXBytesPerSec = &v
	}
	if hasTX {
		v := math.Max(0, txSum)
		pt.TXBytesPerSec = &v
	}

	// Load
	if st, ok := b.summary["load.one"]; ok && st.Count > 0 {
		v := st.Sum / float64(st.Count)
		pt.Load1 = &v
	}
	if st, ok := b.summary["load.five"]; ok && st.Count > 0 {
		v := st.Sum / float64(st.Count)
		pt.Load5 = &v
	}
	if st, ok := b.summary["load.fifteen"]; ok && st.Count > 0 {
		v := st.Sum / float64(st.Count)
		pt.Load15 = &v
	}

	return pt
}

func selectFilesystemStats(summary map[string]Statistic) (Statistic, Statistic, bool) {
	if tot, okT := summary["filesystem./.total"]; okT && tot.Count > 0 {
		if avail, okA := summary["filesystem./.available"]; okA && avail.Count > 0 {
			return tot, avail, true
		}
	}
	var mounts []string
	for k, st := range summary {
		if st.Count <= 0 || !strings.HasPrefix(k, "filesystem.") || !strings.HasSuffix(k, ".total") {
			continue
		}
		mount := strings.TrimSuffix(strings.TrimPrefix(k, "filesystem."), ".total")
		if avail, ok := summary["filesystem."+mount+".available"]; ok && avail.Count > 0 {
			mounts = append(mounts, mount)
		}
	}
	if len(mounts) == 0 {
		return Statistic{}, Statistic{}, false
	}
	sort.Strings(mounts)
	m := mounts[0]
	return summary["filesystem."+m+".total"], summary["filesystem."+m+".available"], true
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

type summaryAccum struct {
	count int64
	sum   float64
	minV  float64
	maxV  float64
}

func (a *summaryAccum) addStat(st Statistic) {
	if st.Count <= 0 || math.IsNaN(st.Sum) || math.IsInf(st.Sum, 0) {
		return
	}
	if a.count == 0 || st.Min < a.minV {
		a.minV = st.Min
	}
	if a.count == 0 || st.Max > a.maxV {
		a.maxV = st.Max
	}
	a.sum += st.Sum
	a.count += st.Count
}

func (a *summaryAccum) addPoint(minV, avgV, maxV float64) {
	if math.IsNaN(avgV) || math.IsInf(avgV, 0) {
		return
	}
	if a.count == 0 || minV < a.minV {
		a.minV = minV
	}
	if a.count == 0 || maxV > a.maxV {
		a.maxV = maxV
	}
	a.sum += avgV
	a.count++
}

func (a *summaryAccum) finish() *HistorySummary {
	if a.count == 0 {
		return nil
	}
	return &HistorySummary{
		Min: a.minV,
		Avg: a.sum / float64(a.count),
		Max: a.maxV,
	}
}
