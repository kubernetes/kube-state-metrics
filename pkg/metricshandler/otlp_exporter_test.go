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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	"k8s.io/apimachinery/pkg/util/wait"

	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// resource.Environment() carries OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES, which
// is how cluster identity is attached in a multi-cluster setup. Our own values
// must not paper over it.
func TestOTLPResourceRespectsEnvironment(t *testing.T) {
	attrOf := func(res *resource.Resource, key string) (string, bool) {
		for _, kv := range res.Attributes() {
			if string(kv.Key) == key {
				return kv.Value.AsString(), true
			}
		}
		return "", false
	}

	t.Run("defaults to our own service name", func(t *testing.T) {
		res := otlpResource(&options.Options{})
		got, ok := attrOf(res, "service.name")
		if !ok || got != "kube-state-metrics" {
			t.Errorf("service.name = %q (present=%v), want %q", got, ok, "kube-state-metrics")
		}
		if _, ok := attrOf(res, "service.version"); !ok {
			t.Error("service.version missing")
		}
	})

	// Every shard would otherwise report the same resource identity, so
	// Prometheus would fold N writers into one target_info series.
	t.Run("identifies the replica", func(t *testing.T) {
		res := otlpResource(&options.Options{Pod: "kube-state-metrics-2"})
		got, ok := attrOf(res, "service.instance.id")
		if !ok || got != "kube-state-metrics-2" {
			t.Errorf("service.instance.id = %q (present=%v), want the pod name", got, ok)
		}
	})

	t.Run("falls back to the hostname", func(t *testing.T) {
		res := otlpResource(&options.Options{})
		host, err := os.Hostname()
		if err != nil {
			t.Skip("hostname unavailable")
		}
		if got, ok := attrOf(res, "service.instance.id"); !ok || got != host {
			t.Errorf("service.instance.id = %q (present=%v), want the hostname %q", got, ok, host)
		}
	})

	t.Run("keeps an explicit service name", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "ksm-prod")
		if got, _ := attrOf(otlpResource(&options.Options{}), "service.name"); got != "ksm-prod" {
			t.Errorf("service.name = %q, want the one from OTEL_SERVICE_NAME", got)
		}
		base := resource.NewSchemaless(attribute.String("service.name", "ksm-prod"))
		if !hasServiceName(base) {
			t.Fatal("an explicit service.name should be recognised")
		}
	})

	// resource.Environment() adds no fallback name, so one that looks like it
	// was set explicitly.
	t.Run("keeps an explicit service name that looks like the fallback", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "unknown_service_prod")
		if got, _ := attrOf(otlpResource(&options.Options{}), "service.name"); got != "unknown_service_prod" {
			t.Errorf("service.name = %q, want the one from OTEL_SERVICE_NAME", got)
		}
	})
}

// Building the exporter does not contact the collector, so a failure is a
// misconfiguration and ends the run at startup instead of being retried.
func TestRunOTLPExportFailsOnAnEndpointURL(t *testing.T) {
	m := &MetricsHandler{opts: &options.Options{
		EnableOTLPExport: true,
		OTLPEndpoint:     "https://example.com:4318/v1/metrics",
		OTLPProtocol:     "http",
		OTLPInterval:     time.Second,
		OTLPCompression:  "none",
	}}

	err := m.RunOTLPExport(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "without a scheme or path") {
		t.Errorf("err = %v, want the endpoint rejected", err)
	}
}

// The first export goes out once the stores have synced rather than an interval
// in, and a last one goes out on shutdown.
func TestRunOTLPExportExportsOnSyncAndOnShutdown(t *testing.T) {
	var (
		mu        sync.Mutex
		requests  int
		encodings []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
		encodings = append(encodings, r.Header.Get("Content-Encoding"))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}

	store := newBenchStore(t, 0, 2)
	h := newOTLPTestHandler(t, store)
	h.opts = &options.Options{
		EnableOTLPExport: true,
		OTLPEndpoint:     u.Host,
		OTLPProtocol:     "http",
		OTLPInsecure:     true,
		// Far longer than the test: any export before shutdown is the one
		// triggered by the sync.
		OTLPInterval:    time.Hour,
		OTLPCompression: "none",
	}

	// Poll fast, so the test need not wait for real poll intervals.
	defer func(d time.Duration) { otlpSyncPollInterval = d }(otlpSyncPollInterval)
	otlpSyncPollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	// Stops the exporter when the test fails before it does.
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.RunOTLPExport(ctx, nil) }()

	// Objects stored before the initial list completes, as Replace does,
	// must not count as synced.
	if err := store.Add(testPod("early")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * otlpSyncPollInterval)
	if n := sent(); n != 0 {
		t.Fatalf("sent %d requests before the stores synced", n)
	}
	if err := store.Replace([]any{testPod("a"), testPod("b")}, "1"); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return sent() > 0, nil
	}); err != nil {
		t.Fatal("no export once the stores synced")
	}
	afterSync := sent()

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunOTLPExport returned %v", err)
	}
	if sent() <= afterSync {
		t.Error("no final export on shutdown")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, enc := range encodings {
		if enc != "" {
			t.Errorf("request sent with Content-Encoding %q, want none", enc)
		}
	}
}

// A store that never syncs, e.g. for an API the cluster does not serve, holds
// the first export back for an interval, but not the final one once exports
// have gone out without it.
func TestRunOTLPExportFinalExportWithAStoreThatNeverSyncs(t *testing.T) {
	var (
		mu       sync.Mutex
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}

	// Objects are added but Replace never runs, so the store never syncs.
	store := newBenchStore(t, 0, 2)
	if err := store.Add(testPod("a")); err != nil {
		t.Fatal(err)
	}
	h := newOTLPTestHandler(t, store)
	h.opts = &options.Options{
		EnableOTLPExport: true,
		OTLPEndpoint:     u.Host,
		OTLPProtocol:     "http",
		OTLPInsecure:     true,
		OTLPInterval:     100 * time.Millisecond,
		OTLPCompression:  "none",
	}
	defer func(d time.Duration) { otlpSyncPollInterval = d }(otlpSyncPollInterval)
	otlpSyncPollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.RunOTLPExport(ctx, nil) }()

	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return sent() > 0, nil
	}); err != nil {
		cancel()
		<-done
		t.Fatal("no export after the first interval")
	}
	// Stop between two ticks, so that only the final export can add a request.
	time.Sleep(20 * time.Millisecond)
	before := sent()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunOTLPExport returned %v", err)
	}
	if sent() <= before {
		t.Error("no final export on shutdown although exports already ran")
	}
}

// Stores that sync only after the first interval are exported once they do,
// not an interval after the partial export.
func TestRunOTLPExportExportsOnALateSync(t *testing.T) {
	var (
		mu       sync.Mutex
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests++
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}

	store := newBenchStore(t, 0, 2)
	if err := store.Add(testPod("early")); err != nil {
		t.Fatal(err)
	}
	h := newOTLPTestHandler(t, store)
	h.opts = &options.Options{
		EnableOTLPExport: true,
		OTLPEndpoint:     u.Host,
		OTLPProtocol:     "http",
		OTLPInsecure:     true,
		OTLPInterval:     time.Second,
		OTLPCompression:  "none",
	}
	defer func(d time.Duration) { otlpSyncPollInterval = d }(otlpSyncPollInterval)
	otlpSyncPollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.RunOTLPExport(ctx, nil) }()
	defer func() {
		cancel()
		<-done
	}()

	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return sent() > 0, nil
	}); err != nil {
		t.Fatal("no partial export after the first interval")
	}
	partial := sent()
	if err := store.Replace([]any{testPod("a")}, "1"); err != nil {
		t.Fatal(err)
	}
	// Well before the next tick, an interval after the partial export.
	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 500*time.Millisecond, true, func(context.Context) (bool, error) {
		return sent() > partial, nil
	}); err != nil {
		t.Error("no export once the stores synced after the first interval")
	}
}

// The data is not built by the OpenTelemetry SDK, so the resource must not
// claim it was.
func TestOTLPResourceHasNoSDKAttributes(t *testing.T) {
	for _, kv := range otlpResource(&options.Options{}).Attributes() {
		if strings.HasPrefix(string(kv.Key), "telemetry.sdk.") {
			t.Errorf("unexpected resource attribute %s=%s", kv.Key, kv.Value.String())
		}
	}
}
