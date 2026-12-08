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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/common/version"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// otlpSyncPollInterval is how often the stores are checked for their initial
// sync, after which the first export goes out. A variable, for tests.
var otlpSyncPollInterval = time.Second

const (
	// otlpShutdownTimeout bounds the final export. The context handed to
	// RunOTLPExport is already cancelled by then, so without a bound of its own
	// an unreachable collector would stall process shutdown indefinitely.
	otlpShutdownTimeout = 5 * time.Second
	// otlpMaxRetryElapsed bounds the retries of one request, so that a
	// collector that keeps answering with a retryable error, e.g. 503, does
	// not take an export's whole interval with one request. The next interval
	// sends everything again.
	otlpMaxRetryElapsed = 10 * time.Second
	// otlpMaxRequestBytes bounds the estimated size of one export request. The
	// metrics of a cluster are far larger than the 4 MiB the OpenTelemetry
	// Collector accepts in one gRPC message by default, so they are sent in
	// requests of about this size.
	otlpMaxRequestBytes = 2 << 20
)

// otlpScope names kube-state-metrics as the instrumentation that produced the
// metrics.
var otlpScope = &commonpb.InstrumentationScope{
	Name:    "k8s.io/kube-state-metrics",
	Version: version.Version,
}

// otlpSchemaURL is the version of the semantic conventions the semconv mode
// follows.
const otlpSchemaURL = "https://opentelemetry.io/schemas/1.45.0"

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

	klog.InfoS("Starting OTLP exporter", "endpoint", m.opts.OTLPEndpoint, "protocol", m.opts.OTLPProtocol, "interval", m.opts.OTLPInterval, "mode", m.opts.OTLPMode)

	// Building the client does not contact the collector, so an error is a
	// misconfiguration that retrying would not fix.
	client, err := newOTLPClient(m.opts)
	if err != nil {
		return fmt.Errorf("failed to create the OTLP exporter: %w", err)
	}

	// promauto registers nothing with a nil Registerer, and a nil *Registry
	// in the interface would not be nil.
	var registerer prometheus.Registerer
	e := otlpExport{
		client:   client,
		mode:     m.opts.OTLPMode,
		resource: otlpResourceAttributes(otlpResource(m.opts)),
		maxBytes: otlpMaxRequestBytes,
	}
	if reg != nil {
		registerer, e.self = reg, reg
	}
	e.requests = promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
		Name: "kube_state_metrics_otlp_export_requests_total",
		Help: "Number of OTLP export requests sent, by result.",
	}, []string{"result"})
	// Both series exist from the start, so an alert on errors sees a zero
	// rather than nothing.
	e.requests.WithLabelValues("success")
	e.requests.WithLabelValues("error")

	// exported records that an export has run: from then on the collector
	// holds whatever this run has, so a final export adds to it even when
	// some store never synced.
	exported := false
	export := func() {
		exported = true
		// An export may take up to an interval, so that against an
		// unreachable collector exports do not pile up.
		exportCtx, cancel := context.WithTimeout(ctx, m.opts.OTLPInterval)
		defer cancel()
		// An export cut short by shutdown is expected.
		if err := m.exportOTLP(exportCtx, e, time.Now()); err != nil && ctx.Err() == nil {
			klog.ErrorS(err, "Failed to export metrics to OTLP")
		}
	}

	// The first export goes out once the stores have synced, so that a
	// restart or config reload leaves a gap of about the sync time rather
	// than an interval, and does not send a partial cluster. A store that
	// never syncs, e.g. for lack of RBAC or an API the cluster does not
	// serve, holds it back for one interval. The stores are still polled
	// after it, so that a sync that comes later is exported then rather than
	// an interval later.
	_ = wait.PollUntilContextTimeout(ctx, otlpSyncPollInterval, m.opts.OTLPInterval, false, func(context.Context) (bool, error) {
		return m.storesSynced(), nil
	})
	var syncPoll <-chan time.Time
	if ctx.Err() == nil {
		if unsynced := m.unsyncedResources(); len(unsynced) > 0 {
			klog.InfoS("Exporting to OTLP before every store has synced", "unsynced", unsynced)
			syncTicker := time.NewTicker(otlpSyncPollInterval)
			defer syncTicker.Stop()
			syncPoll = syncTicker.C
		}
		export()
	}

	ticker := time.NewTicker(m.opts.OTLPInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.stopOTLPExport(e, exported)
			return nil
		case <-syncPoll:
			if m.storesSynced() {
				syncPoll = nil
				export()
				ticker.Reset(m.opts.OTLPInterval)
			}
		case <-ticker.C:
			export()
		}
	}
}

// stopOTLPExport sends a last export, with the changes since the previous one
// that a restart would otherwise lose, and shuts the exporter down. The
// reflectors may stop while it runs, but the rendered metrics stay readable.
// Before the first export, it is skipped while the stores have not synced, as
// it would send a partial cluster. After it, a store that never syncs does not
// hold the final export back: the earlier exports already went without it.
func (m *MetricsHandler) stopOTLPExport(e otlpExport, exported bool) {
	// Check and export the same writers: a re-shard in between would
	// otherwise send writers that have not synced.
	writers := m.writersSnapshot()
	if exported || writersSynced(writers) {
		ctx, cancel := context.WithTimeout(context.Background(), otlpShutdownTimeout)
		defer cancel()
		if err := m.exportOTLPWriters(ctx, e, writers, time.Now()); err != nil {
			klog.ErrorS(err, "Failed the final export of metrics to OTLP")
		}
	}
	// Shutting down only releases the connection, so it needs little time,
	// and gets its own so that a final export using all of its own does not
	// leave it none.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.client.Shutdown(ctx); err != nil {
		klog.ErrorS(err, "Failed to shut the OTLP exporter down")
	}
}

// storesSynced reports whether every store has completed its initial list.
func (m *MetricsHandler) storesSynced() bool {
	return writersSynced(m.writersSnapshot())
}

// writersSnapshot returns the current writers. They are replaced wholesale
// rather than changed, so the snapshot stays consistent after the lock is
// released.
func (m *MetricsHandler) writersSnapshot() metricsstore.MetricsWriterList {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	return m.metricsWriters
}

// writersSynced reports whether there are writers and every one of them has
// completed its initial list.
func writersSynced(writers metricsstore.MetricsWriterList) bool {
	if len(writers) == 0 {
		return false
	}
	for _, w := range writers {
		if !w.Synced() {
			return false
		}
	}
	return true
}

// unsyncedResources names the resources whose stores have not completed their
// initial list.
func (m *MetricsHandler) unsyncedResources() []string {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	var names []string
	for _, w := range m.metricsWriters {
		if !w.Synced() {
			names = append(names, w.ResourceName)
		}
	}
	return names
}

// otlpResource describes the process the metrics come from.
//
// resource.Environment() carries the OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES values, which is how an operator attaches cluster
// identity in a multi-cluster setup, so it is the base rather than something to
// replace. Our own values are layered on top only where the environment has not
// already supplied them. resource.Default() is not used: its telemetry.sdk.*
// attributes would name the OpenTelemetry SDK, which does not build the data
// here.
//
// resource.Environment() does not add the "unknown_service:..." fallback name
// that resource.Default() does, so any service.name in it was set explicitly
// and is kept, whatever it starts with.
func otlpResource(opts *options.Options) *resource.Resource {
	base := resource.Environment()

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

// hasServiceName reports whether the resource names the service.
func hasServiceName(res *resource.Resource) bool {
	name, ok := res.Set().Value("service.name")
	return ok && name.AsString() != ""
}

// otlpResourceAttributes returns the attributes of a resource as OTLP
// attributes.
func otlpResourceAttributes(res *resource.Resource) []*commonpb.KeyValue {
	kvs := make([]*commonpb.KeyValue, 0, res.Len())
	for _, kv := range res.Attributes() {
		kvs = append(kvs, stringKV(string(kv.Key), kv.Value.String()))
	}
	return kvs
}
