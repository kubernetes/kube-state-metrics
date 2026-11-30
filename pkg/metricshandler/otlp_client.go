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
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/klog/v2"

	"k8s.io/kube-state-metrics/v2/pkg/options"
)

const (
	// otlpRequestTimeout bounds one attempt at sending a request, unless
	// OTEL_EXPORTER_OTLP_TIMEOUT says otherwise.
	otlpRequestTimeout = 10 * time.Second
	// otlpDefaultURLPath is where an OTLP/HTTP receiver takes metrics.
	otlpDefaultURLPath = "/v1/metrics"
)

// otlpRetryInitialBackoff and otlpRetryMaxBackoff bound the wait between
// attempts at a request that failed with a retryable error. Variables, for
// tests.
var (
	otlpRetryInitialBackoff = time.Second
	otlpRetryMaxBackoff     = 5 * time.Second
)

// otlpClient sends OTLP metrics export requests to a collector. It does not
// retain a request once Export returns, so the caller can reuse its parts.
//
// kube-state-metrics builds the protobuf requests itself rather than use the
// OpenTelemetry SDK exporters, which take the SDK's own data model and convert
// every export from it again. They also send one resource per request, and the
// semconv mode has one per object.
type otlpClient interface {
	Export(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) error
	Shutdown(ctx context.Context) error
}

// otlpClientConfig is what both transports take from the flags and the
// OTEL_EXPORTER_OTLP_* environment variables.
type otlpClientConfig struct {
	endpoint string
	urlPath  string
	insecure bool
	gzip     bool
	headers  map[string]string
	tls      *tls.Config
	timeout  time.Duration
}

// newOTLPClient builds the client for the configured protocol. It does not
// contact the collector, so an error is a misconfiguration.
func newOTLPClient(opts *options.Options) (otlpClient, error) {
	cfg, err := otlpClientConfigFrom(opts)
	if err != nil {
		return nil, err
	}
	if opts.OTLPProtocol == "http" {
		return newOTLPHTTPClient(cfg)
	}
	return newOTLPGRPCClient(cfg)
}

// otlpClientConfigFrom combines the flags with the OTEL_EXPORTER_OTLP_*
// variables kube-state-metrics supports: headers, timeout, and TLS
// certificates, each in its general form and the _METRICS_ one, which takes
// precedence. The flags take precedence over the variables they overlap with.
func otlpClientConfigFrom(opts *options.Options) (otlpClientConfig, error) {
	cfg := otlpClientConfig{
		endpoint: opts.OTLPEndpoint,
		urlPath:  opts.OTLPURLPath,
		insecure: opts.OTLPInsecure,
		gzip:     opts.OTLPCompression == "gzip",
		timeout:  otlpRequestTimeout,
	}
	if cfg.urlPath == "" {
		cfg.urlPath = otlpDefaultURLPath
	}

	if v := otlpEnv("HEADERS"); v != "" {
		cfg.headers = parseOTLPHeaders(v)
	}
	if v := otlpEnv("TIMEOUT"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			return cfg, fmt.Errorf("invalid OTLP export timeout %q: want a positive number of milliseconds", v)
		}
		cfg.timeout = time.Duration(ms) * time.Millisecond
	}
	if !cfg.insecure {
		tlsConfig, err := otlpTLSConfig()
		if err != nil {
			return cfg, err
		}
		cfg.tls = tlsConfig
	}
	return cfg, nil
}

// otlpEnv returns OTEL_EXPORTER_OTLP_METRICS_<name>, or failing that
// OTEL_EXPORTER_OTLP_<name>.
func otlpEnv(name string) string {
	if v := os.Getenv("OTEL_EXPORTER_OTLP_METRICS_" + name); v != "" {
		return v
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_" + name)
}

// parseOTLPHeaders parses the "key1=value1,key2=value2" form of
// OTEL_EXPORTER_OTLP_HEADERS, whose values are URL encoded. As the SDKs do, it
// skips empty and invalid entries rather than fail, logging the invalid ones.
func parseOTLPHeaders(s string) map[string]string {
	headers := map[string]string{}
	for pair := range strings.SplitSeq(s, ",") {
		if strings.TrimSpace(pair) == "" {
			continue
		}
		key, value, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			klog.InfoS("Skipping an invalid OTLP export header: want key=value", "header", pair)
			continue
		}
		value, err := url.PathUnescape(strings.TrimSpace(value))
		if err != nil {
			klog.InfoS("Skipping an invalid OTLP export header", "header", pair, "err", err)
			continue
		}
		headers[key] = value
	}
	return headers
}

// otlpTLSConfig loads the CA and client certificates the OTEL_EXPORTER_OTLP_*
// variables name. Without them the system roots are used and no client
// certificate is sent.
func otlpTLSConfig() (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if path := otlpEnv("CERTIFICATE"); path != "" {
		pem, err := os.ReadFile(path) // #nosec G304 -- the operator names the file.
		if err != nil {
			return nil, fmt.Errorf("failed to read the OTLP CA certificate: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in the OTLP CA certificate file %s", path)
		}
		cfg.RootCAs = pool
	}
	certPath, keyPath := otlpEnv("CLIENT_CERTIFICATE"), otlpEnv("CLIENT_KEY")
	if (certPath == "") != (keyPath == "") {
		return nil, errors.New("OTLP client certificate and key must be set together")
	}
	if certPath != "" {
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load the OTLP client certificate: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// errRetryable marks a failure the OTLP specification allows retrying.
type errRetryable struct {
	err   error
	after time.Duration
}

func (e errRetryable) Error() string { return e.err.Error() }
func (e errRetryable) Unwrap() error { return e.err }

// exportWithRetry calls attempt until it succeeds, fails with an error that
// is not retryable, or otlpMaxRetryElapsed or ctx runs out.
func exportWithRetry(ctx context.Context, timeout time.Duration, attempt func(context.Context) error) error {
	deadline := time.Now().Add(otlpMaxRetryElapsed)
	backoff := otlpRetryInitialBackoff
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		err := attempt(attemptCtx)
		cancel()
		var retryable errRetryable
		if err == nil || !errors.As(err, &retryable) {
			return err
		}
		wait := max(backoff, retryable.after)
		if time.Now().Add(wait).After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		backoff = min(2*backoff, otlpRetryMaxBackoff)
	}
}

// logPartialSuccess logs the data points a collector accepted the request
// without.
func logPartialSuccess(ps *colmetricpb.ExportMetricsPartialSuccess) {
	if ps.GetRejectedDataPoints() > 0 || ps.GetErrorMessage() != "" {
		klog.InfoS("The OTLP collector rejected part of an export request", "rejectedDataPoints", ps.GetRejectedDataPoints(), "message", ps.GetErrorMessage())
	}
}

// otlpHTTPClient sends requests as OTLP/HTTP with binary protobuf bodies.
type otlpHTTPClient struct {
	cfg    otlpClientConfig
	url    string
	client *http.Client

	// mu guards the buffers the request bodies are encoded into, which are
	// reused from one request to the next.
	mu   sync.Mutex
	body []byte
	zbuf bytes.Buffer
	zw   *gzip.Writer
}

// newOTLPHTTPClient builds the client, and rejects an endpoint that is not a
// host and optional port.
func newOTLPHTTPClient(cfg otlpClientConfig) (*otlpHTTPClient, error) {
	scheme := "https"
	if cfg.insecure {
		scheme = "http"
	}
	u := url.URL{Scheme: scheme, Host: cfg.endpoint, Path: "/" + strings.TrimPrefix(cfg.urlPath, "/")}
	if parsed, err := url.Parse(u.String()); err != nil || parsed.Host != cfg.endpoint || parsed.Path != u.Path {
		return nil, fmt.Errorf("--otlp-endpoint must be a host and optional port for the http protocol, got %q", cfg.endpoint)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = cfg.tls
	return &otlpHTTPClient{
		cfg:    cfg,
		url:    u.String(),
		client: &http.Client{Transport: transport},
	}, nil
}

func (c *otlpHTTPClient) Export(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, err := proto.MarshalOptions{}.MarshalAppend(c.body[:0], req)
	if err != nil {
		return fmt.Errorf("failed to encode the OTLP request: %w", err)
	}
	c.body = body
	if c.cfg.gzip {
		c.zbuf.Reset()
		if c.zw == nil {
			c.zw = gzip.NewWriter(&c.zbuf)
		} else {
			c.zw.Reset(&c.zbuf)
		}
		if _, err := c.zw.Write(body); err != nil {
			return err
		}
		if err := c.zw.Close(); err != nil {
			return err
		}
		body = c.zbuf.Bytes()
	}
	return exportWithRetry(ctx, c.cfg.timeout, func(ctx context.Context) error {
		return c.send(ctx, body)
	})
}

func (c *otlpHTTPClient) send(ctx context.Context, body []byte) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/x-protobuf")
	if c.cfg.gzip {
		httpReq.Header.Set("Content-Encoding", "gzip")
	}
	for k, v := range c.cfg.headers {
		httpReq.Header.Set(k, v)
	}

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return httpRetryable(err)
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// The collector took the request; a body cut short only loses the
		// partial success report.
		var exportResp colmetricpb.ExportMetricsServiceResponse
		if readErr == nil && proto.Unmarshal(respBody, &exportResp) == nil {
			logPartialSuccess(exportResp.GetPartialSuccess())
		}
		return nil
	}
	err = fmt.Errorf("OTLP collector answered %s: %s", resp.Status, httpErrorMessage(resp.Header.Get("Content-Type"), respBody))
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		after := time.Duration(0)
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			after = time.Duration(s) * time.Second
		}
		return errRetryable{err: err, after: after}
	default:
		return err
	}
}

// httpRetryable marks the errors of sending a request that may pass on another
// attempt: the collector could not be reached, dropped the connection, or did
// not answer in time. Errors such as a collector certificate that does not
// verify, or an invalid header, fail every attempt alike.
func httpRetryable(err error) error {
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return err
	}
	var netErr net.Error
	var opErr *net.OpError
	if errors.As(err, &netErr) && netErr.Timeout() || errors.As(err, &opErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errRetryable{err: err}
	}
	return err
}

// httpErrorMessage returns the message of an error response, which the OTLP
// specification has the collector send as a protobuf google.rpc.Status.
func httpErrorMessage(contentType string, body []byte) string {
	if contentType == "application/x-protobuf" {
		var st spb.Status
		if proto.Unmarshal(body, &st) == nil {
			return st.GetMessage()
		}
	}
	return strings.TrimSpace(string(body))
}

func (c *otlpHTTPClient) Shutdown(context.Context) error {
	c.client.CloseIdleConnections()
	return nil
}

// otlpGRPCClient sends requests over OTLP/gRPC.
type otlpGRPCClient struct {
	cfg      otlpClientConfig
	conn     *grpc.ClientConn
	client   colmetricpb.MetricsServiceClient
	callOpts []grpc.CallOption
}

func newOTLPGRPCClient(cfg otlpClientConfig) (*otlpGRPCClient, error) {
	creds := insecure.NewCredentials()
	if !cfg.insecure {
		creds = credentials.NewTLS(cfg.tls)
	}
	conn, err := grpc.NewClient(cfg.endpoint, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("failed to create the OTLP gRPC client: %w", err)
	}
	c := &otlpGRPCClient{cfg: cfg, conn: conn, client: colmetricpb.NewMetricsServiceClient(conn)}
	if cfg.gzip {
		c.callOpts = append(c.callOpts, grpc.UseCompressor(grpcgzip.Name))
	}
	return c, nil
}

func (c *otlpGRPCClient) Export(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) error {
	if len(c.cfg.headers) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, metadata.New(c.cfg.headers))
	}
	return exportWithRetry(ctx, c.cfg.timeout, func(ctx context.Context) error {
		resp, err := c.client.Export(ctx, req, c.callOpts...)
		if err == nil {
			logPartialSuccess(resp.GetPartialSuccess())
			return nil
		}
		return grpcRetryable(err)
	})
}

// grpcRetryable marks the gRPC errors the OTLP specification allows retrying.
// RESOURCE_EXHAUSTED is retryable only when the collector says when to retry.
func grpcRetryable(err error) error {
	st := status.Convert(err)
	switch st.Code() {
	case codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.OutOfRange, codes.Unavailable, codes.DataLoss:
		return errRetryable{err: err, after: grpcRetryDelay(st)}
	case codes.ResourceExhausted:
		if after := grpcRetryDelay(st); after > 0 {
			return errRetryable{err: err, after: after}
		}
	}
	return err
}

func grpcRetryDelay(st *status.Status) time.Duration {
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.RetryInfo); ok {
			return info.GetRetryDelay().AsDuration()
		}
	}
	return 0
}

func (c *otlpGRPCClient) Shutdown(context.Context) error {
	return c.conn.Close()
}
