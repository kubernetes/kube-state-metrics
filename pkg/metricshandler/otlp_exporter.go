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
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/version"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"k8s.io/klog/v2"

	"k8s.io/kube-state-metrics/v2/pkg/options"
)

const (
	// otlpExporterInitTimeout bounds construction of the exporter.
	otlpExporterInitTimeout = 5 * time.Second
	// otlpShutdownTimeout bounds the final export and the exporter's shutdown.
	// The context handed to RunOTLPExport is already cancelled by then, so
	// without a bound of their own an unreachable collector would stall process
	// shutdown indefinitely.
	otlpShutdownTimeout = 5 * time.Second
	// otlpSyncPollInterval is how often the stores are checked for their
	// initial sync, after which the first export goes out.
	otlpSyncPollInterval = time.Second
	// otlpMaxRequestBytes bounds the estimated size of one export request. The
	// metrics of a cluster are far larger than the 4 MiB the OpenTelemetry
	// Collector accepts in one gRPC message by default, so they are sent in
	// requests of about this size.
	otlpMaxRequestBytes = 2 << 20
)

var pluginScope = instrumentation.Scope{
	Name:    "k8s.io/kube-state-metrics",
	Version: version.Version,
}

// RunOTLPExport runs the OTLP exporter loop. reg is kube-state-metrics' own
// telemetry registry. It is exported along with the stores, because a push-only
// deployment never scrapes the telemetry port and so has no other view of
// kube_state_metrics_watch_total{result="error"}, the config-reload gauges, or
// the OTLP requests that failed, which are counted in it.
func (m *MetricsHandler) RunOTLPExport(ctx context.Context, reg *prometheus.Registry) error {
	if !m.opts.EnableOTLPExport {
		return nil
	}

	// Values from the config file have not been through Options.Validate, and
	// an interval of zero would make time.NewTicker panic.
	if err := m.opts.ValidateOTLP(); err != nil {
		return err
	}

	klog.InfoS("Starting OTLP exporter", "endpoint", m.opts.OTLPEndpoint, "protocol", m.opts.OTLPProtocol, "interval", m.opts.OTLPInterval)

	// Building the exporter does not contact the collector, so an error is a
	// misconfiguration that retrying would not fix.
	exporter, err := newOTLPExporter(ctx, m.opts)
	if err != nil {
		return fmt.Errorf("failed to create the OTLP exporter: %w", err)
	}

	e := otlpExport{
		exporter: exporter,
		res:      otlpResource(m.opts),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kube_state_metrics_otlp_export_requests_total",
			Help: "Number of OTLP export requests sent, by result.",
		}, []string{"result"}),
		maxBytes: otlpMaxRequestBytes,
	}
	// Both series exist from the start, so an alert on errors sees a zero
	// rather than nothing.
	e.requests.WithLabelValues("success")
	e.requests.WithLabelValues("error")
	if reg != nil {
		reg.MustRegister(e.requests)
		e.self = reg
	}

	export := func() {
		// An export may take up to an interval, so that against an
		// unreachable collector exports do not pile up.
		exportCtx, cancel := context.WithTimeout(ctx, m.opts.OTLPInterval)
		err := m.exportOTLP(exportCtx, e, time.Now())
		cancel()
		// An export cut short by shutdown is expected.
		if err != nil && ctx.Err() == nil {
			klog.ErrorS(err, "Failed to export metrics to OTLP")
		}
	}

	ticker := time.NewTicker(m.opts.OTLPInterval)
	defer ticker.Stop()
	// The first export goes out as soon as the stores have synced rather than
	// an interval in, so a restart or config reload leaves a gap of about the
	// sync time. Exporting before they have synced would send a partial
	// cluster. A store that never syncs, e.g. for lack of RBAC, holds the first
	// export back only until the first tick.
	syncPoll := time.NewTicker(otlpSyncPollInterval)
	defer syncPoll.Stop()

	for {
		select {
		case <-ctx.Done():
			// The stores outlive this context: they stop only once the run
			// group has returned. A last export sends the changes since the
			// previous one, which a restart would otherwise lose.
			stopCtx, cancel := context.WithTimeout(context.Background(), otlpShutdownTimeout)
			defer cancel()
			if err := m.exportOTLP(stopCtx, e, time.Now()); err != nil {
				klog.ErrorS(err, "Failed the final export of metrics to OTLP")
			}
			return exporter.Shutdown(stopCtx)
		case <-syncPoll.C:
			if !m.storesSynced() {
				continue
			}
			syncPoll.Stop()
			export()
			ticker.Reset(m.opts.OTLPInterval)
		case <-ticker.C:
			syncPoll.Stop()
			export()
		}
	}
}

// storesSynced reports whether every store has completed its initial list.
func (m *MetricsHandler) storesSynced() bool {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	if len(m.metricsWriters) == 0 {
		return false
	}
	for _, w := range m.metricsWriters {
		if !w.Synced() {
			return false
		}
	}
	return true
}

// otlpResource describes the process the metrics come from.
//
// resource.Default() carries the OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES
// values, which is how an operator attaches cluster identity in a multi-cluster
// setup, so it is the base rather than something to replace. Our own values are
// layered on top only where the environment has not already supplied them --
// resource.Default() falls back to "unknown_service:<binary>" when nothing names
// the service, and that fallback should lose to our name but an explicit
// setting should win.
func otlpResource(opts *options.Options) *resource.Resource {
	base := resource.Default()

	var attrs []attribute.KeyValue
	if !hasServiceName(base) {
		attrs = append(attrs, attribute.String("service.name", "kube-state-metrics"))
	}
	if _, ok := base.Set().Value("service.version"); !ok {
		attrs = append(attrs, attribute.String("service.version", version.Version))
	}
	// Without an instance id every replica reports the same resource identity.
	// Prometheus derives the instance label from it, so a sharded deployment
	// would have all shards write the same target_info series, interleaving
	// samples from N writers into one timeline.
	if _, ok := base.Set().Value("service.instance.id"); !ok {
		if id := instanceID(opts); id != "" {
			attrs = append(attrs, attribute.String("service.instance.id", id))
		}
	}
	if len(attrs) == 0 {
		return base
	}

	merged, err := resource.Merge(base, resource.NewWithAttributes(base.SchemaURL(), attrs...))
	if err != nil {
		klog.ErrorS(err, "Failed to build the OTLP resource, falling back to the default")
		return base
	}
	return merged
}

// instanceID identifies this replica. --pod is set from the downward API for
// autosharding; outside that, the hostname is the pod name in a cluster.
func instanceID(opts *options.Options) string {
	if opts != nil && opts.Pod != "" {
		return opts.Pod
	}
	host, err := os.Hostname()
	if err != nil {
		klog.ErrorS(err, "Failed to determine the hostname for service.instance.id")
		return ""
	}
	return host
}

// hasServiceName reports whether the resource names the service as something
// other than resource.Default()'s "unknown_service:<binary>" placeholder.
func hasServiceName(res *resource.Resource) bool {
	name, ok := res.Set().Value("service.name")
	return ok && !strings.HasPrefix(name.AsString(), "unknown_service")
}

func newOTLPExporter(ctx context.Context, opts *options.Options) (metric.Exporter, error) {
	ctxTimeout, cancel := context.WithTimeout(ctx, otlpExporterInitTimeout)
	defer cancel()

	if opts.OTLPProtocol == "http" {
		httpOpts := []otlpmetrichttp.Option{
			otlpmetrichttp.WithEndpoint(opts.OTLPEndpoint),
		}
		if opts.OTLPURLPath != "" {
			httpOpts = append(httpOpts, otlpmetrichttp.WithURLPath(opts.OTLPURLPath))
		}
		if opts.OTLPInsecure {
			httpOpts = append(httpOpts, otlpmetrichttp.WithInsecure())
		}
		// The flag is set either way, so it takes precedence over
		// OTEL_EXPORTER_OTLP_COMPRESSION, for none as well as gzip.
		compression := otlpmetrichttp.NoCompression
		if opts.OTLPCompression == "gzip" {
			compression = otlpmetrichttp.GzipCompression
		}
		httpOpts = append(httpOpts, otlpmetrichttp.WithCompression(compression))
		return otlpmetrichttp.New(ctxTimeout, httpOpts...)
	}

	grpcOpts := []otlpmetricgrpc.Option{
		otlpmetricgrpc.WithEndpoint(opts.OTLPEndpoint),
	}
	if opts.OTLPInsecure {
		grpcOpts = append(grpcOpts, otlpmetricgrpc.WithInsecure())
	}
	switch {
	case opts.OTLPCompression == "gzip":
		grpcOpts = append(grpcOpts, otlpmetricgrpc.WithCompressor("gzip"))
	case otlpCompressionFromEnv():
		// gRPC has no name for no compression: any name other than gzip
		// selects none, with a warning, so it is only passed to override
		// the environment.
		grpcOpts = append(grpcOpts, otlpmetricgrpc.WithCompressor(opts.OTLPCompression))
	}
	return otlpmetricgrpc.New(ctxTimeout, grpcOpts...)
}

// otlpCompressionFromEnv reports whether the environment sets the compression
// of OTLP metric exports.
func otlpCompressionFromEnv() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_COMPRESSION") != "" || os.Getenv("OTEL_EXPORTER_OTLP_METRICS_COMPRESSION") != ""
}
