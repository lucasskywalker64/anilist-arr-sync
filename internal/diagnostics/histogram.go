package diagnostics

import "slices"

const reservoirCap = 128

// Reservoir computes bounded-memory p50/p95/max latency summaries in milliseconds
// without heap allocations on record.
type Reservoir struct {
	samples [reservoirCap]int64
	count   int64
	max     int64
	idx     int
	filled  int
}

// Add records a single latency observation in milliseconds (clamped >= 0).
func (r *Reservoir) Add(ms int64) {
	if ms < 0 {
		ms = 0
	}
	r.samples[r.idx] = ms
	r.idx = (r.idx + 1) % reservoirCap
	if r.filled < reservoirCap {
		r.filled++
	}
	r.count++
	if ms > r.max {
		r.max = ms
	}
}

// Summary returns the current count, p50, p95, and exact observed max.
func (r *Reservoir) Summary() LatencySummary {
	if r.count == 0 || r.filled == 0 {
		return LatencySummary{}
	}
	var buf [reservoirCap]int64
	n := r.filled
	copy(buf[:n], r.samples[:n])
	slices.Sort(buf[:n])
	p50 := percentileSorted(buf[:n], 50)
	p95 := percentileSorted(buf[:n], 95)
	return LatencySummary{
		Count: r.count,
		P50:   p50,
		P95:   p95,
		Max:   r.max,
	}
}

// Reset clears the reservoir for a new measurement window.
func (r *Reservoir) Reset() {
	r.count = 0
	r.max = 0
	r.idx = 0
	r.filled = 0
}

// SnapshotAndReset returns the current summary and resets the reservoir.
func (r *Reservoir) SnapshotAndReset() LatencySummary {
	s := r.Summary()
	r.Reset()
	return s
}

func percentileSorted(sorted []int64, pct int) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	// Nearest-rank percentile index (0-based): ceil(pct/100 * n) - 1.
	rank := (pct*n + 99) / 100
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1]
}
