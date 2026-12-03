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
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"

	ksmmetric "k8s.io/kube-state-metrics/v2/pkg/metric"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// testFamily is a family as kube-state-metrics renders it, with lines that
// depend on the name of the object.
type testFamily struct {
	name, typ string
	lines     func(object string) []testLine
}

type testLine struct {
	labels map[string]string
	value  float64
}

func line(value float64, kv ...string) testLine {
	labels := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		labels[kv[i]] = kv[i+1]
	}
	return testLine{labels: labels, value: value}
}

// testWriter returns a writer for resource whose store holds an object per
// name, with the given families.
func testWriter(t *testing.T, resource string, families []testFamily, names ...string) *metricsstore.MetricsWriter {
	t.Helper()
	headers := make([]string, len(families))
	for i, f := range families {
		headers[i] = "# HELP " + f.name + " " + f.name + ".\n# TYPE " + f.name + " " + f.typ
	}
	gen := func(obj any) []ksmmetric.FamilyInterface {
		name := obj.(*v1.Pod).Name
		out := make([]ksmmetric.FamilyInterface, len(families))
		for i, f := range families {
			fam := &ksmmetric.Family{Name: f.name, Type: ksmmetric.Type(f.typ)}
			for _, l := range f.lines(name) {
				keys := slices.Sorted(maps.Keys(l.labels))
				values := make([]string, len(keys))
				for j, k := range keys {
					values[j] = l.labels[k]
				}
				fam.Metrics = append(fam.Metrics, &ksmmetric.Metric{LabelKeys: keys, LabelValues: values, Value: l.value})
			}
			out[i] = fam
		}
		return out
	}
	store := metricsstore.NewMetricsStore(headers, gen)
	for _, name := range names {
		if err := store.Add(testPod(name)); err != nil {
			t.Fatal(err)
		}
	}
	return metricsstore.NewMetricsWriter(resource, store)
}

// exportSemconv exports the writers in the semconv mode and returns the one
// request it sends. kube-state-metrics' own resource carries the k8s.*
// attributes of its pod, as the OpenTelemetry operator sets them; they must
// not end up on the objects' resources.
func exportSemconv(t *testing.T, writers ...*metricsstore.MetricsWriter) ([]recordedMetric, []map[string]string) {
	t.Helper()
	h := New(&options.Options{}, fake.NewSimpleClientset(), &stubStoreBuilder{buildWriters: writers}, false)
	h.ConfigureSharding(context.Background(), 0, 1)
	client := &recordingClient{}
	e := otlpExport{
		client: client,
		mode:   otlpModeSemconv,
		resource: []*commonpb.KeyValue{
			stringKV("service.name", "kube-state-metrics"), stringKV("k8s.cluster.name", "prod"),
			stringKV("k8s.namespace.name", "monitoring"), stringKV("k8s.pod.name", "ksm-0"), stringKV("k8s.container.name", "ksm"),
		},
		maxBytes: otlpMaxRequestBytes,
	}
	if err := h.exportOTLP(context.Background(), e, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(client.requests) != 1 {
		t.Fatalf("sent %d requests, want 1", len(client.requests))
	}
	if len(client.duplicates) > 0 {
		t.Errorf("resource attributes %v occur more than once on a resource", client.duplicates)
	}
	resources := client.resources[0]
	for i, res := range resources {
		// Only the resources of objects follow the conventions.
		objectResource := res["k8s.namespace.name"] != "monitoring"
		if want := map[bool]string{true: otlpSchemaURL}[objectResource]; client.schemas[0][i] != want {
			t.Errorf("resource %v has schema URL %q, want %q", res, client.schemas[0][i], want)
		}
		if objectResource && (res["k8s.pod.name"] == "ksm-0" || res["k8s.container.name"] == "ksm" || res["k8s.cluster.name"] != "prod") {
			t.Errorf("object resource %v, want kube-state-metrics' cluster name but not its pod", res)
		}
	}
	return client.requests[0], resources
}

// metricOf returns the metric of the given name on the resource whose
// attributes include match.
func metricOf(t *testing.T, ms []recordedMetric, resources []map[string]string, name string, match map[string]string) recordedMetric {
	t.Helper()
	for _, m := range ms {
		if m.name != name {
			continue
		}
		res := resources[m.resource]
		ok := true
		for k, v := range match {
			if res[k] != v {
				ok = false
			}
		}
		if ok {
			return m
		}
	}
	t.Fatalf("no metric %s on a resource with %v", name, match)
	return recordedMetric{}
}

// pointValues returns the values of a metric's data points by the value of one
// attribute.
func pointValues(m recordedMetric, attr string) map[string]float64 {
	out := map[string]float64{}
	for _, p := range m.points {
		out[p.attrs[attr]] = p.value
	}
	return out
}

func pod(name string, kv ...string) []string {
	return append([]string{"namespace", "ns", "pod", name, "uid", "uid-" + name}, kv...)
}

func TestExportOTLPSemconvPods(t *testing.T) {
	families := []testFamily{
		{"kube_pod_info", "info", func(n string) []testLine {
			return []testLine{line(1, pod(n, "node", "node-1", "pod_ip", "10.0.0.1", "host_ip", "192.168.0.1")...)}
		}},
		{"kube_pod_labels", "info", func(n string) []testLine {
			return []testLine{line(1, pod(n, "label_app_kubernetes_io_name", "web")...)}
		}},
		{"kube_pod_owner", "info", func(n string) []testLine {
			return []testLine{line(1, pod(n, "owner_kind", "ReplicaSet", "owner_name", "web-1", "owner_is_controller", "true")...)}
		}},
		{"kube_pod_created", "gauge", func(n string) []testLine { return []testLine{line(1700000000, pod(n)...)} }},
		{"kube_pod_status_phase", "stateset", func(n string) []testLine {
			var lines []testLine
			for _, phase := range []string{"Pending", "Succeeded", "Failed", "Unknown", "Running"} {
				v := 0.0
				if phase == "Running" {
					v = 1
				}
				lines = append(lines, line(v, pod(n, "phase", phase)...))
			}
			return lines
		}},
		{"kube_pod_container_status_running", "gauge", func(n string) []testLine {
			return []testLine{line(1, pod(n, "container", "app")...), line(0, pod(n, "container", "sidecar")...)}
		}},
		{"kube_pod_container_status_waiting", "gauge", func(n string) []testLine {
			return []testLine{line(0, pod(n, "container", "app")...), line(1, pod(n, "container", "sidecar")...)}
		}},
		{"kube_pod_container_status_waiting_reason", "gauge", func(n string) []testLine {
			return []testLine{line(1, pod(n, "container", "sidecar", "reason", "CrashLoopBackOff")...)}
		}},
		// Without the init container reason families, as with
		// --metric-denylist.
		{"kube_pod_init_container_status_waiting", "gauge", func(n string) []testLine {
			return []testLine{line(1, pod(n, "container", "init")...)}
		}},
		{"kube_pod_container_status_restarts_total", "counter", func(n string) []testLine {
			return []testLine{line(0, pod(n, "container", "app")...), line(7, pod(n, "container", "sidecar")...)}
		}},
		{"kube_pod_container_resource_requests", "gauge", func(n string) []testLine {
			return []testLine{
				line(0.25, pod(n, "container", "app", "node", "node-1", "resource", "cpu", "unit", "core")...),
				line(1<<28, pod(n, "container", "app", "node", "node-1", "resource", "memory", "unit", "byte")...),
				line(1, pod(n, "container", "app", "node", "node-1", "resource", "nvidia_com_gpu", "unit", "integer")...),
			}
		}},
	}
	ms, resources := exportSemconv(t, testWriter(t, "pods", families, "p1"))

	podRes := map[string]string{"k8s.pod.name": "p1"}
	for _, m := range ms {
		res := resources[m.resource]
		if res["service.name"] != "kube-state-metrics" {
			t.Errorf("%s: resource %v lacks kube-state-metrics' own attributes", m.name, res)
		}
	}
	res := resources[metricOf(t, ms, resources, "k8s.pod.status.phase", podRes).resource]
	for k, want := range map[string]string{
		"k8s.namespace.name":                   "ns",
		"k8s.pod.uid":                          "uid-p1",
		"k8s.node.name":                        "node-1",
		"k8s.pod.ip":                           "10.0.0.1",
		"k8s.replicaset.name":                  "web-1",
		"k8s.pod.label.app_kubernetes_io_name": "web",
		"k8s.container.name":                   "",
	} {
		if res[k] != want {
			t.Errorf("pod resource %s = %q, want %q", k, res[k], want)
		}
	}

	phase := metricOf(t, ms, resources, "k8s.pod.status.phase", podRes)
	if !phase.cumulative || phase.monotonic || phase.unit != "{pod}" {
		t.Errorf("k8s.pod.status.phase: cumulative %v monotonic %v unit %q, want an UpDownCounter in {pod}", phase.cumulative, phase.monotonic, phase.unit)
	}
	if got := pointValues(phase, "k8s.pod.status.phase"); len(got) != 5 || got["Running"] != 1 || got["Pending"] != 0 {
		t.Errorf("k8s.pod.status.phase = %v, want all five phases with Running 1", got)
	}

	created := metricOf(t, ms, resources, "kube_pod_created", podRes)
	if len(created.points) != 1 || len(created.points[0].attrs) != 0 {
		t.Errorf("kube_pod_created = %+v, want one point without the labels its resource carries", created.points)
	}
	for _, m := range ms {
		if m.name == "kube_pod_labels" {
			t.Error("kube_pod_labels exported as a metric, want it only in the resource's attributes")
		}
	}

	checkSemconvContainers(t, ms, resources)
}

// checkSemconvContainers checks the container resources of the pod
// TestExportOTLPSemconvPods exports.
func checkSemconvContainers(t *testing.T, ms []recordedMetric, resources []map[string]string) {
	t.Helper()
	app := map[string]string{"k8s.pod.name": "p1", "k8s.container.name": "app"}
	sidecar := map[string]string{"k8s.pod.name": "p1", "k8s.container.name": "sidecar"}
	if got := pointValues(metricOf(t, ms, resources, "k8s.container.status.state", app), "k8s.container.status.state"); got["running"] != 1 || got["waiting"] != 0 {
		t.Errorf("app k8s.container.status.state = %v, want running", got)
	}
	reasons := pointValues(metricOf(t, ms, resources, "k8s.container.status.reason", sidecar), "k8s.container.status.reason")
	// Only the waiting reasons get zeros: the store has no terminated reason
	// family, as with --metric-denylist.
	_, terminated := reasons["OOMKilled"]
	if len(reasons) != 5 || reasons["CrashLoopBackOff"] != 1 || reasons["ErrImagePull"] != 0 || terminated {
		t.Errorf("sidecar k8s.container.status.reason = %v, want the 5 waiting reasons, CrashLoopBackOff 1", reasons)
	}
	if got := pointValues(metricOf(t, ms, resources, "k8s.container.status.reason", app), "k8s.container.status.reason"); len(got) != 5 {
		t.Errorf("app k8s.container.status.reason = %v, want the 5 waiting reasons at 0", got)
	}
	// The init container reason families are absent, so an init container
	// gets no zeros from the regular containers' families.
	metricOf(t, ms, resources, "k8s.container.status.state", map[string]string{"k8s.pod.name": "p1", "k8s.container.name": "init"})
	for _, m := range ms {
		if m.name == "k8s.container.status.reason" && resources[m.resource]["k8s.container.name"] == "init" {
			t.Errorf("init container k8s.container.status.reason = %+v, want none", m.points)
		}
	}
	if m := metricOf(t, ms, resources, "k8s.container.restart.count", sidecar); m.points[0].value != 7 || m.monotonic {
		t.Errorf("sidecar k8s.container.restart.count = %+v, want 7 as an UpDownCounter", m)
	}
	if m := metricOf(t, ms, resources, "k8s.container.cpu.request.desired", app); m.points[0].value != 0.25 || m.unit != "{cpu}" || len(m.points[0].attrs) != 0 {
		t.Errorf("app k8s.container.cpu.request.desired = %+v, want 0.25 {cpu} without attributes", m)
	}
	if m := metricOf(t, ms, resources, "k8s.container.memory.request.desired", app); m.points[0].value != 1<<28 || m.unit != "By" {
		t.Errorf("app k8s.container.memory.request.desired = %+v, want 256Mi in By", m)
	}
	gpu := metricOf(t, ms, resources, "kube_pod_container_resource_requests", app)
	if len(gpu.points) != 1 || gpu.points[0].attrs["resource"] != "nvidia_com_gpu" || gpu.points[0].attrs["pod"] != "" {
		t.Errorf("kube_pod_container_resource_requests = %+v, want only the GPU request, passed through without identity labels", gpu.points)
	}
}

func TestExportOTLPSemconvOtherKinds(t *testing.T) {
	quota := []testFamily{{"kube_resourcequota", "gauge", func(n string) []testLine {
		q := func(v float64, resource, typ string) testLine {
			return line(v, "namespace", "ns", "resourcequota", n, "resource", resource, "type", typ)
		}
		return []testLine{
			q(4, "limits.cpu", "hard"),
			q(1<<30, "requests.memory", "used"),
			q(1<<40, "gold.storageclass.storage.k8s.io/requests.storage", "hard"),
			q(1<<30, "hugepages-2Mi", "hard"),
			q(10, "cpu", "hard"),
			q(20, "requests.cpu", "hard"),
			q(3, "count/deployments.apps", "used"),
			q(2, "requests.nvidia.com/gpu", "hard"),
		}
	}}}
	hpa := []testFamily{{"kube_horizontalpodautoscaler_spec_target_metric", "gauge", func(n string) []testLine {
		return []testLine{
			line(80, "namespace", "ns", "horizontalpodautoscaler", n, "metric_name", "cpu", "metric_target_type", "utilization", "container", "app"),
			line(5, "namespace", "ns", "horizontalpodautoscaler", n, "metric_name", "cpu", "metric_target_type", "value", "container", ""),
			line(100, "namespace", "ns", "horizontalpodautoscaler", n, "metric_name", "requests_per_second", "metric_target_type", "value", "container", ""),
		}
	}}}
	job := []testFamily{{"kube_job_status_failed", "gauge", func(n string) []testLine {
		if n == "counted" {
			return []testLine{line(2, "namespace", "ns", "job_name", n, "reason", "")}
		}
		return []testLine{line(1, "namespace", "ns", "job_name", n, "reason", "BackoffLimitExceeded")}
	}}}
	namespace := []testFamily{{"kube_namespace_status_phase", "gauge", func(n string) []testLine {
		return []testLine{line(1, "namespace", n, "phase", "Active"), line(0, "namespace", n, "phase", "Terminating")}
	}}}
	service := []testFamily{
		{"kube_service_spec_type", "gauge", func(n string) []testLine {
			return []testLine{line(1, "namespace", "ns", "service", n, "uid", "uid-"+n, "type", map[string]string{"lb": "LoadBalancer", "cip": "ClusterIP"}[n])}
		}},
		{"kube_service_status_load_balancer_ingress", "gauge", func(string) []testLine { return nil }},
	}
	configmap := []testFamily{{"kube_configmap_info", "gauge", func(n string) []testLine {
		return []testLine{line(1, "namespace", "ns", "configmap", n)}
	}}}

	ms, resources := exportSemconv(t,
		testWriter(t, "resourcequotas", quota, "q"),
		testWriter(t, "horizontalpodautoscalers", hpa, "h"),
		testWriter(t, "jobs", job, "counted", "reasoned"),
		testWriter(t, "namespaces", namespace, "ns"),
		testWriter(t, "services", service, "lb", "cip"),
		testWriter(t, "configmaps", configmap, "c"),
	)

	q := map[string]string{"k8s.resourcequota.name": "q", "k8s.namespace.name": "ns"}
	for name, want := range map[string]float64{
		"k8s.resourcequota.cpu.limit.hard":              4,
		"k8s.resourcequota.memory.request.used":         1 << 30,
		"k8s.resourcequota.storage.request.hard":        1 << 40,
		"k8s.resourcequota.hugepage_count.request.hard": 512,
		"k8s.resourcequota.cpu.request.hard":            20,
		"k8s.resourcequota.object_count.used":           3,
	} {
		if m := metricOf(t, ms, resources, name, q); m.points[0].value != want {
			t.Errorf("%s = %v, want %v", name, m.points[0].value, want)
		}
	}
	if a := metricOf(t, ms, resources, "k8s.resourcequota.storage.request.hard", q).points[0].attrs; a["k8s.storageclass.name"] != "gold" {
		t.Errorf("storage quota attributes = %v, want the storage class", a)
	}
	if a := metricOf(t, ms, resources, "k8s.resourcequota.hugepage_count.request.hard", q).points[0].attrs; a["k8s.hugepage.size"] != "2Mi" {
		t.Errorf("huge page quota attributes = %v, want the page size", a)
	}
	if a := metricOf(t, ms, resources, "k8s.resourcequota.object_count.used", q).points[0].attrs; a["k8s.resourcequota.resource_name"] != "count/deployments.apps" {
		t.Errorf("object count quota attributes = %v, want the resource name", a)
	}
	// An extended resource has no metric of the conventions, and cpu is
	// passed through next to requests.cpu.
	if got := pointValues(metricOf(t, ms, resources, "kube_resourcequota", q), "resource"); len(got) != 2 || got["requests.nvidia.com/gpu"] != 2 || got["cpu"] != 10 {
		t.Errorf("passed through quota resources = %v, want the GPU and cpu", got)
	}

	h := map[string]string{"k8s.hpa.name": "h"}
	cpu := metricOf(t, ms, resources, "k8s.hpa.metric.target.cpu.average_utilization", h)
	if a := cpu.points[0].attrs; cpu.points[0].value != 80 || a["k8s.hpa.metric.type"] != "ContainerResource" || a["k8s.container.name"] != "app" {
		t.Errorf("HPA CPU target = %+v, want 80 for container app", cpu.points[0])
	}
	// Only custom metrics take a value target, even one named cpu.
	other := pointValues(metricOf(t, ms, resources, "kube_horizontalpodautoscaler_spec_target_metric", h), "metric_name")
	if len(other) != 2 || other["requests_per_second"] != 100 || other["cpu"] != 5 {
		t.Errorf("other HPA targets = %v, want both value targets passed through", other)
	}

	lb := metricOf(t, ms, resources, "k8s.service.load_balancer.ingress.count", map[string]string{"k8s.service.name": "lb"})
	if lb.points[0].value != 0 {
		t.Errorf("load balancer ingress count = %v, want 0 for a LoadBalancer service without ingress", lb.points[0].value)
	}
	for _, m := range ms {
		if m.name == "k8s.service.load_balancer.ingress.count" && resources[m.resource]["k8s.service.name"] == "cip" {
			t.Error("a ClusterIP service has a load balancer ingress count")
		}
	}

	if m := metricOf(t, ms, resources, "k8s.job.pod.failed", map[string]string{"k8s.job.name": "counted"}); m.points[0].value != 2 {
		t.Errorf("k8s.job.pod.failed = %v, want the count", m.points[0].value)
	}
	if m := metricOf(t, ms, resources, "kube_job_status_failed", map[string]string{"k8s.job.name": "reasoned"}); m.points[0].attrs["reason"] != "BackoffLimitExceeded" {
		t.Errorf("kube_job_status_failed with a reason = %+v, want it passed through", m.points[0])
	}

	ns := metricOf(t, ms, resources, "k8s.namespace.phase", map[string]string{"k8s.namespace.name": "ns"})
	if got := pointValues(ns, "k8s.namespace.phase"); got["active"] != 1 || got["terminating"] != 0 {
		t.Errorf("k8s.namespace.phase = %v, want lower-cased phases", got)
	}

	// Kinds the conventions do not cover are exported as in the Prometheus
	// mode, on kube-state-metrics' own resource.
	cm := metricOf(t, ms, resources, "kube_configmap_info", map[string]string{"service.name": "kube-state-metrics"})
	if a := cm.points[0].attrs; a["configmap"] != "c" || a["namespace"] != "ns" {
		t.Errorf("kube_configmap_info attributes = %v, want all its labels", a)
	}
	if res := resources[cm.resource]; len(res) != 5 || res["k8s.pod.name"] != "ksm-0" {
		t.Errorf("kube_configmap_info resource = %v, want only kube-state-metrics' own", resources[cm.resource])
	}
}

// attrOrderClient records the attribute keys of every resource, in order.
type attrOrderClient struct {
	keys [][]string
}

func (c *attrOrderClient) Export(_ context.Context, req *collectormetrics.ExportMetricsServiceRequest) error {
	for _, rm := range req.GetResourceMetrics() {
		var keys []string
		for _, kv := range rm.GetResource().GetAttributes() {
			keys = append(keys, kv.GetKey())
		}
		c.keys = append(c.keys, keys)
	}
	return nil
}

func (c *attrOrderClient) Shutdown(context.Context) error { return nil }

// The attributes of a resource come in the same order on every export, so
// that the requests of two exports of the same objects are the same.
func TestExportOTLPSemconvAttributeOrderIsStable(t *testing.T) {
	w := testWriter(t, "pods", []testFamily{
		{"kube_pod_info", "info", func(n string) []testLine {
			return []testLine{line(1, pod(n, "node", "node-1", "pod_ip", "10.0.0.1")...)}
		}},
	}, "p")
	h := New(&options.Options{}, fake.NewSimpleClientset(), &stubStoreBuilder{buildWriters: metricsstore.MetricsWriterList{w}}, false)
	h.ConfigureSharding(context.Background(), 0, 1)

	var first []string
	for i := range 20 {
		client := &attrOrderClient{}
		e := otlpExport{client: client, mode: otlpModeSemconv, maxBytes: otlpMaxRequestBytes}
		if err := h.exportOTLP(context.Background(), e, time.Now()); err != nil {
			t.Fatal(err)
		}
		if len(client.keys) != 1 {
			t.Fatalf("export %d: %d resources, want 1", i, len(client.keys))
		}
		if i == 0 {
			first = client.keys[0]
			continue
		}
		if !slices.Equal(client.keys[0], first) {
			t.Fatalf("export %d: attribute keys %v, export 0: %v", i, client.keys[0], first)
		}
	}
	if want := []string{"k8s.namespace.name", "k8s.pod.name", "k8s.pod.uid", "k8s.node.name", "k8s.pod.ip"}; !slices.Equal(first, want) {
		t.Errorf("attribute keys %v, want %v", first, want)
	}
}
