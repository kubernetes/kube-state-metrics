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

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/klog/v2"
)

// selfMetrics converts the self-telemetry registry into OTLP metrics, with now
// in nanoseconds since the epoch.
func selfMetrics(gatherer prometheus.Gatherer, now uint64) []*metricpb.Metric {
	if gatherer == nil {
		return nil
	}

	families, err := gatherer.Gather()
	if err != nil {
		// Gather reports partial results alongside the error, so keep whatever
		// was collected rather than dropping the whole batch.
		klog.ErrorS(err, "Failed to gather kube-state-metrics' own metrics for OTLP export")
	}

	out := make([]*metricpb.Metric, 0, len(families))
	for _, mf := range families {
		if m, ok := convertPrometheusFamily(mf, now); ok {
			out = append(out, m)
		}
	}
	return out
}

// convertPrometheusFamily converts one family. Counters and histograms report
// the time client_golang created them as their start time; the ones that do
// not carry it, such as those of the process collector, report none.
func convertPrometheusFamily(mf *dto.MetricFamily, now uint64) (*metricpb.Metric, bool) {
	m := &metricpb.Metric{Name: mf.GetName(), Description: mf.GetHelp()}

	switch mf.GetType() {
	case dto.MetricType_GAUGE, dto.MetricType_UNTYPED:
		m.Data = &metricpb.Metric_Gauge{Gauge: &metricpb.Gauge{DataPoints: numberPoints(mf, now, func(pm *dto.Metric) (float64, *timestamppb.Timestamp) {
			if pm.GetGauge() != nil {
				return pm.GetGauge().GetValue(), nil
			}
			return pm.GetUntyped().GetValue(), nil
		})}}

	case dto.MetricType_COUNTER:
		m.Data = &metricpb.Metric_Sum{Sum: &metricpb.Sum{
			DataPoints: numberPoints(mf, now, func(pm *dto.Metric) (float64, *timestamppb.Timestamp) {
				return pm.GetCounter().GetValue(), pm.GetCounter().GetCreatedTimestamp()
			}),
			IsMonotonic:            true,
			AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
		}}

	case dto.MetricType_HISTOGRAM:
		points := make([]*metricpb.HistogramDataPoint, 0, len(mf.GetMetric()))
		for _, pm := range mf.GetMetric() {
			points = append(points, histogramPoint(pm, now))
		}
		m.Data = &metricpb.Metric_Histogram{Histogram: &metricpb.Histogram{
			DataPoints:             points,
			AggregationTemporality: metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
		}}

	default:
		// Summaries carry quantiles rather than buckets and have no faithful
		// OTLP equivalent -- the protocol's Summary type exists only for
		// backwards compatibility and is not meant for new data.
		klog.V(4).InfoS("Skipping a self metric with a type that does not map to OTLP",
			"metric", mf.GetName(), "type", mf.GetType().String())
		return nil, false
	}
	return m, true
}

// numberPoints converts the metrics of a family, with value returning each
// one's value and created timestamp, if any.
func numberPoints(mf *dto.MetricFamily, now uint64, value func(*dto.Metric) (float64, *timestamppb.Timestamp)) []*metricpb.NumberDataPoint {
	points := make([]*metricpb.NumberDataPoint, 0, len(mf.GetMetric()))
	for _, pm := range mf.GetMetric() {
		v, created := value(pm)
		points = append(points, &metricpb.NumberDataPoint{
			Attributes:        labelsToAttributes(pm.GetLabel()),
			StartTimeUnixNano: unixNano(created),
			TimeUnixNano:      now,
			Value:             &metricpb.NumberDataPoint_AsDouble{AsDouble: v},
		})
	}
	return points
}

// histogramPoint converts Prometheus' cumulative buckets into OTLP's explicit
// bounds plus per-bucket counts.
func histogramPoint(pm *dto.Metric, now uint64) *metricpb.HistogramDataPoint {
	h := pm.GetHistogram()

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

	sum := h.GetSampleSum()
	return &metricpb.HistogramDataPoint{
		Attributes:        labelsToAttributes(pm.GetLabel()),
		StartTimeUnixNano: unixNano(h.GetCreatedTimestamp()),
		TimeUnixNano:      now,
		Count:             h.GetSampleCount(),
		Sum:               &sum,
		ExplicitBounds:    bounds,
		BucketCounts:      bucketCounts,
	}
}

// unixNano returns the nanoseconds since the epoch a timestamp holds, or 0,
// which OTLP reads as unknown, when there is none.
func unixNano(ts *timestamppb.Timestamp) uint64 {
	if ts == nil {
		return 0
	}
	return uint64(ts.AsTime().UnixNano()) // #nosec G115 -- times before 1970 do not occur.
}

func labelsToAttributes(pairs []*dto.LabelPair) []*commonpb.KeyValue {
	kvs := make([]*commonpb.KeyValue, 0, len(pairs))
	for _, p := range pairs {
		kvs = append(kvs, stringKV(p.GetName(), p.GetValue()))
	}
	return kvs
}
