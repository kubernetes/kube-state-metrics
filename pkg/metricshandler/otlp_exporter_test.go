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
	"errors"
	"os"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"

	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// resource.Default() carries OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES, which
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
		// resource.Default caches on first use, so this only exercises the
		// merge when it is the first call in the process. Assert the mechanism
		// instead: an environment-provided name must survive.
		base := resource.NewWithAttributes(
			resource.Default().SchemaURL(),
			attribute.String("service.name", "ksm-prod"),
		)
		if !hasServiceName(base) {
			t.Fatal("an explicit service.name should be recognised")
		}
		if hasServiceName(resource.NewWithAttributes(
			resource.Default().SchemaURL(),
			attribute.String("service.name", "unknown_service:kube-state-metrics"),
		)) {
			t.Error("the unknown_service placeholder must not count as explicit")
		}
	})
}

// A failure to build the exporter must not end the run group actor, because the
// group interrupts every other actor -- including the /metrics server -- as soon
// as one returns.
func TestNewOTLPExporterWithRetryStopsOnContextCancel(t *testing.T) {
	o := &options.Options{
		EnableOTLPExport: true,
		// A scheme and path make WithEndpoint fail to parse, so construction
		// keeps failing and the retry loop keeps going.
		OTLPEndpoint: "http://example.com:4318/v1/metrics",
		OTLPProtocol: "http",
		OTLPInterval: time.Second,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := newOTLPExporterWithRetry(ctx, o)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected the retry loop to end on context cancellation, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("retry loop did not return after the context was cancelled")
	}
}

// The same failure, driven through RunOTLPExport: it must return nil on
// shutdown rather than surfacing the construction error.
func TestRunOTLPExportSurvivesAnUnbuildableExporter(t *testing.T) {
	m := &MetricsHandler{opts: &options.Options{
		EnableOTLPExport: true,
		OTLPEndpoint:     "http://example.com:4318/v1/metrics",
		OTLPProtocol:     "http",
		OTLPInterval:     time.Second,
		OTLPCompression:  "none",
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	if err := m.RunOTLPExport(ctx, nil); err != nil {
		t.Errorf("RunOTLPExport should not report a construction failure as an actor error, got %v", err)
	}
}
