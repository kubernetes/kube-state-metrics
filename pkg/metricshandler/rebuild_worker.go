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
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/klog/v2"

	"k8s.io/kube-state-metrics/v2/internal/store"
	"k8s.io/kube-state-metrics/v2/pkg/builder"
	ksmtypes "k8s.io/kube-state-metrics/v2/pkg/builder/types"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
)

type syncWaiter struct {
	revision uint64
	done     chan struct{}
	timeout  <-chan time.Time
}

// Close stops rebuilds and releases the installed stores. A closed handler
// cannot be reused. Callers of Run should cancel its context to stop Run.
func (m *MetricsHandler) Close() {
	m.workerStopped.Do(func() {
		m.rebuildMu.Lock()
		close(m.workerStop)
		cancelCandidate := m.activeCancel
		for _, waiter := range m.syncWaiters {
			closeWaiter(waiter)
		}
		m.syncWaiters = nil
		m.rebuildMu.Unlock()

		if cancelCandidate != nil {
			cancelCandidate()
		}
		m.workerWG.Wait()

		m.rebuildMu.Lock()
		clear(m.requestOwnerByRev)
		m.workerRunning = false
		m.rebuildMu.Unlock()

		m.mtx.Lock()
		cancel := m.cancel
		stopBridge := m.stopInstalledGenBridge
		m.cancel = nil
		m.stopInstalledGenBridge = nil
		for _, parts := range m.resourceStores {
			parts.stop()
		}
		m.resourceStores = nil
		m.installedOwnerDone = nil
		m.metricsWriters = nil
		m.writersReady.Store(false)
		m.mtx.Unlock()

		if cancel != nil {
			cancel()
		}
		if stopBridge != nil {
			stopBridge()
		}
	})
}

func (m *MetricsHandler) signalRebuildWorker() {
	select {
	case m.workerWake <- struct{}{}:
	default:
	}
}

// runContext returns the context passed to Run, or Background before Run.
func (m *MetricsHandler) runContext() context.Context {
	m.runCtxMu.Lock()
	defer m.runCtxMu.Unlock()
	if m.workerParentCtx == nil {
		return context.Background()
	}
	return m.workerParentCtx
}

func (m *MetricsHandler) registerRequestOwnerLocked(callerCtx context.Context, revision uint64) {
	if callerCtx == nil {
		callerCtx = context.Background()
	}
	m.requestOwnerByRev[revision] = callerCtx
}

// prepareCandidateGenerationLocked must be called with rebuildMu held. It rechecks that attemptRevision
// is still the head config (supersession) before creating the generation context and registering
// activeCancel so a concurrent enqueue cannot miss a cancel handle for an in-flight obsolete attempt.
func (m *MetricsHandler) prepareCandidateGenerationLocked(attemptRevision uint64) (context.Context, context.CancelFunc, func(), bool) {
	if m.workerStopping() || m.configRevision.Load() != attemptRevision {
		return nil, nil, nil, false
	}
	runCtx := m.runContext()
	if runCtx.Err() != nil {
		return nil, nil, nil, false
	}
	owner := m.requestOwnerByRev[attemptRevision]
	if owner == nil {
		owner = runCtx
	}

	genCtx, genCancel, stopBridge := resourceContext(runCtx, owner)
	m.activeCandidateGen = attemptRevision
	m.activeCancel = genCancel
	return genCtx, genCancel, stopBridge, true
}

func resourceContext(runCtx, owner context.Context) (context.Context, context.CancelFunc, func()) {
	// Builders receive the request's values and deadline. A handler run
	// can also end work requested with an independent caller context.
	var genCtx context.Context
	var genCancel context.CancelFunc
	if deadline, ok := runCtx.Deadline(); ok && runCtx.Done() != owner.Done() {
		genCtx, genCancel = context.WithDeadline(owner, deadline)
	} else {
		genCtx, genCancel = context.WithCancel(owner)
	}
	stopBridge := func() {}
	if runCtx.Done() != nil && runCtx.Done() != owner.Done() {
		stop := context.AfterFunc(runCtx, genCancel)
		stopBridge = func() { stop() }
	}

	return genCtx, genCancel, stopBridge
}

func (m *MetricsHandler) removeRequestOwner(revision uint64) {
	m.rebuildMu.Lock()
	delete(m.requestOwnerByRev, revision)
	m.rebuildMu.Unlock()
}

// requestOwnerCanceled reports whether any registered caller context for this revision is done.
// The worker skips queued requests whose callers have already canceled.
func (m *MetricsHandler) requestOwnerCanceled(revision uint64) bool {
	m.rebuildMu.Lock()
	owner := m.requestOwnerByRev[revision]
	m.rebuildMu.Unlock()
	if owner == nil {
		return false
	}
	select {
	case <-owner.Done():
		return true
	default:
		return false
	}
}

func (m *MetricsHandler) enqueueRebuild(callerCtx context.Context, wait bool, configure func() (bool, error)) error {
	waiter, err := m.queueRebuild(callerCtx, wait, configure)
	if waiter == nil {
		return err
	}
	select {
	case <-waiter.done:
	case <-waiter.timeout:
	case <-callerCtx.Done():
	case <-m.workerStop:
	}
	return nil
}

// applyConfiguration runs under both configuration and publication locks.
// Native builders can undo changes before a rejected callback becomes visible
// to a worker that is between two resource builds.
func (m *MetricsHandler) applyConfiguration(ctx context.Context, configure func() (bool, error)) (bool, error) {
	previousShard, previousTotal := m.curShard, m.curTotalShards
	var finish func(bool)
	if b := m.nativeBuilder(); b != nil {
		finish = b.BeginConfiguration()
	}
	rebuild, err := configure()
	commit := err == nil && ctx.Err() == nil
	if finish != nil {
		finish(commit)
	}
	if !commit {
		m.curShard, m.curTotalShards = previousShard, previousTotal
	}
	return commit && rebuild, err
}

// queueRebuild applies builder configuration and registers the revision under
// the same lock that guards publication. configure runs with mtx held as well.
func (m *MetricsHandler) queueRebuild(callerCtx context.Context, wait bool, configure func() (bool, error)) (*syncWaiter, error) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	if m.workerStopping() || callerCtx.Err() != nil {
		return nil, nil
	}
	if configure != nil {
		m.mtx.Lock()
		defer m.mtx.Unlock()
		if callerCtx.Err() != nil {
			return nil, nil
		}
		rebuild, err := m.applyConfiguration(callerCtx, configure)
		if !rebuild || err != nil {
			return nil, err
		}
	}

	revision := m.configRevision.Add(1)
	// A coalesced configuration still owes the caller an explicit
	// refresh, provided that request has not finished or been canceled.
	previous := m.requestOwnerByRev[revision-1]
	if configure == nil {
		m.forceRefreshRev = revision
	} else if previous == nil || previous.Err() != nil {
		m.forceRefreshRev = 0
	}
	m.registerRequestOwnerLocked(callerCtx, revision)
	if m.activeCancel != nil && m.storeSyncTimeout > 0 {
		m.activeCancel()
	}
	var waiter *syncWaiter
	if wait {
		waiter = &syncWaiter{revision: revision, done: make(chan struct{})}
		// A custom constructor may hold mtx while another resource waits
		// to publish under rebuildMu. Let the caller time out independently
		// of both locks without canceling the watches.
		if m.rollingBuilderLocked(callerCtx) != nil {
			waiter.timeout = time.After(m.storeSyncTimeout)
		}
		m.syncWaiters = append(m.syncWaiters, waiter)
	}
	if m.workerRunning {
		m.signalRebuildWorker()
	} else {
		m.workerRunning = true
		m.workerWG.Add(1)
		go m.rebuildWorker()
	}
	return waiter, nil
}

func (m *MetricsHandler) releaseSyncWaitersThrough(revision uint64) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	remaining := m.syncWaiters[:0]
	for _, w := range m.syncWaiters {
		if w.revision <= revision {
			closeWaiter(w)
			continue
		}
		remaining = append(remaining, w)
	}
	m.syncWaiters = remaining
}

func closeWaiter(w *syncWaiter) {
	select {
	case <-w.done:
	default:
		close(w.done)
	}
}

func (m *MetricsHandler) rebuildWorker() {
	defer m.workerWG.Done()
	var batch candidateBatch
	defer batch.stop()
	var retryRevision uint64
	var retryDelay time.Duration
	for {
		m.rebuildMu.Lock()
		head := m.configRevision.Load()
		handled := m.lastHandledRev.Load()
		if m.workerStopping() || handled >= head {
			// Enqueue and idle exit share the same lock, so a request that
			// lands after this check starts a new worker.
			m.workerRunning = false
			m.rebuildMu.Unlock()
			return
		}
		m.rebuildMu.Unlock()
		next := handled + 1

		// Skip queued revisions that already have a successor.
		if next < head {
			m.releaseSyncWaitersThrough(head - 1)
			m.rebuildMu.Lock()
			for revision := range m.requestOwnerByRev {
				if revision < head {
					delete(m.requestOwnerByRev, revision)
				}
			}
			m.rebuildMu.Unlock()
			m.lastHandledRev.Store(head - 1)
			continue
		}

		retry := m.runOneCandidate(next, &batch)
		// Only a superseding request can inherit unpublished watches.
		if m.configRevision.Load() == next {
			batch.stop()
		} else {
			// Supersession can race a timed-out publication. Reconcile the
			// retained watches immediately instead of retrying the old revision.
			retry = false
		}
		// Unblock synchronous BuildWriters/ConfigureStore waiters after each candidate
		// attempt (success, discard, or sync timeout); mirrors prior worker behavior.
		m.releaseSyncWaitersThrough(next)

		if m.workerStopping() {
			return
		}

		if retry {
			if !m.retriesAllowedForRevision(next) {
				m.removeRequestOwner(next)
				m.lastHandledRev.Store(next)
				continue
			}
			if retryRevision != next {
				retryRevision = next
				retryDelay = m.storeSyncTimeout
			}
			if !m.cooldown(next, retryDelay) {
				return
			}
			if !m.retriesAllowedForRevision(next) {
				m.removeRequestOwner(next)
				m.lastHandledRev.Store(next)
				continue
			}
			// A new config starts at the base delay. Repeated timeouts
			// on the same config back off to five minutes, or the base
			// timeout if that is longer.
			limit := max(m.storeSyncTimeout, 5*time.Minute)
			retryDelay += min(retryDelay, limit-retryDelay)
			continue
		}

		m.removeRequestOwner(next)
		m.lastHandledRev.Store(next)
	}
}

func (m *MetricsHandler) workerStopping() bool {
	select {
	case <-m.workerStop:
		return true
	default:
		return false
	}
}

func (m *MetricsHandler) cooldown(waitRevision uint64, delay time.Duration) bool {
	// Keep shard retries from lining up after a shared API failure. Cap
	// the adjustment independently so long configured timeouts cannot overflow.
	spread := min(delay/5, time.Minute)
	timer := time.NewTimer(delay - time.Duration(rand.Int64N(int64(spread)+1))) //nolint:gosec // Retry jitter does not need cryptographic randomness.
	defer timer.Stop()
	for {
		m.rebuildMu.Lock()
		owner := m.requestOwnerByRev[waitRevision]
		m.rebuildMu.Unlock()
		runDone := m.runContext().Done()
		if owner == nil {
			select {
			case <-m.workerStop:
				return false
			case <-m.workerWake:
				if m.configRevision.Load() > waitRevision {
					return true
				}
			case <-runDone:
				return true
			case <-timer.C:
				return true
			}
			continue
		}
		select {
		case <-m.workerStop:
			return false
		case <-m.workerWake:
			if m.configRevision.Load() > waitRevision {
				return true
			}
		case <-runDone:
			return true
		case <-owner.Done():
			return true
		case <-timer.C:
			return true
		}
	}
}

func (m *MetricsHandler) retriesAllowedForRevision(rev uint64) bool {
	runDone := m.runContext().Done()
	m.rebuildMu.Lock()
	owner := m.requestOwnerByRev[rev]
	m.rebuildMu.Unlock()
	if owner == nil {
		select {
		case <-runDone:
			return false
		default:
			return true
		}
	}
	select {
	case <-runDone:
		return false
	case <-owner.Done():
		return false
	default:
		return true
	}
}

func (m *MetricsHandler) clearActiveCandidateCancel(gen uint64) {
	m.rebuildMu.Lock()
	if m.activeCandidateGen == gen {
		m.activeCancel = nil
		m.activeCandidateGen = 0
	}
	m.rebuildMu.Unlock()
}

// rollingBuilderLocked requires rebuildMu, which serializes publication and
// changes to the installed resource set. Empty startup still waits for its
// first publication. Independent caller lifetimes require an atomic swap.
func (m *MetricsHandler) rollingBuilderLocked(owner context.Context) resourceBuilder {
	if owner == nil || owner.Done() != m.installedOwnerDone || m.storeSyncTimeout == 0 || len(m.resourceStores) == 0 {
		return nil
	}
	return m.nativeBuilder()
}

// runOneCandidate reports whether the same request should retry after cooldown.
func (m *MetricsHandler) runOneCandidate(attemptRevision uint64, batch *candidateBatch) bool {
	if m.requestOwnerCanceled(attemptRevision) {
		return false
	}

	m.rebuildMu.Lock()
	genCtx, genCancel, stopOwnerBridge, ok := m.prepareCandidateGenerationLocked(attemptRevision)
	owner := m.requestOwnerByRev[attemptRevision]
	refresh := m.forceRefreshRev
	b := m.rollingBuilderLocked(owner)
	m.rebuildMu.Unlock()
	if !ok {
		return false
	}

	// Only an explicit refresh invalidates unchanged in-flight LISTs.
	// Coalesced configuration updates retain the original refresh ID.
	if refresh != 0 && refresh != batch.refresh {
		batch.discardWatches()
		batch.refresh = refresh
	}
	// Once native stores exist, merge per namespace even if all initial
	// LISTs are still pending. Adding a healthy resource must not reset them.
	if b != nil {
		m.rollResources(genCtx, owner, attemptRevision, b, refresh != 0, batch)
		m.clearActiveCandidateCancel(attemptRevision)
		genCancel()
		stopOwnerBridge()
		return false
	}
	resources := make(map[string]namespaceStores)
	writers, waitErr := m.doRebuild(genCtx, owner, resources, batch)
	if m.beforeSwap != nil {
		m.beforeSwap()
	}

	discardCandidate := func() {
		m.clearActiveCandidateCancel(attemptRevision)
		genCancel()
		stopOwnerBridge()
	}

	if genCtx.Err() != nil {
		m.logSkippedInstall(genCtx, waitErr, len(writers))
		discardCandidate()
		return false
	}
	if m.configRevision.Load() != attemptRevision {
		m.logSkippedInstall(genCtx, waitErr, len(writers))
		discardCandidate()
		return false
	}
	if !installableSync(waitErr) {
		if errors.Is(waitErr, ksmtypes.ErrStoreSyncTimeout) {
			if !m.hasServingStores() {
				// Startup lists can outlive an observation window, including
				// lists in a replacement for an empty or still-unready generation.
				// The gated writers return 503 until at least one store syncs.
				if gated, hasStores := writers.WithInitialSyncGates(); hasStores &&
					m.installWriters(genCtx, attemptRevision, gated, genCancel, stopOwnerBridge, true, resources) {
					batch.published()
					klog.InfoS("Kept startup stores alive after sync timeout; only synced stores can serve")
					return false
				}
			}
			klog.InfoS("Store sync observation window expired; canceling candidate and scheduling retry",
				"writerCount", len(writers),
			)
			discardCandidate()
			return true
		}
		m.logSkippedInstall(genCtx, waitErr, len(writers))
		discardCandidate()
		return false
	}
	if m.installWriters(genCtx, attemptRevision, writers, genCancel, stopOwnerBridge, false, resources) {
		batch.published()
		klog.InfoS("Installed metrics writers after store sync", "writerCount", len(writers))
		return false
	}
	if m.onCandidateCancel != nil {
		m.onCandidateCancel()
	}
	discardCandidate()
	return false
}

// Native builders support independent resource handoffs. Third-party
// builders that only expose Build retain atomic swaps.
type resourceBuilder interface {
	BeginConfiguration() func(bool)
	BeginResources() []string
	ResourceVersions(string) (uint64, uint64)
	BuildResource(string, []string, func() (context.Context, context.CancelFunc)) ([]ksmtypes.NamespaceStores, func(context.Context) error)
}

// Method promotion alone is not opt-in. An embedding builder may override
// Build, so only the two native concrete builders can bypass that method.
func (m *MetricsHandler) nativeBuilder() resourceBuilder {
	switch b := m.storeBuilder.(type) {
	case *store.Builder:
		return b
	case *builder.Builder:
		return b
	default:
		return nil
	}
}

type namespaceStores []ksmtypes.NamespaceStores

func (parts namespaceStores) stop() {
	for _, part := range parts {
		part.Stop()
	}
}

func (parts namespaceStores) writer(name string) *metricsstore.MetricsWriter {
	var stores []*metricsstore.MetricsStore
	for _, part := range parts {
		stores = append(stores, part.Stores...)
	}
	return metricsstore.NewMetricsWriter(name, stores...)
}

func synced(part ksmtypes.NamespaceStores) bool {
	for _, s := range part.Stores {
		select {
		case <-s.InitialSyncDone():
		default:
			return false
		}
	}
	return len(part.Stores) > 0
}

// Reuse both synced and pending watches. A partially applied reshard can
// contain different versions, so check every namespace before skipping it.
func (parts namespaceStores) reusable(version, custom uint64) bool {
	if len(parts) == 0 || parts.stopped() {
		return false
	}
	for _, p := range parts {
		if p.Done == nil || p.Version != version || p.CustomVersion != custom {
			return false
		}
	}
	return true
}

// candidateBatch belongs to the rebuild worker. A new revision cancels
// the wait, but can adopt live LISTs with the same configuration and owner.
// Published stores are removed from the batch and owned by the handler.
type candidateBatch struct {
	refresh  uint64
	owner    context.Context
	deadline time.Time
	jobs     map[string]*replacement
}

type replacement struct {
	name   string
	subset []string
	parts  namespaceStores
	wait   func(context.Context) error
}

func (batch *candidateBatch) discardWatches() {
	for _, job := range batch.jobs {
		job.parts.stop()
	}
	clear(batch.jobs)
}

func (batch *candidateBatch) stop() {
	batch.discardWatches()
	batch.published()
}

func (batch *candidateBatch) published() {
	*batch = candidateBatch{}
}

// Called under mtx before starting any waits for the new revision.
func (batch *candidateBatch) begin(owner context.Context, b resourceBuilder, names []string) {
	// Contexts can share Done but supply different request values to a
	// custom LIST. Conservatively rebuild if identity cannot be compared.
	if !reflect.ValueOf(owner).Comparable() || batch.owner != owner {
		batch.discardWatches()
		batch.owner = owner
	}
	if batch.jobs == nil {
		batch.jobs = make(map[string]*replacement)
	}
	for name, job := range batch.jobs {
		if _, ok := slices.BinarySearch(names, name); !ok || !job.parts.reusable(b.ResourceVersions(name)) {
			job.parts.stop()
			delete(batch.jobs, name)
		}
	}
}

func (batch *candidateBatch) start(run, owner context.Context, b resourceBuilder, job *replacement) {
	if job.wait != nil {
		return
	}
	job.parts, job.wait = b.BuildResource(job.name, job.subset, func() (context.Context, context.CancelFunc) {
		live, stop, detach := resourceContext(run, owner)
		return live, func() { stop(); detach() }
	})
	batch.jobs[job.name] = job
}

func (m *MetricsHandler) rollResources(ctx, owner context.Context, rev uint64, b resourceBuilder, force bool, batch *candidateBatch) {
	m.mtx.Lock()
	names := b.BeginResources()
	batch.begin(owner, b, names)
	m.mtx.Unlock()
	m.retireRemovedResources(ctx, rev, names)

	m.mtx.RLock()
	var pending []*replacement
	for _, name := range names {
		if job := batch.jobs[name]; job != nil {
			pending = append(pending, job)
		} else if force || !m.resourceStores[name].reusable(b.ResourceVersions(name)) {
			pending = append(pending, &replacement{name: name})
		}
	}
	m.mtx.RUnlock()

	window := m.storeSyncTimeout
	for len(pending) > 0 && ctx.Err() == nil {
		// Every LIST in this pass shares one deadline. The wait context
		// never owns a watch: published stores must survive the timeout.
		waitCtx, cancel := context.WithTimeout(ctx, window)
		var workers sync.WaitGroup
		for i := range pending {
			m.mtx.Lock()
			if ctx.Err() != nil || m.configRevision.Load() != rev {
				m.mtx.Unlock()
				break
			}
			// The builder is mutable. Start each set of reflectors under
			// the lock, then let its LISTs and publication run independently.
			job := pending[i]
			batch.start(m.runContext(), owner, b, job)
			m.mtx.Unlock()
			workers.Go(func() {
				err := job.wait(waitCtx)
				failed, published := m.publishResource(ctx, rev, job.name, job.parts, job.subset != nil, err != nil)
				if published {
					job.parts, job.wait, job.subset = nil, nil, failed
				}
			})
		}
		workers.Wait()
		cancel()
		pending = slices.DeleteFunc(pending, func(job *replacement) bool {
			if job.wait == nil {
				delete(batch.jobs, job.name)
			}
			return job.subset == nil
		})
		if len(pending) == 0 || ctx.Err() != nil {
			return
		}
		m.releaseSyncWaitersThrough(rev)
		for i := range pending {
			// An incompatible layout requires a full resource retry.
			if len(pending[i].subset) == 0 {
				pending[i].subset = nil
			}
		}
		if !m.cooldown(rev, window) || ctx.Err() != nil {
			return
		}
		window += min(window, max(window, 5*time.Minute)-window)
		m.mtx.Lock()
		b.BeginResources()
		m.mtx.Unlock()
	}
}

// An all-namespace watch must not outlive a restriction to explicit
// namespaces, even when one of the newly requested LISTs fails.
func (parts namespaceStores) narrows(old namespaceStores) bool {
	return len(old) > 0 && old[0].Namespace == "" && len(parts) > 0 && parts[0].Namespace != ""
}

// A changed family filter can alter both the number and order of columns.
// Only mix namespace stores from builds with the same family layout.
func (parts namespaceStores) compatible(old namespaceStores) bool {
	if len(parts) == 0 || len(old) == 0 || len(parts[0].Stores) == 0 || len(old[0].Stores) == 0 {
		return true
	}
	// An all-namespace watch overlaps every explicit namespace. Never
	// combine the two scopes or drop the live one for an unready replacement.
	return (parts[0].Namespace == "") == (old[0].Namespace == "") && parts[0].Stores[0].SameFamilies(old[0].Stores[0])
}

// A deleted and recreated CRD can have the same resource name. Its
// namespace watches share a GVK lifetime. Once stopped, their cached
// samples cannot be used as a fallback for the new CRD.
func (parts namespaceStores) stopped() bool {
	for _, p := range parts {
		select {
		case <-p.Done:
			return true
		default:
		}
	}
	return false
}

// A refresh must not keep resetting a healthy slow LIST.
func samePendingWatch(old, next ksmtypes.NamespaceStores) bool {
	return old.Done != nil && old.Version == next.Version && old.CustomVersion == next.CustomVersion
}

// merge preserves serving data or an equivalent pending LIST when the
// replacement times out. A retry leaves successful siblings alone.
func (parts namespaceStores) merge(old namespaceStores, retrying bool) (namespaceStores, []string) {
	previous := make(map[string]ksmtypes.NamespaceStores, len(old))
	for _, p := range old {
		previous[p.Namespace] = p
	}
	var retry []string
	for i, p := range parts {
		prior, ok := previous[p.Namespace]
		if !ok {
			continue
		}
		delete(previous, p.Namespace)
		if !synced(p) {
			serving := synced(prior)
			if serving || samePendingWatch(prior, p) {
				p.Stop()
				parts[i] = prior
				if serving {
					retry = append(retry, p.Namespace)
				}
				continue
			}
		}
		prior.Stop()
	}
	for _, p := range old {
		if _, ok := previous[p.Namespace]; !ok {
			continue
		}
		if retrying {
			parts = append(parts, p)
		} else {
			p.Stop()
		}
	}
	return parts, retry
}

func (m *MetricsHandler) publishResource(ctx context.Context, rev uint64, name string, parts namespaceStores, retrying, pending bool) ([]string, bool) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if ctx.Err() != nil || m.workerStopping() || m.configRevision.Load() != rev {
		return nil, false
	}
	old := m.resourceStores[name]
	if parts.stopped() {
		parts.stop()
		if old.stopped() {
			old.stop()
			delete(m.resourceStores, name)
			m.metricsWriters = slices.DeleteFunc(slices.Clone(m.metricsWriters), func(w *metricsstore.MetricsWriter) bool {
				return w.ResourceName == name
			})
			m.writersReady.Store(len(m.metricsWriters) > 0)
		}
		return nil, true
	}
	if old.stopped() {
		old.stop()
		old = nil
	}
	if (pending || retrying) && !parts.compatible(old) {
		// Retain a serving subset on failed expansion, but never continue
		// exposing a wider scope once the caller restricts the namespaces.
		if !parts.narrows(old) && (metricsstore.MetricsWriterList{old.writer(name)}).HasSyncedStores() {
			parts.stop()
			return []string{}, true
		}
		old.stop()
		old = nil
	}
	var retry []string
	if pending || retrying {
		parts, retry = parts.merge(old, retrying)
	} else {
		old.stop()
	}
	writer := parts.writer(name)
	if pending || retrying {
		if gated, ok := (metricsstore.MetricsWriterList{writer}).WithInitialSyncGates(); ok {
			writer = gated[0]
		}
	}
	writers := slices.Clone(m.metricsWriters)
	i, found := slices.BinarySearchFunc(writers, name, func(w *metricsstore.MetricsWriter, n string) int { return strings.Compare(w.ResourceName, n) })
	if found {
		writers[i] = writer
	} else {
		writers = slices.Insert(writers, i, writer)
	}
	m.metricsWriters = writers
	m.writersReady.Store(true)
	m.resourceStores[name] = parts
	return retry, true
}

func (m *MetricsHandler) retireRemovedResources(ctx context.Context, rev uint64, names []string) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if ctx.Err() != nil || m.workerStopping() || m.configRevision.Load() != rev {
		return
	}
	m.metricsWriters = slices.DeleteFunc(slices.Clone(m.metricsWriters), func(w *metricsstore.MetricsWriter) bool {
		if _, ok := slices.BinarySearch(names, w.ResourceName); ok && !m.resourceStores[w.ResourceName].stopped() {
			return false
		}
		if parts := m.resourceStores[w.ResourceName]; parts != nil {
			parts.stop()
			delete(m.resourceStores, w.ResourceName)
		}
		return true
	})
	// An intentionally empty selection is ready. During a complete change
	// of resources, however, wait for the first new writer.
	if len(m.metricsWriters) == 0 {
		m.writersReady.Store(len(names) == 0)
	}
}

// workerQuiescent reports whether the worker is not building, syncing, or in retry cooldown.
func (m *MetricsHandler) workerQuiescent() bool {
	head := m.configRevision.Load()
	lh := m.lastHandledRev.Load()
	if head > lh {
		return false
	}
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	return len(m.syncWaiters) == 0
}
