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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

var errInvalidStoreSyncTimeout = errors.New("invalid store sync timeout")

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
//
// BuildWriters, ConfigureStore and ConfigureSharding wait for the first
// attempt, supersession, or caller cancellation. Native warm rebuilds with
// the same caller lifetime swap resources independently. Independent
// contexts replace existing watches atomically, but may add missing namespaces
// while waiting. After one sync window the caller may return while
// remaining resources and retries continue. Ready reports scrape availability,
// even during a rollout. Discovery and autosharding use asynchronous requests.
type MetricsHandler struct {
	kubeClient   kubernetes.Interface
	storeBuilder ksmtypes.BuilderInterface
	opts         *options.Options
	// storeSyncTimeout is copied in New. A reload decodes YAML into opts while an old rebuild may still run.
	storeSyncTimeout time.Duration

	// Each namespace watch can be retired independently of its siblings.
	installedOwnerDone <-chan struct{}
	resourceStores     map[string]installedResource
	cancel             func()

	// mtx protects metricsWriters, shardingConfigured, curShard, curTotalShards, and storeBuilder config.
	mtx            *sync.RWMutex
	metricsWriters metricsstore.MetricsWriterList
	// During an independent rebuild, scrapes may also include namespaces
	// absent from the installed generation. Only the worker owns these watches.
	temporary        map[string]namespaceStores
	temporaryWriters metricsstore.MetricsWriterList
	writersShared    atomic.Bool // scrapes mark the slice shared under mtx.RLock
	// writersReady is set when a generation is installed (including an intentionally empty list).
	writersReady atomic.Bool
	// shardingConfigured is set once ConfigureSharding has run for the first time.
	// Until then, e.g. because autosharding could not derive the shard from the
	// StatefulSet, there is nothing meaningful to serve.
	shardingConfigured bool
	curTotalShards     int
	curShard           int32
	enableGZIPEncoding bool

	rebuildMu          sync.Mutex
	configRevision     atomic.Uint64
	forceRefreshRev    uint64 // explicit BuildWriters request, protected by rebuildMu
	activeCandidateGen uint64
	// Only the latest revision may publish. The worker holds its own copy
	// of the caller context while an attempt is running.
	requestOwner    context.Context
	syncWaiters     []*syncWaiter
	activeCancel    context.CancelFunc
	workerWake      chan struct{}
	workerStop      chan struct{}
	workerStopped   sync.Once
	workerRunning   bool // protected by rebuildMu
	workerParentCtx context.Context
	workerWG        sync.WaitGroup

	runCtxMu sync.Mutex

	// beforeSwap runs after the sync wait and before install. Tests use it to inject another rebuild.
	beforeSwap func()
	// beforeInstallWriters runs at the start of installWriters, before mtx is acquired. Tests only.
	beforeInstallWriters func()
	// onCandidateCancel runs before the worker cancels a rejected candidate. Tests only.
	onCandidateCancel func()
}

// New creates and returns a new MetricsHandler with the given options.
// opts may be nil, in which case a fresh [options.NewOptions] is used (handlers do not share that instance).
// A zero-valued *options.Options is not treated as nil; explicit zero fields (including store_sync_timeout 0) are kept.
// It panics when store_sync_timeout is negative; use NewValidated for an error return.
func New(opts *options.Options, kubeClient kubernetes.Interface, storeBuilder ksmtypes.BuilderInterface, enableGZIPEncoding bool) *MetricsHandler {
	effective, err := effectiveHandlerOpts(opts)
	if err != nil {
		panic(err)
	}
	return mustNewHandler(effective, kubeClient, storeBuilder, enableGZIPEncoding)
}

// NewValidated is like New but returns an error instead of panicking on invalid store_sync_timeout.
func NewValidated(opts *options.Options, kubeClient kubernetes.Interface, storeBuilder ksmtypes.BuilderInterface, enableGZIPEncoding bool) (*MetricsHandler, error) {
	effective, err := effectiveHandlerOpts(opts)
	if err != nil {
		return nil, err
	}
	return mustNewHandler(effective, kubeClient, storeBuilder, enableGZIPEncoding), nil
}

func effectiveHandlerOpts(opts *options.Options) (*options.Options, error) {
	if opts == nil {
		def := options.NewOptions()
		return def, nil
	}
	if opts.StoreSyncTimeout < 0 {
		return nil, fmt.Errorf("%w: %s", errInvalidStoreSyncTimeout, opts.StoreSyncTimeout)
	}
	return opts, nil
}

func mustNewHandler(opts *options.Options, kubeClient kubernetes.Interface, storeBuilder ksmtypes.BuilderInterface, enableGZIPEncoding bool) *MetricsHandler {
	parentCtx := context.Background()
	h := &MetricsHandler{
		opts:               opts,
		storeSyncTimeout:   opts.StoreSyncTimeout,
		kubeClient:         kubeClient,
		storeBuilder:       storeBuilder,
		enableGZIPEncoding: enableGZIPEncoding,
		mtx:                &sync.RWMutex{},
		workerWake:         make(chan struct{}, 1),
		workerStop:         make(chan struct{}),
		workerParentCtx:    parentCtx,
	}
	return h
}

// BuildWriters waits for the initial rebuild attempt or its sync window to end.
// On startup, pending stores can continue syncing after the timeout. A zero timeout skips the sync wait.
// Automatic retries after a timed-out attempt continue asynchronously without blocking the caller.
func (m *MetricsHandler) BuildWriters(ctx context.Context) {
	m.enqueueRebuild(ctx, true, nil)
}

// BuildWritersAsync schedules a rebuild without waiting for the attempt to finish.
func (m *MetricsHandler) BuildWritersAsync(ctx context.Context) {
	m.enqueueRebuild(ctx, false, nil)
}

func (m *MetricsHandler) logSkippedInstall(genCtx context.Context, waitErr error, writerCount int) {
	reason := waitErr
	if genCtx.Err() != nil {
		reason = genCtx.Err()
	}
	if reason == nil || errors.Is(reason, context.Canceled) || errors.Is(reason, context.DeadlineExceeded) {
		klog.InfoS("Store sync ended before writer install; keeping previous writers",
			"reason", reason,
			"writerCount", writerCount,
		)
		return
	}
	klog.ErrorS(reason, "Store sync failed during metrics writer rebuild; keeping previous writers",
		"writerCount", writerCount,
	)
}

func (m *MetricsHandler) installWriters(genCtx context.Context, attemptRevision uint64, writers metricsstore.MetricsWriterList, cancel context.CancelFunc, startupOnly bool, resources map[string]installedResource) bool {
	if m.beforeInstallWriters != nil {
		m.beforeInstallWriters()
	}
	// Lock rebuildMu before mtx so enqueueRebuild cannot call activeCancel while this path is
	// between publishing checks and clearing activeCancel (P1 handoff race).
	m.rebuildMu.Lock()
	if m.workerStopping() || m.configRevision.Load() != attemptRevision {
		m.rebuildMu.Unlock()
		return false
	}
	m.mtx.Lock()
	// A pending store can complete a list while we are waiting for the
	// publication lock. Keep those serving writers.
	if genCtx.Err() != nil || m.runContext().Err() != nil || (startupOnly && m.hasServingStoresLocked()) {
		m.mtx.Unlock()
		m.rebuildMu.Unlock()
		return false
	}
	// A CRD can disappear after a successful LIST but before publication.
	// A stopped watch must not contribute stale samples or establish readiness.
	emptySelection := len(writers) == 0
	if len(resources) != 0 {
		writers = slices.DeleteFunc(writers, func(w *metricsstore.MetricsWriter) bool {
			parts := resources[w.ResourceName]
			if !parts.stopped() {
				return false
			}
			parts.stop()
			delete(resources, w.ResourceName)
			return true
		})
	}
	// The request owns both the wait context and the individual watches.
	// Cancellation can stop the watches first, making their waits appear done.
	// Check the parent after inspecting stopped watches, before retiring any
	// serving resource.
	if m.requestOwner != nil && m.requestOwner.Err() != nil {
		m.mtx.Unlock()
		m.rebuildMu.Unlock()
		return false
	}
	oldCancel := m.cancel
	for _, parts := range m.resourceStores {
		parts.stop()
	}
	if owner := m.requestOwner; owner != nil {
		m.installedOwnerDone = owner.Done()
	}
	m.forceRefreshRev = 0
	m.resourceStores = resources
	m.metricsWriters = writers
	m.clearTemporaryLocked()
	m.writersShared.Store(false)
	m.cancel = cancel
	m.writersReady.Store(emptySelection || len(writers) > 0)
	m.shardingConfigured = true
	// Clear candidate slot only after publish; if mtx checks failed we still cancel via runOneCandidate.
	if m.activeCandidateGen == attemptRevision {
		m.activeCancel = nil
		m.activeCandidateGen = 0
	}
	m.mtx.Unlock()
	m.rebuildMu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	return true
}

func (m *MetricsHandler) doRebuild(genCtx, owner context.Context, rev uint64, resources map[string]installedResource, batch *candidateBatch) (metricsstore.MetricsWriterList, error) {
	m.mtx.Lock()
	m.storeBuilder.WithContext(genCtx)
	var writers metricsstore.MetricsWriterList
	if b := m.nativeBuilder(); b != nil && m.storeSyncTimeout > 0 {
		names := b.BeginResources()
		batch.begin(owner, b, names)
		firstWindow := false
		for _, name := range names {
			job := batch.jobs[name]
			if job == nil || job.wait == nil {
				job = &replacement{name: name}
				batch.start(m.runContext(), owner, b, job)
			}
			if batch.window > m.storeSyncTimeout && !firstWindow && m.needsInitialWindowLocked(name, job.parts) {
				firstWindow = true
			}
			resources[name] = installedResource{namespaceStores: job.parts, owner: owner}
			writers = append(writers, job.parts.writer(name))
		}
		m.mtx.Unlock()
		// The initial observation window starts after construction and
		// survives discovery changes, even if the resource set changes.
		now := time.Now()
		if batch.deadline.IsZero() {
			batch.deadline = now.Add(max(m.storeSyncTimeout, batch.window))
			batch.initial = now.Add(m.storeSyncTimeout)
		}
		// Expose new coverage at the initial deadline without interrupting
		// any replacement LISTs still inside their longer observation window.
		if firstWindow && batch.initial.Before(batch.deadline) {
			if err := batch.waitUntil(genCtx, names, batch.initial); err != nil {
				if genCtx.Err() != nil {
					return writers, genCtx.Err()
				}
				m.publishMissingNamespaces(genCtx, rev, batch, true)
				m.releaseSyncWaitersThrough(rev)
			}
		}
		if err := batch.waitUntil(genCtx, names, batch.deadline); err != nil {
			if genCtx.Err() != nil {
				return writers, genCtx.Err()
			}
			return writers, ksmtypes.ErrStoreSyncTimeout
		}
		// A stopped reflector can finish the wait without ever listing.
		// Only an intentionally empty selection can serve without a sync.
		if len(names) > 0 {
			writers, _ = writers.WithInitialSyncGates()
		}
		return writers, genCtx.Err()
	}
	writers = m.storeBuilder.Build()
	m.mtx.Unlock()

	if err := genCtx.Err(); err != nil {
		return writers, err
	}
	if m.storeSyncTimeout == 0 {
		return writers, nil
	}
	syncer, ok := m.storeBuilder.(ksmtypes.StoreSyncBuilder)
	if !ok {
		return writers, nil
	}
	err := syncer.WaitForStoresSync(genCtx, m.storeSyncTimeout)
	if ctxErr := genCtx.Err(); ctxErr != nil {
		return writers, ctxErr
	}
	return writers, err
}

// Ready reports whether the current writers can serve a metrics scrape.
func (m *MetricsHandler) Ready() bool {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	return m.canServeLocked()
}

func (m *MetricsHandler) canServeLocked() bool {
	if m.temporaryWriters != nil {
		return m.temporaryWriters.CanServe()
	}
	return m.writersReady.Load() && m.metricsWriters.CanServe()
}

func (m *MetricsHandler) hasServingStoresLocked() bool {
	if m.temporaryWriters != nil {
		return m.temporaryWriters.HasSyncedStores()
	}
	return m.writersReady.Load() && m.metricsWriters.HasSyncedStores()
}

func (m *MetricsHandler) hasServingStores() bool {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	return m.hasServingStoresLocked()
}

// ConfigureStore applies storeBuilder configuration and waits for one rebuild
// attempt. With autosharding, a rebuild waits until the shard is known.
func (m *MetricsHandler) ConfigureStore(ctx context.Context, configure func(ksmtypes.BuilderInterface) error) error {
	return m.configureStore(ctx, configure, true)
}

// ConfigureStoreAsync applies storeBuilder configuration without waiting for sync.
func (m *MetricsHandler) ConfigureStoreAsync(ctx context.Context, configure func(ksmtypes.BuilderInterface) error) error {
	return m.configureStore(ctx, configure, false)
}

func (m *MetricsHandler) configureStore(ctx context.Context, configure func(ksmtypes.BuilderInterface) error, wait bool) error {
	return m.enqueueRebuild(ctx, wait, func() (bool, error) {
		if configure != nil {
			if err := configure(m.storeBuilder); err != nil {
				return false, err
			}
		}
		// The desired shard is known before the first generation publishes.
		return !m.autoSharding() || m.curTotalShards > 0 || m.shardingConfigured, nil
	})
}

// ConfigureSharding starts a reshard and waits as described by BuildWriters.
func (m *MetricsHandler) ConfigureSharding(ctx context.Context, shard int32, totalShards int) {
	m.configureSharding(ctx, shard, totalShards, true)
}

// ConfigureShardingAsync schedules a sharding update without waiting for sync.
func (m *MetricsHandler) ConfigureShardingAsync(ctx context.Context, shard int32, totalShards int) {
	m.configureSharding(ctx, shard, totalShards, false)
}

func (m *MetricsHandler) configureSharding(ctx context.Context, shard int32, totalShards int, wait bool) {
	if totalShards != 1 {
		klog.InfoS("Configuring sharding of this instance to be shard index (zero-indexed) out of total shards", "shard", shard, "totalShards", totalShards)
	}
	m.enqueueRebuild(ctx, wait, func() (bool, error) {
		m.curShard = shard
		m.curTotalShards = totalShards
		m.storeBuilder.WithSharding(shard, totalShards)
		return true, nil
	})
}

// Run configures the MetricsHandler's sharding and if autosharding is enabled
// re-configures sharding on re-sharding events. Run should only be called
// once.
func (m *MetricsHandler) Run(ctx context.Context) error {
	m.runCtxMu.Lock()
	m.workerParentCtx = ctx
	m.runCtxMu.Unlock()
	defer m.Close()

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

			m.ConfigureShardingAsync(ctx, shard, totalShards)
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

			m.ConfigureShardingAsync(ctx, shard, totalShards)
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

// scrapeSnapshot lets slow scrapes keep reading without blocking publication.
// Multiple scrapes can share the same immutable writer list.
func (m *MetricsHandler) scrapeSnapshot() (metricsstore.MetricsWriterList, bool, bool) {
	m.mtx.RLock()
	defer m.mtx.RUnlock()
	if m.temporaryWriters != nil {
		return m.temporaryWriters, m.canServeLocked(), m.shardingConfigured
	}
	m.writersShared.Store(true)
	return m.metricsWriters, m.canServeLocked(), m.shardingConfigured
}

// mutableWritersLocked requires mtx for writing. Copy once after a scrape
// takes a snapshot, then reuse the slice across subsequent resource swaps.
func (m *MetricsHandler) mutableWritersLocked() metricsstore.MetricsWriterList {
	if m.writersShared.Swap(false) {
		m.metricsWriters = slices.Clone(m.metricsWriters)
	}
	return m.metricsWriters
}

// ServeHTTP implements the http.Handler interface. It writes all generated metrics to the response body.
// Note that all operations defined within this procedure are performed at every request.
func (m *MetricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	writers, ready, configured := m.scrapeSnapshot()
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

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
