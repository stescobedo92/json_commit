// Package metrics is a small registry of counters, histograms and gauges
// that writes itself in the Prometheus text format.
package metrics

import (
	"bufio"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Registry holds metric families and writes them in registration order. It
// is safe for concurrent use.
type Registry struct {
	mu       sync.Mutex
	families []family
}

type family interface {
	// series returns the lines of the family, without the HELP and TYPE
	// header.
	series() []string
	header() (name, help, kind string)
}

func NewRegistry() *Registry { return &Registry{} }

func (r *Registry) add(f family) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.families = append(r.families, f)
}

// WriteText writes every family that has at least one series.
func (r *Registry) WriteText(w io.Writer) error {
	r.mu.Lock()
	families := append([]family(nil), r.families...)
	r.mu.Unlock()

	bw := bufio.NewWriter(w)
	for _, f := range families {
		lines := f.series()
		if len(lines) == 0 {
			continue
		}
		name, help, kind := f.header()
		bw.WriteString("# HELP " + name + " " + escapeHelp(help) + "\n")
		bw.WriteString("# TYPE " + name + " " + kind + "\n")
		for _, line := range lines {
			bw.WriteString(line)
			bw.WriteByte('\n')
		}
	}
	return bw.Flush()
}

// Handler serves the registry in the Prometheus text format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.WriteText(w)
	})
}

type desc struct {
	name   string
	help   string
	kind   string
	labels []string
}

func (d *desc) header() (name, help, kind string) { return d.name, d.help, d.kind }

// labelString renders the label values of one series, plus an optional extra
// label, as {a="x",b="y"}. It returns an empty string when there are none.
func (d *desc) labelString(values []string, extraName, extraValue string) string {
	if len(values) == 0 && extraName == "" {
		return ""
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i, v := range values {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(d.labels[i] + `="` + escapeLabel(v) + `"`)
	}
	if extraName != "" {
		if len(values) > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(extraName + `="` + extraValue + `"`)
	}
	sb.WriteByte('}')
	return sb.String()
}

func (d *desc) checkValues(values []string) {
	if len(values) != len(d.labels) {
		panic("metrics: " + d.name + " takes " + strconv.Itoa(len(d.labels)) + " label values, got " + strconv.Itoa(len(values)))
	}
}

var (
	labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
)

func escapeLabel(s string) string { return labelEscaper.Replace(s) }
func escapeHelp(s string) string  { return helpEscaper.Replace(s) }

func formatFloat(v float64) string {
	if math.IsInf(v, +1) {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// seriesKey identifies a series inside its family.
func seriesKey(values []string) string { return strings.Join(values, "\xff") }

// CounterVec is a counter with one series for every combination of label
// values.
type CounterVec struct {
	desc
	mu       sync.RWMutex
	children map[string]*Counter
}

// Counter is a value that only goes up.
type Counter struct {
	values []string
	n      atomic.Uint64
}

func (r *Registry) Counter(name, help string, labels ...string) *CounterVec {
	v := &CounterVec{desc: desc{name: name, help: help, kind: "counter", labels: labels}, children: make(map[string]*Counter)}
	r.add(v)
	return v
}

// With returns the counter for the given label values, in the order the
// labels were declared.
func (v *CounterVec) With(values ...string) *Counter {
	v.checkValues(values)
	key := seriesKey(values)
	v.mu.RLock()
	c, ok := v.children[key]
	v.mu.RUnlock()
	if ok {
		return c
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if c, ok := v.children[key]; ok {
		return c
	}
	c = &Counter{values: append([]string(nil), values...)}
	v.children[key] = c
	return c
}

func (c *Counter) Inc()         { c.n.Add(1) }
func (c *Counter) Add(n uint64) { c.n.Add(n) }

func (v *CounterVec) series() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	keys := make([]string, 0, len(v.children))
	for key := range v.children {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		c := v.children[key]
		lines = append(lines, v.name+v.labelString(c.values, "", "")+" "+strconv.FormatUint(c.n.Load(), 10))
	}
	return lines
}

// HistogramVec counts observations in buckets, with one series for every
// combination of label values.
type HistogramVec struct {
	desc
	bounds   []float64 // upper bounds, inclusive and ascending
	mu       sync.RWMutex
	children map[string]*Histogram
}

type Histogram struct {
	values []string
	bounds []float64

	mu     sync.Mutex
	counts []uint64 // one for every bound, plus one for everything above
	sum    float64
	total  uint64
}

func (r *Registry) Histogram(name, help string, bounds []float64, labels ...string) *HistogramVec {
	sorted := append([]float64(nil), bounds...)
	sort.Float64s(sorted)
	v := &HistogramVec{
		desc:     desc{name: name, help: help, kind: "histogram", labels: labels},
		bounds:   sorted,
		children: make(map[string]*Histogram),
	}
	r.add(v)
	return v
}

func (v *HistogramVec) With(values ...string) *Histogram {
	v.checkValues(values)
	key := seriesKey(values)
	v.mu.RLock()
	h, ok := v.children[key]
	v.mu.RUnlock()
	if ok {
		return h
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if h, ok := v.children[key]; ok {
		return h
	}
	h = &Histogram{values: append([]string(nil), values...), bounds: v.bounds, counts: make([]uint64, len(v.bounds)+1)}
	v.children[key] = h
	return h
}

func (h *Histogram) Observe(value float64) {
	bucket := sort.SearchFloat64s(h.bounds, value) // first bound that is >= value
	h.mu.Lock()
	h.counts[bucket]++
	h.sum += value
	h.total++
	h.mu.Unlock()
}

func (v *HistogramVec) series() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	keys := make([]string, 0, len(v.children))
	for key := range v.children {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var lines []string
	for _, key := range keys {
		h := v.children[key]
		h.mu.Lock()
		var cumulative uint64
		for i, bound := range h.bounds {
			cumulative += h.counts[i]
			lines = append(lines, v.name+"_bucket"+v.labelString(h.values, "le", formatFloat(bound))+" "+strconv.FormatUint(cumulative, 10))
		}
		lines = append(lines,
			v.name+"_bucket"+v.labelString(h.values, "le", "+Inf")+" "+strconv.FormatUint(h.total, 10),
			v.name+"_sum"+v.labelString(h.values, "", "")+" "+formatFloat(h.sum),
			v.name+"_count"+v.labelString(h.values, "", "")+" "+strconv.FormatUint(h.total, 10),
		)
		h.mu.Unlock()
	}
	return lines
}

type gaugeFunc struct {
	desc
	collect func(emit func(value float64, labelValues ...string))
}

// GaugeFunc registers a gauge whose series are produced by collect every
// time the registry is written. collect calls emit once per series.
func (r *Registry) GaugeFunc(name, help string, labels []string, collect func(emit func(value float64, labelValues ...string))) {
	r.add(&gaugeFunc{desc: desc{name: name, help: help, kind: "gauge", labels: labels}, collect: collect})
}

func (g *gaugeFunc) series() []string {
	type sample struct {
		key  string
		line string
	}
	var samples []sample
	g.collect(func(value float64, values ...string) {
		g.checkValues(values)
		samples = append(samples, sample{
			key:  seriesKey(values),
			line: g.name + g.labelString(values, "", "") + " " + formatFloat(value),
		})
	})
	sort.Slice(samples, func(i, j int) bool { return samples[i].key < samples[j].key })
	lines := make([]string, len(samples))
	for i, s := range samples {
		lines[i] = s.line
	}
	return lines
}
