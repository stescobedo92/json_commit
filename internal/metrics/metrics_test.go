package metrics

import (
	"strings"
	"sync"
	"testing"
)

func render(t *testing.T, r *Registry) string {
	t.Helper()
	var sb strings.Builder
	if err := r.WriteText(&sb); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

func TestCounter(t *testing.T) {
	r := NewRegistry()
	requests := r.Counter("app_requests_total", "Requests served.", "method", "code")
	requests.With("POST", "201").Inc()
	requests.With("GET", "200").Add(2)
	requests.With("GET", "200").Inc()

	want := `# HELP app_requests_total Requests served.
# TYPE app_requests_total counter
app_requests_total{method="GET",code="200"} 3
app_requests_total{method="POST",code="201"} 1
`
	if got := render(t, r); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCounterWithoutLabels(t *testing.T) {
	r := NewRegistry()
	r.Counter("app_starts_total", "Times the app started.").With().Inc()

	want := `# HELP app_starts_total Times the app started.
# TYPE app_starts_total counter
app_starts_total 1
`
	if got := render(t, r); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestHistogram(t *testing.T) {
	r := NewRegistry()
	duration := r.Histogram("app_duration_seconds", "Time spent.", []float64{0.25, 1}, "route")
	for _, v := range []float64{0.25, 0.5, 4} { // 0.25 falls in the first bucket: upper bounds are inclusive
		duration.With("/a").Observe(v)
	}

	want := `# HELP app_duration_seconds Time spent.
# TYPE app_duration_seconds histogram
app_duration_seconds_bucket{route="/a",le="0.25"} 1
app_duration_seconds_bucket{route="/a",le="1"} 2
app_duration_seconds_bucket{route="/a",le="+Inf"} 3
app_duration_seconds_sum{route="/a"} 4.75
app_duration_seconds_count{route="/a"} 3
`
	if got := render(t, r); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestGaugeFuncIsReadWhenRendering(t *testing.T) {
	r := NewRegistry()
	records := map[string]float64{"b": 5, "a": 2}
	r.GaugeFunc("app_topic_records", "Records per topic.", []string{"topic"}, func(emit func(float64, ...string)) {
		for topic, n := range records {
			emit(n, topic)
		}
	})

	want := `# HELP app_topic_records Records per topic.
# TYPE app_topic_records gauge
app_topic_records{topic="a"} 2
app_topic_records{topic="b"} 5
`
	if got := render(t, r); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	records["a"] = 3
	if got := render(t, r); !strings.Contains(got, `app_topic_records{topic="a"} 3`) {
		t.Errorf("the gauge must show the current value:\n%s", got)
	}
}

func TestLabelValuesAreEscaped(t *testing.T) {
	r := NewRegistry()
	r.Counter("app_events_total", "Events.", "name").With("a\"b\\c\nd").Inc()

	want := `app_events_total{name="a\"b\\c\nd"} 1` + "\n"
	if got := render(t, r); !strings.HasSuffix(got, want) {
		t.Errorf("got:\n%s\nwant it to end with:\n%s", got, want)
	}
}

func TestFamiliesWithoutSeriesAreLeftOut(t *testing.T) {
	r := NewRegistry()
	r.Counter("app_unused_total", "Never incremented.", "kind")

	if got := render(t, r); got != "" {
		t.Errorf("got %q, want nothing", got)
	}
}

func TestFamiliesKeepRegistrationOrder(t *testing.T) {
	r := NewRegistry()
	r.Counter("app_b_total", "B.").With().Inc()
	r.Counter("app_a_total", "A.").With().Inc()

	got := render(t, r)
	if strings.Index(got, "app_b_total 1") > strings.Index(got, "app_a_total 1") {
		t.Errorf("families must be written in the order they were registered:\n%s", got)
	}
}

func TestConcurrentUse(t *testing.T) {
	r := NewRegistry()
	hits := r.Counter("app_hits_total", "Hits.", "worker")
	latency := r.Histogram("app_latency_seconds", "Latency.", []float64{1}, "worker")

	var wg sync.WaitGroup
	for w := 0; w < 20; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				hits.With("shared").Inc()
				latency.With("shared").Observe(0.5)
				_ = r.WriteText(&strings.Builder{})
			}
		}()
	}
	wg.Wait()

	got := render(t, r)
	for _, want := range []string{
		`app_hits_total{worker="shared"} 2000`,
		`app_latency_seconds_count{worker="shared"} 2000`,
		`app_latency_seconds_sum{worker="shared"} 1000`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
