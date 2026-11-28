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
	"math"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/klog/v2"
)

// selfMetrics converts the self-telemetry registry into OTLP metrics.
func selfMetrics(gatherer prometheus.Gatherer, now time.Time) []metricdata.Metrics {
	if gatherer == nil {
		return nil
	}

	families, err := gatherer.Gather()
	if err != nil {
		// Gather reports partial results alongside the error, so keep whatever
		// was collected rather than dropping the whole batch.
		klog.ErrorS(err, "Failed to gather kube-state-metrics' own metrics for OTLP export")
	}

	out := make([]metricdata.Metrics, 0, len(families))
	for _, mf := range families {
		md, ok := convertPrometheusFamily(mf, now)
		if !ok {
			continue
		}
		out = append(out, md)
	}
	return out
}

// convertPrometheusFamily converts one family. Counters and histograms report
// the time client_golang created them as their start time; the ones that do
// not carry it, such as those of the process collector, report none.
func convertPrometheusFamily(mf *dto.MetricFamily, now time.Time) (metricdata.Metrics, bool) {
	md := metricdata.Metrics{
		Name:        mf.GetName(),
		Description: mf.GetHelp(),
	}

	switch mf.GetType() {
	case dto.MetricType_GAUGE, dto.MetricType_UNTYPED:
		md.Data = metricdata.Gauge[float64]{DataPoints: numberPoints(mf, now, func(m *dto.Metric) float64 {
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue()
			}
			return m.GetUntyped().GetValue()
		})}

	case dto.MetricType_COUNTER:
		md.Data = metricdata.Sum[float64]{
			DataPoints: numberPoints(mf, now, func(m *dto.Metric) float64 {
				return m.GetCounter().GetValue()
			}),
			IsMonotonic: true,
			Temporality: metricdata.CumulativeTemporality,
		}

	case dto.MetricType_HISTOGRAM:
		points := make([]metricdata.HistogramDataPoint[float64], 0, len(mf.GetMetric()))
		for _, m := range mf.GetMetric() {
			points = append(points, histogramPoint(m, now))
		}
		md.Data = metricdata.Histogram[float64]{
			DataPoints:  points,
			Temporality: metricdata.CumulativeTemporality,
		}

	default:
		// Summaries carry quantiles rather than buckets and have no faithful
		// OTLP equivalent -- the protocol's Summary type exists only for
		// backwards compatibility and is not meant for new data.
		klog.V(4).InfoS("Skipping a self metric with a type that does not map to OTLP",
			"metric", mf.GetName(), "type", mf.GetType().String())
		return metricdata.Metrics{}, false
	}

	return md, true
}

func numberPoints(mf *dto.MetricFamily, now time.Time, value func(*dto.Metric) float64) []metricdata.DataPoint[float64] {
	points := make([]metricdata.DataPoint[float64], 0, len(mf.GetMetric()))
	for _, m := range mf.GetMetric() {
		points = append(points, metricdata.DataPoint[float64]{
			Attributes: labelsToAttributes(m.GetLabel()),
			Value:      value(m),
			StartTime:  createdTime(m.GetCounter().GetCreatedTimestamp()),
			Time:       now,
		})
	}
	return points
}

// histogramPoint converts Prometheus' cumulative buckets into OTLP's explicit
// bounds plus per-bucket counts.
func histogramPoint(m *dto.Metric, now time.Time) metricdata.HistogramDataPoint[float64] {
	h := m.GetHistogram()

	var (
		bounds       []float64
		bucketCounts []uint64
		previous     uint64
	)
	for _, b := range h.GetBucket() {
		count := b.GetCumulativeCount()
		// The +Inf bucket is the overflow count and carries no bound.
		if !math.IsInf(b.GetUpperBound(), 1) {
			bounds = append(bounds, b.GetUpperBound())
		}
		bucketCounts = append(bucketCounts, count-previous)
		previous = count
	}
	// Prometheus may omit the explicit +Inf bucket; OTLP always expects one more
	// count than bounds.
	if len(bucketCounts) == len(bounds) {
		bucketCounts = append(bucketCounts, h.GetSampleCount()-previous)
	}

	return metricdata.HistogramDataPoint[float64]{
		Attributes:   labelsToAttributes(m.GetLabel()),
		StartTime:    createdTime(h.GetCreatedTimestamp()),
		Time:         now,
		Count:        h.GetSampleCount(),
		Sum:          h.GetSampleSum(),
		Bounds:       bounds,
		BucketCounts: bucketCounts,
	}
}

// createdTime returns the time a created timestamp holds, or the zero time
// when there is none.
func createdTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

func labelsToAttributes(pairs []*dto.LabelPair) attribute.Set {
	kv := make([]attribute.KeyValue, 0, len(pairs))
	for _, p := range pairs {
		kv = append(kv, attribute.String(p.GetName(), p.GetValue()))
	}
	return attribute.NewSet(kv...)
}
