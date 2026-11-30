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
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"k8s.io/klog/v2"

	ksmmetric "k8s.io/kube-state-metrics/v2/pkg/metric"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
)

// Estimated encoded sizes, in bytes, of the parts of an export request that
// are not label keys and values. They err on the large side, so that a request
// stays below the size it is estimated at.
const (
	// otlpPointOverhead covers a data point's timestamps, value and framing.
	otlpPointOverhead = 40
	// otlpAttributeOverhead covers the framing of one string attribute.
	otlpAttributeOverhead = 12
	// otlpMetricOverhead covers a metric's framing and type fields.
	otlpMetricOverhead = 24
	// otlpResourceOverhead covers a resource's and its scope's framing.
	otlpResourceOverhead = 64
)

// The modes of OTLP export: the families as /metrics serves them, or shaped
// as the OpenTelemetry semantic conventions for Kubernetes describe.
const (
	otlpModePrometheus = "prometheus"
	otlpModeSemconv    = "semconv"
)

// otlpExport is where an export goes and what it sends besides the stores.
type otlpExport struct {
	client otlpClient
	// mode is otlpModePrometheus or otlpModeSemconv.
	mode string
	// resource describes kube-state-metrics itself: the resource of the
	// Prometheus mode, and part of every resource of the semconv mode.
	resource []*commonpb.KeyValue
	// self is kube-state-metrics' own telemetry; nil exports none.
	self prometheus.Gatherer
	// requests counts the requests sent, by result; nil counts none.
	requests *prometheus.CounterVec
	// maxBytes bounds the estimated size of one request.
	maxBytes int
}

// exportOTLP sends kube-state-metrics' own telemetry, then the metrics of
// every store, to e.client.
//
// The metrics are read from the families the stores render for /metrics, so
// the export carries exactly the series a scrape would. They are sent in
// requests of an estimated e.maxBytes or less, built and sent one at a time, so
// the memory an export takes is bounded by one request rather than the size of
// the cluster.
//
// A failed request does not end the export, so a request the collector keeps
// rejecting does not hold back the ones after it; ctx does, which bounds how
// long an export against an unreachable collector takes.
func (m *MetricsHandler) exportOTLP(ctx context.Context, e otlpExport, now time.Time) error {
	return m.exportOTLPWriters(ctx, e, m.writersSnapshot(), now)
}

// exportOTLPWriters is exportOTLP for a snapshot of the writers the caller
// already took, so that it exports the writers it checked.
func (m *MetricsHandler) exportOTLPWriters(ctx context.Context, e otlpExport, writers metricsstore.MetricsWriterList, now time.Time) error {
	b := newOTLPBatcher(ctx, e, now)
	// The self telemetry goes first and on its own, so that it arrives even
	// when later requests fail: it is what tells a push-only deployment that
	// they do.
	b.openResource(e.resource, "")
	for _, md := range selfMetrics(e.self, b.now) {
		b.addMetric(md)
	}
	if b.flush() {
		return b.err()
	}

	p := &otlpPrometheusWalk{b: b, cumulativeByName: map[string]bool{}}
	var sc *semconvWalk
	if e.mode == otlpModeSemconv {
		sc = newSemconvWalk(b)
	}
	for _, w := range writers {
		var stop bool
		if kind, ok := semconvKinds[w.ResourceName]; ok && sc != nil {
			stop = sc.writer(kind, w)
		} else {
			stop = p.writer(w)
		}
		if stop {
			return b.err()
		}
	}
	b.flush()
	return b.err()
}

// otlpPrometheusWalk exports writers as /metrics serves them: on the resource
// of kube-state-metrics itself, with every label an attribute.
type otlpPrometheusWalk struct {
	b *otlpBatcher
	// cumulativeByName records the OTLP type each metric name went out as, so
	// that families of the same name but another type, e.g. from two custom
	// resource configs, are not sent as points of the wrong type. The first
	// family wins, as its header does on /metrics.
	cumulativeByName map[string]bool
	objects          [][][]byte
}

// writer exports the families of one writer, and reports whether the export
// has to stop.
func (p *otlpPrometheusWalk) writer(w *metricsstore.MetricsWriter) (stop bool) {
	// Only a request observes ctx, and stores without samples send none, so
	// an ended export would otherwise go on reading them.
	if p.b.ctx.Err() != nil {
		p.b.stopped = true
		return true
	}
	p.objects = p.objects[:0]
	w.RangeObjects(func(families [][]byte) {
		p.objects = append(p.objects, families)
	})
	if len(p.objects) == 0 {
		return false
	}
	b := p.b
	if !b.resourceIs(b.resource) {
		b.openResource(b.resource, "")
	}
	// Walk the families one at a time, as WriteAll does, so the data points of
	// a metric are grouped into as few OTLP metrics as possible.
	for i, family := range w.Families() {
		kind, ok := otlpKindOf(family.Type)
		if !ok {
			klog.V(2).InfoS("Skipping metric family with a type OTLP export does not support", "family", family.Name, "type", family.Type)
			continue
		}
		cumulative := kind == otlpCounter
		if first, seen := p.cumulativeByName[family.Name]; seen && first != cumulative {
			klog.V(2).InfoS("Skipping metric family whose type conflicts with an earlier family of the same name", "family", family.Name, "type", family.Type, "resource", w.ResourceName)
			continue
		}
		p.cumulativeByName[family.Name] = cumulative
		desc := otlpMetricDesc{name: family.Name, help: family.Help, kind: kind}
		for _, families := range p.objects {
			if i >= len(families) {
				continue
			}
			if b.addLines(families[i], func(name []byte, labels []otlpLabel, value float64) bool {
				d := desc
				// The name of a line is the name of its family, so it costs no
				// allocation in the common case.
				if string(name) != desc.name {
					d.name = string(name)
				}
				return b.addPoint(d, labels, value)
			}) {
				return true
			}
		}
	}
	return false
}

// otlpKind is the OTLP type a metric is exported as.
type otlpKind uint8

const (
	// otlpGauge is a gauge.
	otlpGauge otlpKind = iota
	// otlpCounter is a monotonic cumulative sum.
	otlpCounter
	// otlpUpDownCounter is a non-monotonic cumulative sum.
	otlpUpDownCounter
)

// otlpKindOf returns the OTLP type a family of the given type is exported as,
// and whether it can be exported at all.
func otlpKindOf(familyType string) (otlpKind, bool) {
	switch ksmmetric.Type(familyType) {
	case ksmmetric.Counter:
		return otlpCounter, true
	case ksmmetric.Gauge, ksmmetric.Info, ksmmetric.StateSet:
		return otlpGauge, true
	default:
		return 0, false
	}
}

// otlpMetricDesc describes a metric to export.
type otlpMetricDesc struct {
	name, help, unit string
	kind             otlpKind
}

// otlpLabel is a label of a rendered line.
type otlpLabel struct {
	key, value string
}

// otlpBatcher collects resources, metrics and data points into export requests
// and sends each request once it reaches its size limit.
//
// The protobuf messages of a request are allocated in chunks and dropped once
// it is sent, since the client does not retain them.
type otlpBatcher struct {
	ctx context.Context
	otlpExport
	now uint64

	// sent and failed count the requests sent so far, and firstErr is the
	// error of the first that failed. stopped is set once ctx ended the
	// export.
	sent, failed int
	firstErr     error
	stopped      bool

	// req is the pending request and size its estimated encoded size.
	req  colmetricpb.ExportMetricsServiceRequest
	size int
	// cur is the resource data points are added to, and curAttrs its
	// attributes, to open it again in the next request. byName indexes its
	// metrics.
	cur       *metricpb.ResourceMetrics
	curAttrs  []*commonpb.KeyValue
	curSchema string
	curSize   int
	byName    map[string]*metricpb.Metric

	// keys interns label and attribute keys, which repeat on every line of
	// a family and on every object of a kind, for the whole export. values
	// interns label values, and kvs attributes, which repeat across the
	// families of an object and across objects, for one request.
	keys   map[string]string
	values map[string]string
	kvs    map[otlpLabel]*commonpb.KeyValue

	// labels is reused to collect the labels of a line.
	labels []otlpLabel

	points    chunks[metricpb.NumberDataPoint]
	doubles   chunks[metricpb.NumberDataPoint_AsDouble]
	attrs     chunks[*commonpb.KeyValue]
	pointPtrs chunks[*metricpb.NumberDataPoint]
	metrics   chunks[metricpb.Metric]
	gauges    chunks[metricpb.Gauge]
	gaugeData chunks[metricpb.Metric_Gauge]
	sums      chunks[metricpb.Sum]
	sumData   chunks[metricpb.Metric_Sum]
}

// chunks allocates values of T in chunks rather than one at a time.
type chunks[T any] struct {
	buf []T
}

// next returns a new zero T.
func (c *chunks[T]) next() *T {
	if len(c.buf) == cap(c.buf) {
		c.buf = make([]T, 0, 1024)
	}
	c.buf = c.buf[:len(c.buf)+1]
	return &c.buf[len(c.buf)-1]
}

// slice returns a new slice of n zero Ts.
func (c *chunks[T]) slice(n int) []T {
	if cap(c.buf)-len(c.buf) < n {
		c.buf = make([]T, 0, max(1024, n))
	}
	start := len(c.buf)
	c.buf = c.buf[:start+n]
	return c.buf[start : start+n : start+n]
}

// reset lets the values handed out so far be collected once their users are.
func (c *chunks[T]) reset() {
	c.buf = nil
}

func newOTLPBatcher(ctx context.Context, e otlpExport, now time.Time) *otlpBatcher {
	return &otlpBatcher{
		ctx:        ctx,
		otlpExport: e,
		now:        uint64(now.UnixNano()), // #nosec G115 -- times before 1970 do not occur.
		byName:     map[string]*metricpb.Metric{},
		keys:       map[string]string{},
		values:     map[string]string{},
		kvs:        map[otlpLabel]*commonpb.KeyValue{},
	}
}

// err summarises the requests that failed, if any.
func (b *otlpBatcher) err() error {
	switch {
	case b.failed > 0:
		return fmt.Errorf("%d of %d OTLP export requests failed, the first with: %w", b.failed, b.sent, b.firstErr)
	case b.stopped:
		return b.ctx.Err()
	default:
		return nil
	}
}

// openResource starts a resource with the given attributes, and the schema URL
// of the conventions its metrics follow, if any; data points are added to it
// until the next.
func (b *otlpBatcher) openResource(attrs []*commonpb.KeyValue, schemaURL string) {
	b.cur = &metricpb.ResourceMetrics{
		Resource:  &resourcepb.Resource{Attributes: attrs},
		SchemaUrl: schemaURL,
		ScopeMetrics: []*metricpb.ScopeMetrics{{
			Scope:     otlpScope,
			SchemaUrl: schemaURL,
		}},
	}
	b.curAttrs, b.curSchema = attrs, schemaURL
	b.curSize = otlpResourceOverhead + attrsSize(attrs)
	b.req.ResourceMetrics = append(b.req.ResourceMetrics, b.cur)
	clear(b.byName)
	b.size += b.curSize
}

// resourceIs reports whether the open resource has the given attributes.
func (b *otlpBatcher) resourceIs(attrs []*commonpb.KeyValue) bool {
	return b.cur != nil && len(b.curAttrs) == len(attrs) && (len(attrs) == 0 || &b.curAttrs[0] == &attrs[0])
}

func attrsSize(attrs []*commonpb.KeyValue) int {
	size := 0
	for _, kv := range attrs {
		size += otlpAttributeOverhead + len(kv.Key) + len(kv.GetValue().GetStringValue())
	}
	return size
}

// addLines calls add for every line of a rendered family, and reports whether
// add asked the export to stop.
func (b *otlpBatcher) addLines(rendered []byte, add func(name []byte, labels []otlpLabel, value float64) (stop bool)) (stop bool) {
	for len(rendered) > 0 {
		line := rendered
		if nl := bytes.IndexByte(rendered, '\n'); nl >= 0 {
			line, rendered = rendered[:nl], rendered[nl+1:]
		} else {
			rendered = nil
		}
		if len(line) == 0 {
			continue
		}
		name, labels, value, ok := b.parseLine(line)
		if !ok {
			klog.V(4).InfoS("Skipping a metric line OTLP export cannot parse", "line", string(line))
			continue
		}
		if add(name, labels, value) {
			return true
		}
	}
	return false
}

// addPoint adds a data point to the open resource, sending the pending request
// first, and opening the resource again in the next, when the point would take
// it past the size limit. It reports whether the export has to stop.
func (b *otlpBatcher) addPoint(desc otlpMetricDesc, labels []otlpLabel, value float64) (stop bool) {
	size := otlpPointOverhead
	for _, l := range labels {
		size += otlpAttributeOverhead + len(l.key) + len(l.value)
	}
	newMetricSize := otlpMetricOverhead + len(desc.name) + len(desc.help) + len(desc.unit)
	m, exists := b.byName[desc.name]
	grow := size
	if !exists {
		grow += newMetricSize
	}
	// A request that holds no more than the open, empty resource is sent no
	// matter its size: it could not get smaller.
	if b.size > b.curSize && b.size+grow > b.maxBytes {
		if b.flush() {
			return true
		}
		b.openResource(b.curAttrs, b.curSchema)
		exists = false
	}
	if !exists {
		m = b.newMetric(desc)
		b.byName[desc.name] = m
		sm := b.cur.ScopeMetrics[0]
		sm.Metrics = append(sm.Metrics, m)
		size += newMetricSize
	}

	dp := b.points.next()
	dp.TimeUnixNano = b.now
	d := b.doubles.next()
	d.AsDouble = value
	dp.Value = d
	if len(labels) > 0 {
		dp.Attributes = b.attrs.slice(len(labels))
		for i, l := range labels {
			dp.Attributes[i] = b.kv(l.key, l.value)
		}
	}
	switch data := m.Data.(type) {
	case *metricpb.Metric_Gauge:
		data.Gauge.DataPoints = b.appendPoint(data.Gauge.DataPoints, dp)
	case *metricpb.Metric_Sum:
		data.Sum.DataPoints = b.appendPoint(data.Sum.DataPoints, dp)
	}
	b.size += size
	return false
}

// appendPoint appends a data point to those of a metric, taking the first
// from a chunk, so that a metric with one point needs no allocation of its own.
func (b *otlpBatcher) appendPoint(dps []*metricpb.NumberDataPoint, dp *metricpb.NumberDataPoint) []*metricpb.NumberDataPoint {
	if dps == nil {
		dps = b.pointPtrs.slice(1)[:0]
	}
	return append(dps, dp)
}

// addMetric adds a complete metric to the open resource, without regard to the
// size limit. It is meant for the few, small self telemetry metrics.
func (b *otlpBatcher) addMetric(m *metricpb.Metric) {
	sm := b.cur.ScopeMetrics[0]
	sm.Metrics = append(sm.Metrics, m)
	b.size += otlpMetricOverhead + len(m.Name) + len(m.Description)
}

// newMetric returns a new, empty metric, allocated from chunks.
func (b *otlpBatcher) newMetric(desc otlpMetricDesc) *metricpb.Metric {
	m := b.metrics.next()
	m.Name, m.Description, m.Unit = desc.name, desc.help, desc.unit
	switch desc.kind {
	case otlpCounter, otlpUpDownCounter:
		sum := b.sums.next()
		sum.AggregationTemporality = metricpb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
		sum.IsMonotonic = desc.kind == otlpCounter
		data := b.sumData.next()
		data.Sum = sum
		m.Data = data
	default:
		data := b.gaugeData.next()
		data.Gauge = b.gauges.next()
		m.Data = data
	}
	return m
}

// kv returns the attribute for a key and value, shared by every data point of
// the request that carries it.
func (b *otlpBatcher) kv(key, value string) *commonpb.KeyValue {
	k := otlpLabel{key, value}
	if kv, ok := b.kvs[k]; ok {
		return kv
	}
	kv := stringKV(key, value)
	b.kvs[k] = kv
	return kv
}

// intern returns prefix+key, allocated once per export.
func (b *otlpBatcher) intern(prefix, key string) string {
	// The concatenation in the lookup does not allocate.
	if s, ok := b.keys[prefix+key]; ok {
		return s
	}
	s := prefix + key
	b.keys[s] = s
	return s
}

// stringKV returns an attribute with a string value.
func stringKV(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

// flush sends the pending request, if there is anything to send, and resets
// the batcher for the next. A failed request is counted, unless shutdown cut it
// short; flush reports whether the export has to stop, which is once ctx is
// done.
func (b *otlpBatcher) flush() (stop bool) {
	// Resources opened but left without metrics, e.g. for an object whose
	// families are all empty, are not sent.
	rms := b.req.ResourceMetrics[:0]
	for _, rm := range b.req.ResourceMetrics {
		if len(rm.ScopeMetrics[0].Metrics) > 0 {
			rms = append(rms, rm)
		}
	}
	b.req.ResourceMetrics = rms
	if len(rms) == 0 {
		b.resetRequest()
		return false
	}

	err := b.client.Export(b.ctx, &b.req)
	b.resetRequest()

	// A request cut short by shutdown says nothing about the collector.
	if err != nil && errors.Is(b.ctx.Err(), context.Canceled) {
		b.stopped = true
		return true
	}
	b.sent++
	result := "success"
	if err != nil {
		result = "error"
		b.failed++
		if b.firstErr == nil {
			b.firstErr = err
		}
	}
	if b.requests != nil {
		b.requests.WithLabelValues(result).Inc()
	}
	b.stopped = err != nil && b.ctx.Err() != nil
	return b.stopped
}

func (b *otlpBatcher) resetRequest() {
	clear(b.req.ResourceMetrics[:cap(b.req.ResourceMetrics)])
	b.req.ResourceMetrics = b.req.ResourceMetrics[:0]
	b.cur = nil
	clear(b.byName)
	clear(b.values)
	clear(b.kvs)
	b.points.reset()
	b.doubles.reset()
	b.attrs.reset()
	b.pointPtrs.reset()
	b.metrics.reset()
	b.gauges.reset()
	b.gaugeData.reset()
	b.sums.reset()
	b.sumData.reset()
	b.size = 0
}

// parseLine parses one line of the text exposition format as kube-state-metrics
// renders it: a name, optional labels and a value. The labels are valid until
// the next call.
func (b *otlpBatcher) parseLine(line []byte) (name []byte, labels []otlpLabel, value float64, ok bool) {
	end := bytes.IndexAny(line, "{ ")
	if end <= 0 {
		return nil, nil, 0, false
	}
	name, rest := line[:end], line[end:]

	labels = b.labels[:0]
	if rest[0] == '{' {
		rest = rest[1:]
		for len(rest) > 0 && rest[0] != '}' {
			eq := bytes.IndexByte(rest, '=')
			if eq <= 0 || eq+1 >= len(rest) || rest[eq+1] != '"' {
				return nil, nil, 0, false
			}
			key, ok := b.keys[string(rest[:eq])]
			if !ok {
				key = string(rest[:eq])
				b.keys[key] = key
			}
			val, n, ok := b.unquoteLabelValue(rest[eq+2:])
			if !ok {
				return nil, nil, 0, false
			}
			labels = append(labels, otlpLabel{key, val})
			rest = rest[eq+2+n:]
			if len(rest) > 0 && rest[0] == ',' {
				rest = rest[1:]
			}
		}
		if len(rest) == 0 {
			return nil, nil, 0, false
		}
		rest = rest[1:]
	}
	b.labels = labels

	rest = bytes.TrimLeft(rest, " ")
	// A timestamp may follow the value; the data point carries the time of
	// the export instead.
	if sp := bytes.IndexByte(rest, ' '); sp >= 0 {
		rest = rest[:sp]
	}
	value, err := strconv.ParseFloat(string(rest), 64)
	if err != nil {
		return nil, nil, 0, false
	}
	return name, labels, value, true
}

// unquoteLabelValue returns the label value that starts after an opening quote,
// with the escaping of backslashes, quotes and newlines reversed, and the number
// of bytes up to and including its closing quote.
func (b *otlpBatcher) unquoteLabelValue(quoted []byte) (value string, n int, ok bool) {
	escaped := false
	for i := 0; i < len(quoted); i++ {
		switch quoted[i] {
		case '\\':
			escaped = true
			i++
		case '"':
			if escaped {
				return labelValueUnescaper.Replace(string(quoted[:i])), i + 1, true
			}
			// Values repeat a lot, e.g. the namespace, pod and uid on every
			// family of an object, so intern them rather than allocate each.
			value, ok := b.values[string(quoted[:i])]
			if !ok {
				value = string(quoted[:i])
				b.values[value] = value
			}
			return value, i + 1, true
		}
	}
	return "", 0, false
}

// labelValueUnescaper reverses the escaping pkg/metric applies to label values.
var labelValueUnescaper = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\n`, "\n")
