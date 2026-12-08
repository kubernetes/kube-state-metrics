/*
Copyright 2026 The Kubernetes Authors All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metricshandler

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

func findMetric(t *testing.T, ms []*metricpb.Metric, name string) *metricpb.Metric {
	t.Helper()
	for _, m := range ms {
		if m.GetName() == name {
			return m
		}
	}
	t.Fatalf("metric %q not found in %d exported metrics", name, len(ms))
	return nil
}

func TestSelfMetricsConversion(t *testing.T) {
	reg := prometheus.NewRegistry()

	counter := prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "kube_state_metrics_list_total", Help: "Number of list calls."},
		[]string{"result"})
	counter.WithLabelValues("success").Add(3)
	gauge := prometheus.NewGauge(
		prometheus.GaugeOpts{Name: "kube_state_metrics_list_objects", Help: "Objects listed."})
	gauge.Set(42)
	hist := prometheus.NewHistogram(
		prometheus.HistogramOpts{Name: "http_request_duration_seconds", Help: "Durations.",
			Buckets: []float64{0.1, 1}})
	hist.Observe(0.05)
	hist.Observe(0.5)
	hist.Observe(5)
	// Summaries have no faithful OTLP equivalent and must be skipped.
	summary := prometheus.NewSummary(
		prometheus.SummaryOpts{Name: "legacy_summary_seconds", Help: "A summary."})
	summary.Observe(1)

	reg.MustRegister(counter, gauge, hist, summary)

	// Observed after the fixtures were created, as an export would be.
	now := uint64(time.Now().UnixNano())
	got := selfMetrics(reg, now)

	if len(got) != 3 {
		names := []string{}
		for _, m := range got {
			names = append(names, m.Name)
		}
		t.Fatalf("expected the summary to be skipped and 3 metrics kept, got %v", names)
	}

	c := findMetric(t, got, "kube_state_metrics_list_total")
	sum := c.GetSum()
	if sum == nil {
		t.Fatalf("counter became %T, want a Sum", c.GetData())
	}
	if !sum.GetIsMonotonic() || sum.GetAggregationTemporality() != metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
		t.Errorf("counter should be a monotonic cumulative Sum, got monotonic=%v temporality=%v",
			sum.GetIsMonotonic(), sum.GetAggregationTemporality())
	}
	if len(sum.GetDataPoints()) != 1 || sum.GetDataPoints()[0].GetAsDouble() != 3 {
		t.Errorf("unexpected counter data points: %+v", sum.GetDataPoints())
	}
	// client_golang records when a counter was created, the point it counts
	// from.
	if start := sum.GetDataPoints()[0].GetStartTimeUnixNano(); start == 0 || start > sum.GetDataPoints()[0].GetTimeUnixNano() {
		t.Errorf("counter data point StartTime %d, want a nonzero one no later than its time %d", start, sum.GetDataPoints()[0].GetTimeUnixNano())
	}
	if c.GetDescription() != "Number of list calls." {
		t.Errorf("help text not carried through: %q", c.GetDescription())
	}

	g := findMetric(t, got, "kube_state_metrics_list_objects")
	if g.GetGauge() == nil {
		t.Fatalf("gauge became %T, want a Gauge", g.GetData())
	}
	if g.GetGauge().GetDataPoints()[0].GetStartTimeUnixNano() != 0 {
		t.Error("gauge data point has a StartTime")
	}

	h := findMetric(t, got, "http_request_duration_seconds")
	if h.GetHistogram() == nil {
		t.Fatalf("histogram became %T, want a Histogram", h.GetData())
	}
	dp := h.GetHistogram().GetDataPoints()[0]
	if start := dp.GetStartTimeUnixNano(); start == 0 || start > dp.GetTimeUnixNano() {
		t.Errorf("histogram data point StartTime %d, want a nonzero one no later than its time %d", start, dp.GetTimeUnixNano())
	}
	// Prometheus reports cumulative buckets; OTLP wants per-bucket counts, and
	// one more count than bounds for the overflow.
	if len(dp.BucketCounts) != len(dp.ExplicitBounds)+1 {
		t.Errorf("bounds=%v bucketCounts=%v: expected one more count than bounds", dp.ExplicitBounds, dp.BucketCounts)
	}
	if want := []uint64{1, 1, 1}; len(dp.BucketCounts) != 3 ||
		dp.BucketCounts[0] != want[0] || dp.BucketCounts[1] != want[1] || dp.BucketCounts[2] != want[2] {
		t.Errorf("bucketCounts = %v, want %v (de-cumulated)", dp.BucketCounts, want)
	}
	if dp.GetCount() != 3 || dp.GetSum() != 5.55 {
		t.Errorf("count=%d sum=%v, want 3 and 5.55", dp.GetCount(), dp.GetSum())
	}
}

func TestSelfMetricsNilGatherer(t *testing.T) {
	if got := selfMetrics(nil, uint64(time.Now().UnixNano())); got != nil {
		t.Errorf("expected no metrics without a gatherer, got %d", len(got))
	}
}
