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
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/testutil"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	ksmmetric "k8s.io/kube-state-metrics/v2/pkg/metric"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// recordingClient records every request it is handed, simplified. The batcher
// drops a request's messages once Export returns, so they are copied.
// fail, if set, returns the error for the nth request, counting from 1.
// schemas holds the schema URL of each resource, and duplicates the resource
// attribute keys that occurred more than once on a resource.
type recordingClient struct {
	mu         sync.Mutex
	requests   [][]recordedMetric
	resources  [][]map[string]string
	schemas    [][]string
	duplicates []string
	fail       func(n int) error
}

type recordedMetric struct {
	name, description, unit string
	cumulative, monotonic   bool
	// resource is the index of the metric's resource in the request.
	resource int
	points   []recordedPoint
}

type recordedPoint struct {
	attrs       map[string]string
	value       float64
	time, start uint64
}

func (c *recordingClient) Export(_ context.Context, req *collectormetrics.ExportMetricsServiceRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var request []recordedMetric
	var resources []map[string]string
	var schemas []string
	for i, rm := range req.GetResourceMetrics() {
		attrs := rm.GetResource().GetAttributes()
		resources = append(resources, attrMap(attrs))
		if len(resources[i]) != len(attrs) {
			for j, kv := range attrs {
				if slices.ContainsFunc(attrs[:j], func(o *commonpb.KeyValue) bool { return o.GetKey() == kv.GetKey() }) {
					c.duplicates = append(c.duplicates, kv.GetKey())
				}
			}
		}
		schemas = append(schemas, rm.GetSchemaUrl())
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				r := recordedMetric{name: m.GetName(), description: m.GetDescription(), unit: m.GetUnit(), resource: i}
				points := m.GetGauge().GetDataPoints()
				if sum := m.GetSum(); sum != nil {
					r.cumulative, r.monotonic = true, sum.GetIsMonotonic()
					points = sum.GetDataPoints()
				}
				for _, dp := range points {
					r.points = append(r.points, recordedPoint{attrs: attrMap(dp.GetAttributes()), value: dp.GetAsDouble(), time: dp.GetTimeUnixNano(), start: dp.GetStartTimeUnixNano()})
				}
				request = append(request, r)
			}
		}
	}
	c.requests = append(c.requests, request)
	c.resources = append(c.resources, resources)
	c.schemas = append(c.schemas, schemas)
	if c.fail != nil {
		return c.fail(len(c.requests))
	}
	return nil
}

func (c *recordingClient) Shutdown(context.Context) error { return nil }

func attrMap(kvs []*commonpb.KeyValue) map[string]string {
	m := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		m[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return m
}

// newTestHTTPClient returns an OTLP/HTTP client that sends uncompressed to url.
// It does not read the OTEL_EXPORTER_OTLP_* variables of the test process.
func newTestHTTPClient(t testing.TB, url string) otlpClient {
	t.Helper()
	c, err := newOTLPHTTPClient(otlpClientConfig{endpoint: strings.TrimPrefix(url, "http://"), urlPath: otlpDefaultURLPath, insecure: true, timeout: otlpRequestTimeout})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newOTLPTestHandler(t testing.TB, stores ...*metricsstore.MetricsStore) *MetricsHandler {
	t.Helper()
	stub := &stubStoreBuilder{buildWriters: metricsstore.MetricsWriterList{metricsstore.NewMetricsWriter("test", stores...)}}
	h := New(&options.Options{}, fake.NewSimpleClientset(), stub, false)
	h.ConfigureSharding(context.Background(), 0, 1)
	return h
}

func testPod(uid string) *v1.Pod {
	return &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: uid, Namespace: "ns"}}
}

func TestExportOTLPConvertsRenderedFamilies(t *testing.T) {
	headers := []string{
		"# HELP kube_test_restarts_total Restarts.\n# TYPE kube_test_restarts_total counter",
		"# HELP kube_test_value A value,\\nover two lines.\n# TYPE kube_test_value gauge",
		"# HELP kube_test_info Information.\n# TYPE kube_test_info info",
		"# HELP kube_test_phase Phase.\n# TYPE kube_test_phase stateset",
		"# HELP kube_test_histogram Not supported.\n# TYPE kube_test_histogram histogram",
	}
	gen := func(obj any) []ksmmetric.FamilyInterface {
		name := string(obj.(*v1.Pod).UID)
		family := func(name string, keys, values []string, value float64) *ksmmetric.Family {
			return &ksmmetric.Family{Name: name, Metrics: []*ksmmetric.Metric{{LabelKeys: keys, LabelValues: values, Value: value}}}
		}
		return []ksmmetric.FamilyInterface{
			family("kube_test_restarts_total", []string{"pod"}, []string{name}, 3),
			family("kube_test_value", []string{"pod", "note"}, []string{name, "a \"quoted\" {value},\nwith a \\ backslash"}, 0.5),
			family("kube_test_info", []string{"pod"}, []string{name}, 1),
			family("kube_test_phase", nil, nil, 0),
			family("kube_test_histogram", []string{"pod"}, []string{name}, 1),
		}
	}
	store := metricsstore.NewMetricsStore(headers, gen)
	for _, uid := range []string{"a", "b"} {
		if err := store.Add(testPod(uid)); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Unix(1700000000, 0)
	exp := &recordingClient{}
	if err := newOTLPTestHandler(t, store).exportOTLP(context.Background(), otlpExport{client: exp, maxBytes: otlpMaxRequestBytes}, now); err != nil {
		t.Fatal(err)
	}

	if len(exp.requests) != 1 {
		t.Fatalf("expected one request, got %d", len(exp.requests))
	}
	got := map[string]recordedMetric{}
	var order []string
	for _, m := range exp.requests[0] {
		got[m.name] = m
		order = append(order, m.name)
	}
	if want := "kube_test_restarts_total kube_test_value kube_test_info kube_test_phase"; strings.Join(order, " ") != want {
		t.Fatalf("metrics = %q, want one metric per supported family in header order, %q", strings.Join(order, " "), want)
	}

	for _, name := range order {
		m := got[name]
		if len(m.points) != 2 {
			t.Errorf("%s: %d data points, want one per object", name, len(m.points))
		}
		if wantCumulative := name == "kube_test_restarts_total"; m.cumulative != wantCumulative {
			t.Errorf("%s: cumulative = %v, want %v", name, m.cumulative, wantCumulative)
		}
		for _, dp := range m.points {
			if dp.time != uint64(now.UnixNano()) {
				t.Errorf("%s: time = %v, want %v", name, dp.time, now)
			}
			// The counters count from a point the rendered line does not
			// carry, so no start time is claimed.
			if dp.start != 0 {
				t.Errorf("%s: start time = %v, want none", name, dp.start)
			}
		}
	}

	if d := got["kube_test_value"].description; d != "A value,\nover two lines." {
		t.Errorf("description = %q, want the unescaped help text", d)
	}
	dp := got["kube_test_value"].points[0]
	if v := dp.attrs["note"]; v != "a \"quoted\" {value},\nwith a \\ backslash" {
		t.Errorf("note = %q, want the unescaped label value", v)
	}
	if dp.value != 0.5 {
		t.Errorf("value = %v, want 0.5", dp.value)
	}
	if n := len(got["kube_test_phase"].points[0].attrs); n != 0 {
		t.Errorf("a metric without labels has %d attributes", n)
	}
}

// countPoints returns the number of data points in an OTLP export request.
func countPoints(t *testing.T, body []byte) int {
	t.Helper()
	var req collectormetrics.ExportMetricsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				n += len(m.GetGauge().GetDataPoints()) + len(m.GetSum().GetDataPoints())
			}
		}
	}
	return n
}

// A cluster's metrics do not fit in one request a collector accepts, so they
// are split into requests of a bounded size. Checked against the real OTLP/HTTP
// exporter, so that the size estimate is checked against the encoding.
func TestExportOTLPSplitsIntoBoundedRequests(t *testing.T) {
	store := newBenchStore(t, 50, 40)

	var scrape bytes.Buffer
	if err := metricsstore.NewMetricsWriter("test", store).WriteAll(&scrape); err != nil {
		t.Fatal(err)
	}
	wantPoints := 0
	for line := range strings.Lines(scrape.String()) {
		if !strings.HasPrefix(line, "#") {
			wantPoints++
		}
	}

	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
	}))
	defer srv.Close()
	exp := newTestHTTPClient(t, srv.URL)

	const maxBytes = 64 << 10
	now := time.Now()
	if err := newOTLPTestHandler(t, store).exportOTLP(context.Background(), otlpExport{client: exp, maxBytes: maxBytes}, now); err != nil {
		t.Fatal(err)
	}

	if len(bodies) < 2 {
		t.Fatalf("expected the export to be split, got %d requests", len(bodies))
	}
	gotPoints := 0
	for i, body := range bodies {
		if len(body) > maxBytes {
			t.Errorf("request %d is %d bytes, above the %d byte limit", i, len(body), maxBytes)
		}
		gotPoints += countPoints(t, body)
	}
	if gotPoints != wantPoints {
		t.Errorf("exported %d data points, want the %d series a scrape returns", gotPoints, wantPoints)
	}
}

// A request the collector rejects must not hold back the ones after it, and the
// self telemetry, which counts the failures, goes first.
func TestExportOTLPContinuesAfterAFailedRequest(t *testing.T) {
	reg := prometheus.NewRegistry()
	requests := promauto.With(reg).NewCounterVec(prometheus.CounterOpts{Name: "requests_total", Help: "Requests."}, []string{"result"})
	requests.WithLabelValues("success")
	exp := &recordingClient{fail: func(n int) error {
		if n == 2 {
			return errors.New("rejected")
		}
		return nil
	}}
	e := otlpExport{client: exp, self: reg, requests: requests, maxBytes: 16 << 10}

	err := newOTLPTestHandler(t, newBenchStore(t, 100, 40)).exportOTLP(context.Background(), e, time.Now())
	if err == nil || !strings.Contains(err.Error(), "1 of ") {
		t.Fatalf("err = %v, want one failed request reported", err)
	}
	sent := len(exp.requests)
	if sent < 4 {
		t.Errorf("sent %d requests, want the export to go on after the second failed", sent)
	}
	if got := testutil.ToFloat64(requests.WithLabelValues("error")); got != 1 {
		t.Errorf("error requests = %v, want 1", got)
	}
	if got := testutil.ToFloat64(requests.WithLabelValues("success")); got != float64(sent-1) {
		t.Errorf("successful requests = %v, want %d", got, sent-1)
	}
	if first := exp.requests[0]; len(first) != 1 || first[0].name != "requests_total" {
		t.Errorf("first request carried %+v, want only the self telemetry", first)
	}
}

// Against an unreachable collector every request fails slowly; the context
// bounds the export. A request cut short by shutdown is not counted as failed,
// one cut short by the export's deadline is.
func TestExportOTLPStopsWhenTheContextIsDone(t *testing.T) {
	for _, tt := range []struct {
		name       string
		deadline   bool
		wantErrors float64
	}{
		{name: "shutdown", wantErrors: 0},
		{name: "export deadline", deadline: true, wantErrors: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Built first, so that the deadline ends the request rather
			// than the walk before it, which would send none.
			h := newOTLPTestHandler(t, newBenchStore(t, 100, 40))
			ctx, cancel := context.WithCancel(context.Background())
			if tt.deadline {
				ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
			}
			defer cancel()
			exp := &recordingClient{fail: func(int) error {
				if !tt.deadline {
					cancel()
				}
				<-ctx.Done()
				return ctx.Err()
			}}
			requests := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "requests_total", Help: "Requests."}, []string{"result"})
			e := otlpExport{client: exp, requests: requests, maxBytes: 16 << 10}

			if err := h.exportOTLP(ctx, e, time.Now()); err == nil {
				t.Fatal("expected the export to fail")
			}
			if len(exp.requests) != 1 {
				t.Errorf("sent %d requests, want the export to stop once the context is done", len(exp.requests))
			}
			if got := testutil.ToFloat64(requests.WithLabelValues("error")); got != tt.wantErrors {
				t.Errorf("error requests = %v, want %v", got, tt.wantErrors)
			}
		})
	}
}

// Two families of the same name but different types, e.g. from two custom
// resource configs, must not be merged into one OTLP metric of the first's type.
func TestExportOTLPSkipsAFamilyWhoseTypeConflicts(t *testing.T) {
	newStore := func(typ string, value float64) *metricsstore.MetricsStore {
		gen := func(any) []ksmmetric.FamilyInterface {
			return []ksmmetric.FamilyInterface{&ksmmetric.Family{Name: "kube_x", Type: ksmmetric.Type(typ), Metrics: []*ksmmetric.Metric{{Value: value}}}}
		}
		s := metricsstore.NewMetricsStore([]string{"# HELP kube_x X.\n# TYPE kube_x " + typ}, gen)
		if err := s.Add(testPod(typ)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	stub := &stubStoreBuilder{buildWriters: metricsstore.MetricsWriterList{
		metricsstore.NewMetricsWriter("a", newStore("gauge", 1)),
		metricsstore.NewMetricsWriter("b", newStore("counter", 2)),
		metricsstore.NewMetricsWriter("c", newStore("info", 1)),
	}}
	h := New(&options.Options{}, fake.NewSimpleClientset(), stub, false)
	h.ConfigureSharding(context.Background(), 0, 1)

	exp := &recordingClient{}
	if err := h.exportOTLP(context.Background(), otlpExport{client: exp, maxBytes: otlpMaxRequestBytes}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(exp.requests) != 1 || len(exp.requests[0]) != 1 {
		t.Fatalf("requests = %+v, want one metric", exp.requests)
	}
	m := exp.requests[0][0]
	// The gauge and the info family both go out as a gauge; the counter
	// would be a sum, so it is skipped.
	if m.cumulative || len(m.points) != 2 {
		t.Errorf("kube_x: cumulative %v with %d points, want a gauge with the gauge's and the info's point", m.cumulative, len(m.points))
	}
}

// An export whose context has ended stops reading the stores, even ones that
// would send nothing, and reports why.
func TestExportOTLPStopsReadingStoresOnceTheContextIsDone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	exp := &recordingClient{}
	err := newOTLPTestHandler(t, newBenchStore(t, 10, 2)).exportOTLP(ctx, otlpExport{client: exp, maxBytes: otlpMaxRequestBytes}, time.Now())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the context's", err)
	}
	if len(exp.requests) != 0 {
		t.Errorf("sent %d requests after the context ended", len(exp.requests))
	}
}

func TestExportOTLPWithoutObjectsSendsNothing(t *testing.T) {
	exp := &recordingClient{}
	now := time.Now()
	store := metricsstore.NewMetricsStore([]string{"# HELP kube_x X.\n# TYPE kube_x gauge"}, nil)
	if err := newOTLPTestHandler(t, store).exportOTLP(context.Background(), otlpExport{client: exp, maxBytes: otlpMaxRequestBytes}, now); err != nil {
		t.Fatal(err)
	}
	if len(exp.requests) != 0 {
		t.Errorf("sent %d requests for an empty store", len(exp.requests))
	}
}

func TestParseLineRejectsMalformedLines(t *testing.T) {
	b := newOTLPBatcher(context.Background(), otlpExport{}, time.Time{})
	for _, line := range []string{
		`kube_x{a="1"`,
		`kube_x{a="1} 1`,
		`kube_x{a=1} 1`,
		`kube_x{a="1"} one`,
		`{a="1"} 1`,
	} {
		if _, _, _, ok := b.parseLine([]byte(line)); ok {
			t.Errorf("parseLine(%q) succeeded, want it rejected", line)
		}
	}
	for line, want := range map[string]float64{
		`kube_x 2`:                 2,
		`kube_x{} 3`:               3,
		`kube_x{a="1",b="2"} 4`:    4,
		`kube_x{a="1"} 5 12345678`: 5,
		`kube_x +Inf`:              math.Inf(1),
	} {
		_, _, got, ok := b.parseLine([]byte(line))
		if !ok || got != want {
			t.Errorf("parseLine(%q) = %v, %v, want %v", line, got, ok, want)
		}
	}
}

func BenchmarkExportOTLP(b *testing.B) {
	for _, mode := range []string{otlpModePrometheus, otlpModeSemconv} {
		b.Run(mode, func(b *testing.B) {
			// The bench objects carry the labels of pods and their
			// containers, so the semconv mode gives each a resource.
			stub := &stubStoreBuilder{buildWriters: metricsstore.MetricsWriterList{metricsstore.NewMetricsWriter("pods", newBenchStore(b, 1000, 40))}}
			h := New(&options.Options{}, fake.NewSimpleClientset(), stub, false)
			h.ConfigureSharding(context.Background(), 0, 1)

			var requests, maxBody, total int64
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				n, _ := io.Copy(io.Discard, r.Body)
				requests++
				total += n
				maxBody = max(maxBody, n)
			}))
			defer srv.Close()

			e := otlpExport{client: newTestHTTPClient(b, srv.URL), mode: mode, maxBytes: otlpMaxRequestBytes}
			b.ReportAllocs()
			for b.Loop() {
				if err := h.exportOTLP(context.Background(), e, time.Now()); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(requests)/float64(b.N), "req/op")
			b.ReportMetric(float64(maxBody), "max-req-bytes")
			b.ReportMetric(float64(total)/float64(b.N), "wire-bytes/op")
		})
	}
}
