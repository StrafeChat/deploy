package main

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Phases of a run. Every sample is attributed to the phase that was current when it was
// taken, so the same metric can be compared before, during and after a fault.
const (
	phRamp = iota
	phSteady
	phFault
	phRecovery
	phTeardown // closing sockets, final presence check, cleanup: not part of the measurement
	phCount
)

var phaseNames = [phCount]string{"ramp", "steady", "fault", "recovery", "teardown"}

var curPhase atomic.Int32

func phase() int { return int(curPhase.Load()) }

// A log-bucketed latency histogram: ~5% resolution from 1 microsecond up, lock-free.
const (
	histBuckets = 420
	histBase    = 1.05
)

type hist struct {
	n       atomic.Int64
	sumUs   atomic.Int64
	maxUs   atomic.Int64
	buckets [histBuckets]atomic.Int64
}

func (h *hist) add(d time.Duration) {
	us := d.Microseconds()
	if us < 1 {
		us = 1
	}
	b := int(math.Log(float64(us)) / math.Log(histBase))
	if b >= histBuckets {
		b = histBuckets - 1
	}
	h.buckets[b].Add(1)
	h.n.Add(1)
	h.sumUs.Add(us)
	for {
		m := h.maxUs.Load()
		if us <= m || h.maxUs.CompareAndSwap(m, us) {
			break
		}
	}
}

func (h *hist) quantileMs(q float64) float64 {
	n := h.n.Load()
	if n == 0 {
		return 0
	}
	target := int64(math.Ceil(q * float64(n)))
	var acc int64
	for i := 0; i < histBuckets; i++ {
		acc += h.buckets[i].Load()
		if acc >= target {
			// upper edge of the bucket
			return math.Pow(histBase, float64(i+1)) / 1000
		}
	}
	return float64(h.maxUs.Load()) / 1000
}

// LatencySummary is what ends up in the results file.
type LatencySummary struct {
	Count  int64   `json:"count"`
	MeanMs float64 `json:"mean_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	P99Ms  float64 `json:"p99_ms"`
	MaxMs  float64 `json:"max_ms"`
}

func (h *hist) summary() LatencySummary {
	n := h.n.Load()
	if n == 0 {
		return LatencySummary{}
	}
	return LatencySummary{
		Count:  n,
		MeanMs: float64(h.sumUs.Load()) / float64(n) / 1000,
		P50Ms:  h.quantileMs(0.50),
		P95Ms:  h.quantileMs(0.95),
		P99Ms:  h.quantileMs(0.99),
		MaxMs:  float64(h.maxUs.Load()) / 1000,
	}
}

// metric: a latency histogram and outcome counters per phase.
type metric struct {
	lat    [phCount]hist
	ok     [phCount]atomic.Int64 // 2xx
	c4xx   [phCount]atomic.Int64 // 4xx other than 429
	c429   [phCount]atomic.Int64
	c5xx   [phCount]atomic.Int64
	neterr [phCount]atomic.Int64 // no HTTP response at all (refused, reset, timeout)
}

type registry struct {
	mu sync.Mutex
	m  map[string]*metric
}

var reg = &registry{m: map[string]*metric{}}

func get(name string) *metric {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	m := reg.m[name]
	if m == nil {
		m = &metric{}
		reg.m[name] = m
	}
	return m
}

// observeHTTP records one request. status 0 means no response.
func observeHTTP(name string, status int, d time.Duration) {
	m := get(name)
	p := phase()
	switch {
	case status == 0:
		m.neterr[p].Add(1)
	case status == 429:
		m.c429[p].Add(1)
	case status >= 500:
		m.c5xx[p].Add(1)
		m.lat[p].add(d)
	case status >= 400:
		m.c4xx[p].Add(1)
		m.lat[p].add(d)
	default:
		m.ok[p].Add(1)
		m.lat[p].add(d)
	}
}

// observeLatency records a non-HTTP latency (delivery, reconnect).
func observeLatency(name string, d time.Duration) { get(name).lat[phase()].add(d) }

type MetricSummary struct {
	Latency  LatencySummary `json:"latency"`
	OK       int64          `json:"ok,omitempty"`
	Err4xx   int64          `json:"err_4xx,omitempty"`
	Err429   int64          `json:"err_429,omitempty"`
	Err5xx   int64          `json:"err_5xx,omitempty"`
	NetError int64          `json:"net_errors,omitempty"`
	// ErrorRate is (5xx + net errors) / all attempts. 4xx and 429 are the harness's or the
	// server's deliberate refusals, reported separately.
	ErrorRate float64 `json:"error_rate"`
}

func summarize(m *metric, p int) MetricSummary {
	s := MetricSummary{
		Latency:  m.lat[p].summary(),
		OK:       m.ok[p].Load(),
		Err4xx:   m.c4xx[p].Load(),
		Err429:   m.c429[p].Load(),
		Err5xx:   m.c5xx[p].Load(),
		NetError: m.neterr[p].Load(),
	}
	total := s.OK + s.Err4xx + s.Err429 + s.Err5xx + s.NetError
	if total > 0 {
		s.ErrorRate = float64(s.Err5xx+s.NetError) / float64(total)
	}
	return s
}

func sortedNames() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	out := make([]string, 0, len(reg.m))
	for k := range reg.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// plain counters per phase
type counter [phCount]atomic.Int64

func (c *counter) inc()            { c[phase()].Add(1) }
func (c *counter) add(n int)       { c[phase()].Add(int64(n)) }
func (c *counter) get(p int) int64 { return c[p].Load() }

func (c *counter) total() int64 {
	var n int64
	for i := range c {
		n += c[i].Load()
	}
	return n
}

func (m *metric) totalOK() (n int64) {
	for i := range m.ok {
		n += m.ok[i].Load()
	}
	return
}

func (m *metric) totalErr() (n int64) {
	for i := range m.c5xx {
		n += m.c5xx[i].Load() + m.neterr[i].Load()
	}
	return
}
