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
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // The test server decompresses gzip.
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"k8s.io/kube-state-metrics/v2/pkg/options"
)

func fastRetries(t *testing.T) {
	t.Helper()
	initial, maxBackoff := otlpRetryInitialBackoff, otlpRetryMaxBackoff
	otlpRetryInitialBackoff, otlpRetryMaxBackoff = time.Millisecond, time.Millisecond
	t.Cleanup(func() { otlpRetryInitialBackoff, otlpRetryMaxBackoff = initial, maxBackoff })
}

func testRequest() *colmetricpb.ExportMetricsServiceRequest {
	return &colmetricpb.ExportMetricsServiceRequest{ResourceMetrics: []*metricpb.ResourceMetrics{{
		ScopeMetrics: []*metricpb.ScopeMetrics{{Metrics: []*metricpb.Metric{{Name: "kube_x"}}}},
	}}}
}

func TestParseOTLPHeaders(t *testing.T) {
	// Empty and invalid entries are skipped, as the SDKs do.
	got := parseOTLPHeaders("api-key=secret%20value, x-tenant = team-a,,no-value,bad=%zz,")
	if want := map[string]string{"api-key": "secret value", "x-tenant": "team-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("headers = %v, want %v", got, want)
	}
}

func TestNewOTLPHTTPClientURL(t *testing.T) {
	for _, tc := range []struct {
		endpoint, urlPath, want string
	}{
		{"collector:4318", "/v1/metrics", "http://collector:4318/v1/metrics"},
		{"collector:4318", "v1/metrics", "http://collector:4318/v1/metrics"},
		{"[::1]:4318", "/otlp", "http://[::1]:4318/otlp"},
		{"collector:4318/otlp", "/v1/metrics", ""},
		{"dns:///collector:4318", "/v1/metrics", ""},
		{"unix:/run/otel.sock", "/v1/metrics", ""},
	} {
		c, err := newOTLPHTTPClient(otlpClientConfig{endpoint: tc.endpoint, urlPath: tc.urlPath, insecure: true})
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("endpoint %q: got URL %s, want an error", tc.endpoint, c.url)
		case tc.want != "" && err != nil:
			t.Errorf("endpoint %q: %v", tc.endpoint, err)
		case tc.want != "" && c.url != tc.want:
			t.Errorf("endpoint %q, path %q: URL %s, want %s", tc.endpoint, tc.urlPath, c.url, tc.want)
		}
	}
}

func TestOTLPClientConfigFromEnvironment(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "a=1")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "b=2")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "2500")
	cfg, err := otlpClientConfigFrom(&options.Options{OTLPEndpoint: "collector:4318", OTLPInsecure: true, OTLPCompression: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.headers, map[string]string{"b": "2"}) {
		t.Errorf("headers = %v, want the metrics-specific variable to take precedence", cfg.headers)
	}
	if cfg.timeout != 2500*time.Millisecond || cfg.urlPath != otlpDefaultURLPath || cfg.gzip {
		t.Errorf("config = %+v, want a 2.5s timeout, the default path and no compression", cfg)
	}

	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE", "/cert.pem")
	if _, err := otlpClientConfigFrom(&options.Options{OTLPEndpoint: "collector:4318"}); err == nil || !strings.Contains(err.Error(), "together") {
		t.Errorf("err = %v, want a client certificate without a key rejected", err)
	}
}

// The HTTP client sends gzip-compressed protobuf with the configured headers,
// retries what the specification calls retryable and nothing else.
func TestOTLPHTTPClient(t *testing.T) {
	fastRetries(t)
	var (
		mu       sync.Mutex
		statuses = []int{http.StatusServiceUnavailable, http.StatusOK}
		calls    int
		got      colmetricpb.ExportMetricsServiceRequest
		header   http.Header
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		header = r.Header.Clone()
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Errorf("body is not gzip: %v", err)
			return
		}
		body, _ := io.ReadAll(zr)
		if err := proto.Unmarshal(body, &got); err != nil {
			t.Errorf("body is not an export request: %v", err)
		}
		w.WriteHeader(statuses[min(calls, len(statuses))-1])
	}))
	defer srv.Close()

	c, err := newOTLPHTTPClient(otlpClientConfig{
		endpoint: strings.TrimPrefix(srv.URL, "http://"), urlPath: "/otlp/v1/metrics", insecure: true, gzip: true,
		headers: map[string]string{"Authorization": "Bearer token"}, timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Export(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("%d attempts, want a retry after the 503", calls)
	}
	if header.Get("Authorization") != "Bearer token" || header.Get("Content-Type") != "application/x-protobuf" {
		t.Errorf("headers = %v", header)
	}
	if got.GetResourceMetrics()[0].GetScopeMetrics()[0].GetMetrics()[0].GetName() != "kube_x" {
		t.Errorf("request = %v", &got)
	}

	statuses, calls = []int{http.StatusBadRequest}, 0
	if err := c.Export(context.Background(), testRequest()); err == nil || calls != 1 {
		t.Errorf("err = %v after %d attempts, want a 400 to fail without a retry", err, calls)
	}
}

type testMetricsServer struct {
	colmetricpb.UnimplementedMetricsServiceServer
	mu       sync.Mutex
	failures int
	calls    int
	md       metadata.MD
}

func (s *testMetricsServer) Export(ctx context.Context, _ *colmetricpb.ExportMetricsServiceRequest) (*colmetricpb.ExportMetricsServiceResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.md, _ = metadata.FromIncomingContext(ctx)
	if s.calls <= s.failures {
		return nil, status.Error(codes.Unavailable, "overloaded")
	}
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

func TestOTLPGRPCClient(t *testing.T) {
	fastRetries(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	ms := &testMetricsServer{failures: 1}
	colmetricpb.RegisterMetricsServiceServer(srv, ms)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	c, err := newOTLPGRPCClient(otlpClientConfig{endpoint: lis.Addr().String(), insecure: true, gzip: true, headers: map[string]string{"x-tenant": "a"}, timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if err := c.Export(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}
	if ms.calls != 2 {
		t.Errorf("%d attempts, want a retry after UNAVAILABLE", ms.calls)
	}
	if got := ms.md.Get("x-tenant"); len(got) != 1 || got[0] != "a" {
		t.Errorf("metadata = %v, want the configured header", ms.md)
	}
}
