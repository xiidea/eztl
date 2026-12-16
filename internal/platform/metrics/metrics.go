// Package metrics is a tiny dependency-free Prometheus text exporter for the
// handful of engine metrics we need. It implements engine.Observer.
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

type series struct {
	name, help, kind string
	mu               sync.Mutex
	values           map[string]float64 // key: rendered label set
}

func newSeries(name, help, kind string) *series {
	return &series{name: name, help: help, kind: kind, values: map[string]float64{}}
}

func (s *series) add(labels string, v float64) {
	s.mu.Lock()
	s.values[labels] += v
	s.mu.Unlock()
}

func (s *series) write(w io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", s.name, s.help, s.name, s.kind)
	keys := make([]string, 0, len(s.values))
	for k := range s.values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s%s %g\n", s.name, k, s.values[k])
	}
}

func labels(kv ...string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s=%q", kv[i], kv[i+1])
	}
	b.WriteByte('}')
	return b.String()
}

// Metrics holds the engine series.
type Metrics struct {
	runsStarted  *series
	runsFinished *series
	runSeconds   *series
	activeRuns   *series
	contended    *series
	recordsIn    *series
	recordsOut   *series
	batches      *series
	all          []*series
}

// New creates the metric set.
func New() *Metrics {
	m := &Metrics{
		runsStarted:  newSeries("etl_runs_started_total", "Runs started on this replica.", "counter"),
		runsFinished: newSeries("etl_runs_finished_total", "Runs finished on this replica, by status.", "counter"),
		runSeconds:   newSeries("etl_run_duration_seconds_total", "Cumulative run wall time.", "counter"),
		activeRuns:   newSeries("etl_active_runs", "Runs currently executing on this replica.", "gauge"),
		contended:    newSeries("etl_lease_contended_total", "Slot attempts skipped because another replica held the lease.", "counter"),
		recordsIn:    newSeries("etl_records_extracted_total", "Records extracted and committed.", "counter"),
		recordsOut:   newSeries("etl_records_loaded_total", "Records loaded after transforms.", "counter"),
		batches:      newSeries("etl_batches_committed_total", "Batches loaded and checkpointed.", "counter"),
	}
	m.all = []*series{m.runsStarted, m.runsFinished, m.runSeconds, m.activeRuns, m.contended, m.recordsIn, m.recordsOut, m.batches}
	return m
}

func (m *Metrics) RunStarted(p string) {
	m.runsStarted.add(labels("pipeline", p), 1)
	m.activeRuns.add(labels("pipeline", p), 1)
}

func (m *Metrics) RunFinished(p, status string, d time.Duration) {
	m.runsFinished.add(labels("pipeline", p, "status", status), 1)
	m.runSeconds.add(labels("pipeline", p), d.Seconds())
	m.activeRuns.add(labels("pipeline", p), -1)
}

func (m *Metrics) LeaseContended(p string) { m.contended.add(labels("pipeline", p), 1) }

func (m *Metrics) BatchCommitted(p string, in, out int) {
	l := labels("pipeline", p)
	m.batches.add(l, 1)
	m.recordsIn.add(l, float64(in))
	m.recordsOut.add(l, float64(out))
}

// Render writes the Prometheus text exposition format.
func (m *Metrics) Render(w io.Writer) {
	for _, s := range m.all {
		s.write(w)
	}
}
