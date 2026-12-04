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
	"errors"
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
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // The test server decompresses gzip.
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/durationpb"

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
	// Clear what the test process may have inherited, which would take
	// precedence over or add to what is set here.
	for _, name := range []string{"TIMEOUT", "CERTIFICATE", "CLIENT_CERTIFICATE", "CLIENT_KEY"} {
		t.Setenv("OTEL_EXPORTER_OTLP_"+name, "")
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_"+name, "")
	}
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

	// A timeout that does not fit a time.Duration would overflow into a
	// negative one.
	for _, v := range []string{"0", "-1", "soon", "9223372036855"} {
		t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TIMEOUT", v)
		if _, err := otlpClientConfigFrom(&options.Options{OTLPEndpoint: "collector:4318", OTLPInsecure: true}); err == nil {
			t.Errorf("timeout %q accepted, want an error", v)
		}
	}
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TIMEOUT", "")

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

// The headers that describe the body are the client's, whatever the configured
// headers say.
func TestOTLPHTTPClientKeepsBodyHeaders(t *testing.T) {
	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
	}))
	defer srv.Close()

	c, err := newOTLPHTTPClient(otlpClientConfig{
		endpoint: strings.TrimPrefix(srv.URL, "http://"), urlPath: "/v1/metrics", insecure: true, timeout: time.Second,
		headers: map[string]string{"Content-Encoding": "gzip", "Content-Type": "application/json", "X-Tenant": "a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Export(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}
	if header.Get("Content-Encoding") != "" || header.Get("Content-Type") != "application/x-protobuf" || header.Get("X-Tenant") != "a" {
		t.Errorf("headers = %v, want uncompressed protobuf with the tenant header", header)
	}
}

// A redirect is followed only when it sends the same request again over the
// same scheme: a 302 would turn the POST into a GET without the metrics.
func TestOTLPHTTPClientRedirects(t *testing.T) {
	var gotPost bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/found":
			http.Redirect(w, r, "/login", http.StatusFound)
		case "/temporary":
			http.Redirect(w, r, "/v1/metrics", http.StatusTemporaryRedirect)
		case "/v1/metrics":
			gotPost = r.Method == http.MethodPost
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		path    string
		wantErr bool
	}{
		{"/found", true},
		{"/temporary", false},
	} {
		gotPost = false
		c, err := newOTLPHTTPClient(otlpClientConfig{endpoint: strings.TrimPrefix(srv.URL, "http://"), urlPath: tc.path, insecure: true, timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		err = c.Export(context.Background(), testRequest())
		if (err != nil) != tc.wantErr || !tc.wantErr && !gotPost {
			t.Errorf("%s: err = %v, posted = %v, want an error: %v", tc.path, err, gotPost, tc.wantErr)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{"7", 7 * time.Second},
		{"-1", 0},
		{now.Add(5 * time.Second).Format(http.TimeFormat), 5 * time.Second},
		{now.Add(-5 * time.Second).Format(http.TimeFormat), 0},
		{"soon", 0},
	} {
		if got := retryAfter(tc.value, now); got != tc.want {
			t.Errorf("retryAfter(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// RESOURCE_EXHAUSTED is retried only when the collector sends RetryInfo, even
// one with a delay of zero.
func TestGRPCRetryableResourceExhausted(t *testing.T) {
	withDelay := func(d time.Duration) error {
		st, err := status.New(codes.ResourceExhausted, "busy").WithDetails(protoadapt.MessageV1Of(&errdetails.RetryInfo{RetryDelay: durationpb.New(d)}))
		if err != nil {
			t.Fatal(err)
		}
		return st.Err()
	}
	var retryable errRetryable
	if err := grpcRetryable(status.Error(codes.ResourceExhausted, "busy")); errors.As(err, &retryable) {
		t.Error("RESOURCE_EXHAUSTED without RetryInfo is retryable, want it not to be")
	}
	if err := grpcRetryable(withDelay(0)); !errors.As(err, &retryable) || retryable.after != 0 {
		t.Errorf("err = %#v, want a retry after the backoff for a zero RetryInfo delay", err)
	}
	if err := grpcRetryable(withDelay(3 * time.Second)); !errors.As(err, &retryable) || retryable.after != 3*time.Second {
		t.Errorf("err = %#v, want a retry after 3s", err)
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
