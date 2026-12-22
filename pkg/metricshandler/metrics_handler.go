/*
Copyright 2019 The Kubernetes Authors All rights reserved.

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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
	"github.com/prometheus/common/expfmt"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	ksmtypes "k8s.io/kube-state-metrics/v2/pkg/builder/types"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// negotiableFormats lists the exposition formats considered during content
// negotiation, in order of preference. It matches the list used by the
// deprecated expfmt.NegotiateIncludingOpenMetrics so negotiation is unchanged;
// anything other than OpenMetrics is served as plain text below.
var negotiableFormats = func() []expfmt.Format {
	openMetrics001, _ := expfmt.NewOpenMetricsFormat(expfmt.OpenMetricsVersion_0_0_1)
	return []expfmt.Format{
		expfmt.NewFormat(expfmt.TypeOpenMetrics),
		openMetrics001,
		expfmt.NewFormat(expfmt.TypeProtoDelim),
		expfmt.NewFormat(expfmt.TypeProtoText),
		expfmt.NewFormat(expfmt.TypeProtoCompact),
		expfmt.NewFormat(expfmt.TypeTextPlain),
	}
}()

// responseBufferSize is the size of the buffer in front of the (possibly
// gzip-compressed) response. Objects are written one family at a time, mostly
// a few hundred bytes each, so buffering turns many small writes into few
// large ones.
const responseBufferSize = 64 << 10

// gzipLevel is the compression level of gzip responses. On /metrics bodies
// klauspost/compress at level 2 compresses as well as its default (level 5)
// in about half the CPU time.
const gzipLevel = 2

var (
	// gzipWriterPool reuses gzip writers across scrapes. A writer holds
	// several hundred KB of compressor state, which would otherwise be
	// allocated and collected on every scrape.
	gzipWriterPool = sync.Pool{
		New: func() any {
			// NewWriterLevel fails only for a level out of range.
			gz, _ := gzip.NewWriterLevel(nil, gzipLevel)
			return gz
		},
	}
	bufWriterPool = sync.Pool{
		New: func() any { return bufio.NewWriterSize(nil, responseBufferSize) },
	}
)

// ctxWriter fails every write once ctx is done. It sits below the response
// buffer, so a scrape stops within one buffer of the client going away
// instead of rendering and compressing the rest of the response for nobody.
// The buffer passes a write larger than itself straight through, so such a
// write is split into buffer-sized chunks to keep that bound.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(p []byte) (n int, err error) {
	for len(p) > 0 {
		if err := c.ctx.Err(); err != nil {
			return n, err
		}
		m, err := c.w.Write(p[:min(len(p), responseBufferSize)])
		n += m
		if err != nil {
			return n, err
		}
		p = p[m:]
	}
	return n, nil
}

// MetricsHandler is a http.Handler that exposes the main kube-state-metrics
// /metrics endpoint. It allows concurrent reconfiguration at runtime.
type MetricsHandler struct {
	kubeClient   kubernetes.Interface
	storeBuilder ksmtypes.BuilderInterface
	opts         *options.Options

	cancel func()

	// mtx protects metricsWriters, shardingConfigured, curShard, curTotalShards, and storeBuilder config.
	mtx            *sync.RWMutex
	metricsWriters metricsstore.MetricsWriterList
	// shardingConfigured is set once ConfigureSharding has run for the first time.
	// Until then, e.g. because autosharding could not derive the shard from the
	// StatefulSet, there is nothing meaningful to serve.
	shardingConfigured bool
	curTotalShards     int
	curShard           int32
	enableGZIPEncoding bool
}

// New creates and returns a new MetricsHandler with the given options.
func New(opts *options.Options, kubeClient kubernetes.Interface, storeBuilder ksmtypes.BuilderInterface, enableGZIPEncoding bool) *MetricsHandler {
	return &MetricsHandler{
		opts:               opts,
		kubeClient:         kubeClient,
		storeBuilder:       storeBuilder,
		enableGZIPEncoding: enableGZIPEncoding,
		mtx:                &sync.RWMutex{},
	}
}

// BuildWriters builds the metrics writers, cancelling any previous context and passing a new one on every build.
// Build can be used multiple times and concurrently.
func (m *MetricsHandler) BuildWriters(ctx context.Context) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	m.buildWritersLocked(ctx)
}

// buildWritersLocked rebuilds the writers; the caller must hold mtx.
func (m *MetricsHandler) buildWritersLocked(ctx context.Context) {
	if m.cancel != nil {
		m.cancel()
	}
	ctx, m.cancel = context.WithCancel(ctx)
	m.storeBuilder.WithContext(ctx)
	m.metricsWriters = m.storeBuilder.Build()
}

// ConfigureStore applies storeBuilder configuration under mtx, then rebuilds writers.
// With autosharding, the rebuild is skipped until sharding is configured, as the
// builder still carries the static default sharding; ConfigureSharding builds the
// writers with the applied configuration once the shard is known.
func (m *MetricsHandler) ConfigureStore(ctx context.Context, configure func(ksmtypes.BuilderInterface) error) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if configure != nil {
		if err := configure(m.storeBuilder); err != nil {
			return err
		}
	}
	if m.autoSharding() && !m.shardingConfigured {
		return nil
	}
	m.buildWritersLocked(ctx)
	return nil
}

// ConfigureSharding configures sharding. Configuration can be used multiple times and
// concurrently.
func (m *MetricsHandler) ConfigureSharding(ctx context.Context, shard int32, totalShards int) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if totalShards != 1 {
		klog.InfoS("Configuring sharding of this instance to be shard index (zero-indexed) out of total shards", "shard", shard, "totalShards", totalShards)
	}
	m.curShard = shard
	m.curTotalShards = totalShards
	m.storeBuilder.WithSharding(shard, totalShards)
	// Build under the same lock that marks sharding as configured, so a scrape
	// never sees it configured before the writers exist.
	m.buildWritersLocked(ctx)
	m.shardingConfigured = true
}

// Run configures the MetricsHandler's sharding and if autosharding is enabled
// re-configures sharding on re-sharding events. Run should only be called
// once.
func (m *MetricsHandler) Run(ctx context.Context) error {
	if !m.autoSharding() {
		klog.InfoS("Autosharding disabled")
		m.ConfigureSharding(ctx, m.opts.Shard, m.opts.TotalShards)
		// Wait for context to be done, metrics will be served until then.
		<-ctx.Done()
		return ctx.Err()
	}

	klog.InfoS("Autosharding enabled with pod", "pod", klog.KRef(m.opts.Namespace, m.opts.Pod))
	klog.InfoS("Auto detecting sharding settings")
	ss, err := detectStatefulSet(ctx, m.kubeClient, m.opts.Pod, m.opts.Namespace)
	if err != nil {
		return fmt.Errorf("detect StatefulSet: %w", err)
	}
	statefulSetName := ss.Name

	fieldSelectorOptions := func(o *metav1.ListOptions) {
		o.FieldSelector = fields.OneTermEqualSelector("metadata.name", statefulSetName).String()
	}

	i := cache.NewSharedIndexInformer(
		cache.NewFilteredListWatchFromClient(m.kubeClient.AppsV1().RESTClient(), "statefulsets", m.opts.Namespace, fieldSelectorOptions),
		&appsv1.StatefulSet{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
	)
	i.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(o any) {
			ss := o.(*appsv1.StatefulSet)
			if ss.Name != statefulSetName {
				return
			}

			shard, totalShards, err := shardingSettingsFromStatefulSet(ss, m.opts.Pod)
			if err != nil {
				klog.ErrorS(err, "Detected sharding settings from StatefulSet")
				return
			}

			m.mtx.RLock()
			shardingUnchanged := m.curShard == shard && m.curTotalShards == totalShards
			m.mtx.RUnlock()

			if shardingUnchanged {
				return
			}

			m.ConfigureSharding(ctx, shard, totalShards)
		},
		UpdateFunc: func(oldo, curo any) {
			old := oldo.(*appsv1.StatefulSet)
			cur := curo.(*appsv1.StatefulSet)
			if cur.Name != statefulSetName {
				return
			}

			if old.ResourceVersion == cur.ResourceVersion {
				return
			}

			shard, totalShards, err := shardingSettingsFromStatefulSet(cur, m.opts.Pod)
			if err != nil {
				klog.ErrorS(err, "Detected sharding settings from StatefulSet")
				return
			}

			m.mtx.RLock()
			shardingUnchanged := m.curShard == shard && m.curTotalShards == totalShards
			m.mtx.RUnlock()

			if shardingUnchanged {
				return
			}

			m.ConfigureSharding(ctx, shard, totalShards)
		},
	})
	go i.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), i.HasSynced) {
		return errors.New("waiting for informer cache to sync failed")
	}
	<-ctx.Done()
	return ctx.Err()
}

func (m *MetricsHandler) autoSharding() bool {
	return len(m.opts.Pod) > 0 && len(m.opts.Namespace) > 0
}

// ServeHTTP implements the http.Handler interface. It writes all generated metrics to the response body.
// Note that all operations defined within this procedure are performed at every request.
func (m *MetricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Snapshot the writers instead of holding the lock for the whole response.
	// BuildWriters and ConfigureSharding need the write lock, so a slow client
	// would otherwise delay a re-shard -- and since a waiting writer blocks new
	// readers, every scrape queued behind it too. Writers are replaced wholesale
	// rather than mutated, so a snapshot stays readable and self-consistent even
	// if it is rebuilt mid-response.
	m.mtx.RLock()
	writers := m.metricsWriters
	configured := m.shardingConfigured
	m.mtx.RUnlock()

	// An empty 200 would be recorded as every series of this instance going
	// stale; a failed scrape makes the problem visible as up == 0 instead.
	if !configured {
		http.Error(w, "metrics are not available yet: sharding is not configured", http.StatusServiceUnavailable)
		return
	}

	resHeader := w.Header()
	ctx := r.Context()
	// Every write to the response checks the request's context, also those
	// of the compressor, which may emit several blocks for one write to it.
	var out io.Writer = ctxWriter{ctx: ctx, w: w}
	var gz *gzip.Writer

	contentType := expfmt.NegotiateAccept(r.Header, negotiableFormats...)

	// We do not support protobuf at the moment. Fall back to FmtText if the negotiated exposition format is not FmtOpenMetrics See: https://github.com/kubernetes/kube-state-metrics/issues/2022.

	if contentType.FormatType() != expfmt.TypeOpenMetrics {
		contentType = expfmt.NewFormat(expfmt.TypeTextPlain)
	}
	resHeader.Set("Content-Type", string(contentType))

	if m.enableGZIPEncoding {
		// Gzip response if requested. Taken from
		// github.com/prometheus/client_golang/prometheus/promhttp.decorateWriter.
		reqHeader := r.Header.Get("Accept-Encoding")
		for part := range strings.SplitSeq(reqHeader, ",") {
			part = strings.TrimSpace(part)
			if part == "gzip" || strings.HasPrefix(part, "gzip;") {
				gz = gzipWriterPool.Get().(*gzip.Writer)
				gz.Reset(out)
				// Also check before compressing, not to compress for nobody.
				out = ctxWriter{ctx: ctx, w: gz}
				resHeader.Set("Content-Encoding", "gzip")
				// Stop at the first match, as the upstream implementation does.
				// Wrapping twice would leave the inner writer unclosed, so its
				// stream would never be finalised and the body would be unusable.
				break
			}
		}
	}

	writer := bufWriterPool.Get().(*bufio.Writer)
	writer.Reset(out)
	defer func() {
		// Drop the references to the response before pooling the writers.
		writer.Reset(nil)
		bufWriterPool.Put(writer)
		if gz != nil {
			gz.Reset(io.Discard)
			gzipWriterPool.Put(gz)
		}
	}()

	requestedResources := parseResources(r.URL.Query()["resources"])
	excludedResources := parseResources(r.URL.Query()["exclude_resources"])

	// Filter writers before sanitizing so that SanitizeHeaders only
	// deduplicates across the writers that will actually be written.
	// Sanitizing first can suppress HELP/TYPE headers for metrics whose
	// only active writer is later in the list but its earlier same-named
	// counterpart was filtered out.
	activeWriters := writers
	if requestedResources != nil || excludedResources != nil {
		activeWriters = make(metricsstore.MetricsWriterList, 0, len(writers))
		for _, mw := range writers {
			if requestedResources != nil {
				if _, ok := requestedResources[mw.ResourceName]; !ok {
					continue
				}
			}
			if excludedResources != nil {
				if _, ok := excludedResources[mw.ResourceName]; ok {
					continue
				}
			}
			activeWriters = append(activeWriters, mw)
		}
	}

	sanitizedWriters := metricsstore.SanitizeHeaders(contentType, activeWriters)

	// A failed write leaves the buffered writer failing every later write,
	// so the first error ends the response.
	for _, w := range sanitizedWriters {
		if err := w.WriteAll(writer); err != nil {
			logWriteError(ctx, err, "Failed to write metrics")
			return
		}
	}

	// OpenMetrics spec requires that we end with an EOF directive.
	if contentType.FormatType() == expfmt.TypeOpenMetrics {
		if _, err := writer.WriteString("# EOF\n"); err != nil {
			logWriteError(ctx, err, "Failed to write EOF directive")
			return
		}
	}

	if err := writer.Flush(); err != nil {
		logWriteError(ctx, err, "Failed to write metrics")
		return
	}

	// In case we gzipped the response, we have to close the writer.
	if gz != nil {
		if err := gz.Close(); err != nil {
			logWriteError(ctx, err, "Failed to close the writer")
		}
	}
}

// logWriteError logs a failure to write the response. A request that was
// cancelled, typically because the client went away or its scrape timed out,
// is expected and only logged at a higher verbosity.
func logWriteError(ctx context.Context, err error, msg string) {
	if ctx.Err() != nil {
		klog.V(2).InfoS("Stopped writing metrics, the request was cancelled", "reason", context.Cause(ctx))
		return
	}
	klog.ErrorS(err, msg)
}

func parseResources(params []string) map[string]struct{} {
	if params == nil {
		return nil
	}
	resMap := make(map[string]struct{})
	for _, p := range params {
		for res := range strings.SplitSeq(p, ",") {
			res = strings.TrimSpace(res)
			if res != "" {
				resMap[res] = struct{}{}
			}
		}
	}
	return resMap
}

func shardingSettingsFromStatefulSet(ss *appsv1.StatefulSet, podName string) (nominal int32, totalReplicas int, err error) {
	nominal, err = detectNominalFromPod(ss.Name, podName)
	if err != nil {
		return 0, 0, fmt.Errorf("detecting Pod nominal: %w", err)
	}

	// Pods are numbered from spec.ordinals.start, shards from zero.
	if ss.Spec.Ordinals != nil {
		start := ss.Spec.Ordinals.Start
		if nominal < start {
			// The StatefulSet controller removes such a Pod, e.g. after the
			// start ordinal was raised, so there is no shard to assign to it.
			return 0, 0, fmt.Errorf("ordinal %d of Pod %s is below the start ordinal %d of StatefulSet %s", nominal, podName, start, ss.Name)
		}
		nominal -= start
	}

	totalReplicas = 1
	replicas := ss.Spec.Replicas
	if replicas != nil {
		totalReplicas = int(*replicas)
	}

	return nominal, totalReplicas, nil
}

func detectNominalFromPod(statefulSetName, podName string) (int32, error) {
	nominalString := strings.TrimPrefix(podName, statefulSetName+"-")
	nominal, err := strconv.ParseInt(nominalString, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("failed to detect shard index for Pod %s of StatefulSet %s, parsed %s: %w", podName, statefulSetName, nominalString, err)
	}

	return int32(nominal), nil //nolint:gosec
}

func detectStatefulSet(ctx context.Context, kubeClient kubernetes.Interface, podName, namespaceName string) (*appsv1.StatefulSet, error) {
	p, err := kubeClient.CoreV1().Pods(namespaceName).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("retrieve pod %s for sharding: %w", podName, err)
	}

	owners := p.GetOwnerReferences()
	for _, o := range owners {
		if o.APIVersion != "apps/v1" || o.Kind != "StatefulSet" || o.Controller == nil || !*o.Controller {
			continue
		}

		ss, err := kubeClient.AppsV1().StatefulSets(namespaceName).Get(ctx, o.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("retrieve shard's StatefulSet: %s/%s: %w", namespaceName, o.Name, err)
		}

		return ss, nil
	}

	return nil, fmt.Errorf("no suitable statefulset found for auto detecting sharding for Pod %s/%s", namespaceName, podName)
}
