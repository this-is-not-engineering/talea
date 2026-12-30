package db

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The metrics of events.md, "Metrics", as Prometheus text. They live here
// because every package that counts one may import db, and the order of the
// packages (quality.md) allows no new one. No label holds a name of a
// repository, an account, a ref or a path.

// Metric is one name with its series.
type Metric struct {
	name, kind string
	labels     []string
	limits     []float64 // of a histogram

	mu     sync.Mutex
	series map[string]*series // by the label text, without braces
}

type series struct {
	value float64  // of a counter or a gauge; the sum of a histogram
	count uint64   // of a histogram
	upTo  []uint64 // for each limit
}

var metrics []*Metric

func metric(name, kind string, limits []float64, labels ...string) *Metric {
	m := &Metric{name: name, kind: kind, labels: labels, limits: limits, series: map[string]*series{}}
	metrics = append(metrics, m)
	return m
}

func counter(name string, labels ...string) *Metric { return metric(name, "counter", nil, labels...) }
func gauge(name string, labels ...string) *Metric   { return metric(name, "gauge", nil, labels...) }
func histogram(name string, labels ...string) *Metric {
	return metric(name, "histogram", []float64{0.001, 0.005, 0.02, 0.1, 0.5, 2, 10, 60}, labels...)
}

// The metrics of step 2 and of follows; those of checks are in
// metrics_checks.go. Not here: tal_scanned_rows.
var (
	ObjectBad         = counter("tal_object_bad_total")
	Requests          = counter("tal_requests_total", "op", "via", "code")
	RequestSeconds    = histogram("tal_request_seconds", "op", "via")
	RequestBytes      = counter("tal_request_bytes_total", "via", "direction")
	AuthFailures      = counter("tal_auth_failures_total", "via")
	Moves             = counter("tal_moves_total", "via", "result")
	MoveSeconds       = histogram("tal_move_seconds", "phase")
	Changesets        = counter("tal_changesets_total", "event")
	EventOldestHeld   = gauge("tal_event_oldest_held_seconds")
	RemovalOldest     = gauge("tal_removal_oldest_seconds")
	EventHeldRepos    = gauge("tal_event_held_repos")
	WaitingCalls      = gauge("tal_waiting_calls", "op")
	GitProcesses      = gauge("tal_git_processes", "service")
	GitCPUSeconds     = counter("tal_git_cpu_seconds_total", "service")
	GitRefused        = counter("tal_git_refused_total", "reason")
	DBWaitSeconds     = histogram("tal_db_wait_seconds")
	StoreBytes        = gauge("tal_store_bytes", "kind")
	DiskFreeBytes     = gauge("tal_disk_free_bytes")
	JobLateSeconds    = gauge("tal_job_late_seconds", "kind")
	JobFailures       = counter("tal_job_failures_total", "kind")
	ForwardFailures   = counter("tal_forward_failures_total", "call")
	VerifyFaults      = gauge("tal_verify_faults", "rule")
	ProcessCPUSeconds = counter("tal_process_cpu_seconds_total")
	HeapBytes         = gauge("tal_heap_bytes")
	Goroutines        = gauge("tal_goroutines")
	BuildInfo         = gauge("tal_build_info", "version", "git_version")
	Follows           = gauge("tal_follows", "direction", "state")
	FollowOldest      = gauge("tal_follow_oldest_seconds", "direction")
)

// at gives the series of these label values. m.mu is held.
func (m *Metric) at(values []string) *series {
	if len(values) != len(m.labels) {
		panic("metrics: wrong number of labels of " + m.name)
	}
	pairs := make([]string, len(values))
	for i, v := range values {
		pairs[i] = m.labels[i] + "=" + strconv.Quote(v)
	}
	key := strings.Join(pairs, ",")
	s := m.series[key]
	if s == nil {
		s = &series{upTo: make([]uint64, len(m.limits))}
		m.series[key] = s
	}
	return s
}

// Add raises a counter, or moves a gauge.
func (m *Metric) Add(v float64, labels ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.at(labels).value += v
}

// Set is the value of a gauge, or of a counter that is read from elsewhere.
func (m *Metric) Set(v float64, labels ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.at(labels).value = v
}

// Reset drops all series, before a gauge is measured anew.
func (m *Metric) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.series)
}

// Observe puts one value into a histogram.
func (m *Metric) Observe(v float64, labels ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.at(labels)
	s.value += v
	s.count++
	for i, limit := range m.limits {
		if v <= limit {
			s.upTo[i]++
		}
	}
}

// Since observes the seconds that passed since start.
func (m *Metric) Since(start time.Time, labels ...string) {
	m.Observe(time.Since(start).Seconds(), labels...)
}

// WriteMetrics writes every metric in the text format 0.0.4.
func WriteMetrics(w io.Writer) {
	number := func(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
	braces := func(labels ...string) string {
		s := strings.Join(slices.DeleteFunc(labels, func(l string) bool { return l == "" }), ",")
		if s == "" {
			return ""
		}
		return "{" + s + "}"
	}
	for _, m := range slices.SortedFunc(slices.Values(metrics), func(a, b *Metric) int { return cmp.Compare(a.name, b.name) }) {
		m.mu.Lock()
		fmt.Fprintf(w, "# TYPE %s %s\n", m.name, m.kind)
		for _, key := range slices.Sorted(maps.Keys(m.series)) {
			s := m.series[key]
			if m.kind != "histogram" {
				fmt.Fprintf(w, "%s%s %s\n", m.name, braces(key), number(s.value))
				continue
			}
			for i, limit := range m.limits {
				fmt.Fprintf(w, "%s_bucket%s %d\n", m.name, braces(key, `le="`+number(limit)+`"`), s.upTo[i])
			}
			fmt.Fprintf(w, "%s_bucket%s %d\n", m.name, braces(key, `le="+Inf"`), s.count)
			fmt.Fprintf(w, "%s_sum%s %s\n%s_count%s %d\n", m.name, braces(key), number(s.value), m.name, braces(key), s.count)
		}
		m.mu.Unlock()
	}
}
