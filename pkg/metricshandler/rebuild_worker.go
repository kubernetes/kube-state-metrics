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
	"sync/atomic"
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
			close(waiter.done)
		}
		m.syncWaiters = nil
		m.rebuildMu.Unlock()

		if cancelCandidate != nil {
			cancelCandidate()
		}
		m.workerWG.Wait()

		m.rebuildMu.Lock()
		m.requestOwner = nil
		m.workerRunning = false
		m.rebuildMu.Unlock()

		m.mtx.Lock()
		cancel := m.cancel
		m.cancel = nil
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

// prepareCandidateGenerationLocked must be called with rebuildMu held. It rechecks that attemptRevision
// is still the head config (supersession) before creating the generation context and registering
// activeCancel so a concurrent enqueue cannot miss a cancel handle for an in-flight obsolete attempt.
func (m *MetricsHandler) prepareCandidateGenerationLocked(attemptRevision uint64) (context.Context, context.CancelFunc, bool) {
	if m.workerStopping() || m.configRevision.Load() != attemptRevision {
		return nil, nil, false
	}
	runCtx := m.runContext()
	if runCtx.Err() != nil {
		return nil, nil, false
	}
	owner := m.requestOwner
	if owner == nil || owner.Err() != nil {
		return nil, nil, false
	}

	genCtx, genCancel := resourceContext(runCtx, owner)
	m.activeCandidateGen = attemptRevision
	m.activeCancel = genCancel
	return genCtx, genCancel, true
}

func resourceContext(runCtx, owner context.Context) (context.Context, context.CancelFunc) {
	// Builders receive the request's values and deadline. A handler run
	// can also end work requested with an independent caller context.
	var genCtx context.Context
	var genCancel context.CancelFunc
	if deadline, ok := runCtx.Deadline(); ok && runCtx.Done() != owner.Done() {
		genCtx, genCancel = context.WithDeadline(owner, deadline)
	} else {
		genCtx, genCancel = context.WithCancel(owner)
	}
	if runCtx.Done() != nil && runCtx.Done() != owner.Done() {
		stop := context.AfterFunc(runCtx, genCancel)
		return genCtx, func() {
			stop()
			genCancel()
		}
	}

	return genCtx, genCancel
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
	var finish func(bool) ksmtypes.FilterChanges
	if b := m.nativeBuilder(); b != nil {
		finish = b.BeginConfiguration()
	}
	rebuild, err := configure()
	commit := err == nil && ctx.Err() == nil
	if finish != nil {
		changes := finish(commit)
		if commit {
			if changes.EnabledResources != nil && len(m.resourceStores) > 0 {
				m.retireRemovedResourcesLocked(changes.EnabledResources, changes.RemovedClients)
			}
			m.restrictFallbacksLocked(changes)
			if len(m.temporary) > 0 {
				if !sameOwner(ctx, m.requestOwner) {
					m.clearTemporaryLocked()
				} else {
					m.refreshTemporaryLocked(changes)
				}
			}
		}
	}
	if !commit {
		m.curShard, m.curTotalShards = previousShard, previousTotal
	}
	return commit && rebuild, err
}

// restrictFallbacksLocked runs before another scrape can observe the
// committed configuration. Previously handed-out snapshots stay immutable.
func (m *MetricsHandler) restrictFallbacksLocked(changes ksmtypes.FilterChanges) {
	if changes.SelectorChanged || changes.Namespaces != nil || changes.FamilyFilter != nil {
		writers := m.mutableWritersLocked()
		kept := writers[:0]
		for _, writer := range writers {
			name := writer.ResourceName
			resource := m.resourceStores[name]
			var removed map[<-chan struct{}]bool
			if changes.SelectorChanged || changes.Namespaces != nil {
				// An all-namespace watch cannot be split after rendering.
				// Keep explicit watches in the intersection of both scopes.
				resource.namespaceStores = slices.DeleteFunc(resource.namespaceStores, func(part ksmtypes.NamespaceStores) bool {
					if part.IgnoresFieldSelector || (!changes.SelectorChanged && changes.Namespaces[part.Namespace]) {
						return false
					}
					part.Stop()
					if removed == nil {
						removed = make(map[<-chan struct{}]bool)
					}
					for _, store := range part.Stores {
						removed[store.InitialSyncDone()] = true
					}
					return true
				})
				if len(resource.namespaceStores) == 0 {
					delete(m.resourceStores, name)
					continue
				}
			}
			view := writer.RestrictFallback(removed, changes.FamilyFilter)
			if view == nil {
				resource.stop()
				delete(m.resourceStores, name)
				continue
			}
			m.resourceStores[name] = resource
			kept = append(kept, view)
		}
		clear(writers[len(kept):])
		m.metricsWriters = kept
		if len(kept) == 0 {
			m.writersReady.Store(false)
		}
	}
	if len(changes.Labels) == 0 && len(changes.Annotations) == 0 {
		return
	}
	for i, w := range m.metricsWriters {
		name := w.ResourceName
		labels, annotations := changes.Labels[name], changes.Annotations[name]
		if !labels && !annotations {
			continue
		}
		// Mask both the published writer and its backing namespace stores.
		// A later retry can republish any of these stores independently.
		m.mutableWritersLocked()[i] = w.WithoutMetadata(labels, annotations)
		for _, part := range m.resourceStores[name].namespaceStores {
			for j, store := range part.Stores {
				part.Stores[j] = store.WithoutMetadata(labels, annotations)
			}
		}
	}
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
	previous := m.requestOwner
	if configure == nil {
		m.forceRefreshRev = revision
	} else if previous == nil || previous.Err() != nil {
		m.forceRefreshRev = 0
	}
	m.requestOwner = callerCtx
	if m.activeCancel != nil && m.storeSyncTimeout > 0 {
		m.activeCancel()
	}
	var waiter *syncWaiter
	if wait {
		waiter = &syncWaiter{revision: revision, done: make(chan struct{})}
		// A custom constructor may hold mtx while another resource waits
		// to publish under rebuildMu. Let the caller time out independently
		// of both locks without canceling the watches.
		if m.rollingBuilderLocked(callerCtx) != nil || (m.storeSyncTimeout > 0 && sameOwner(previous, callerCtx) && m.nativeBuilder() != nil) {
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
	// Only the worker and Close release waiters, both under rebuildMu.
	// DeleteFunc also clears references to completed waiters and their timers.
	m.syncWaiters = slices.DeleteFunc(m.syncWaiters, func(w *syncWaiter) bool {
		if w.revision > revision {
			return false
		}
		close(w.done)
		return true
	})
}

func (m *MetricsHandler) rebuildWorker() {
	defer m.workerWG.Done()
	var batch candidateBatch
	defer batch.stop()
	for {
		m.rebuildMu.Lock()
		if m.workerStopping() || m.requestOwner == nil {
			// Enqueue and idle exit share the same lock, so the next
			// request will always have a worker.
			m.workerRunning = false
			m.rebuildMu.Unlock()
			return
		}
		rev, owner := m.configRevision.Load(), m.requestOwner
		m.rebuildMu.Unlock()

		m.releaseSyncWaitersThrough(rev - 1)
		delay := m.storeSyncTimeout
		for {
			retry := m.runOneCandidate(rev, &batch)
			// Preserve the next observation window through cooldown. A discovery
			// revision can interrupt the delay without resetting a slow LIST's budget.
			if retry && batch.owner != nil {
				batch.discardWatches()
				batch.deadline = time.Time{}
				batch.initial = time.Time{}
				batch.window = m.nextRetryDelay(max(batch.window, m.storeSyncTimeout))
			} else if m.configRevision.Load() == rev {
				batch.stop()
			}
			m.releaseSyncWaitersThrough(rev)
			if !retry || !m.cooldown(owner, rev, delay) {
				break
			}
			delay = m.nextRetryDelay(delay)
		}

		m.rebuildMu.Lock()
		if m.configRevision.Load() == rev || !sameOwner(owner, m.requestOwner) {
			m.mtx.Lock()
			m.clearTemporaryLocked()
			m.mtx.Unlock()
		}
		if m.configRevision.Load() == rev {
			m.requestOwner = nil
		}
		m.rebuildMu.Unlock()
	}
}

// Double the delay up to five minutes, preserving longer configured
// timeouts and avoiding overflow.
func (m *MetricsHandler) nextRetryDelay(delay time.Duration) time.Duration {
	return delay + min(delay, max(m.storeSyncTimeout, 5*time.Minute)-delay)
}

func (m *MetricsHandler) workerStopping() bool {
	select {
	case <-m.workerStop:
		return true
	default:
		return false
	}
}

func (m *MetricsHandler) cooldown(owner context.Context, rev uint64, delay time.Duration) bool {
	run := m.runContext()
	if m.configRevision.Load() != rev || owner.Err() != nil || run.Err() != nil {
		return false
	}
	// Keep shard retries from lining up after a shared API failure. Cap
	// the adjustment independently so long configured timeouts cannot overflow.
	spread := min(delay/5, time.Minute)
	timer := time.NewTimer(delay - time.Duration(rand.Int64N(int64(spread)+1))) //nolint:gosec // Retry jitter does not need cryptographic randomness.
	defer timer.Stop()
	for {
		select {
		case <-m.workerStop:
			return false
		case <-m.workerWake:
			if m.configRevision.Load() != rev {
				return false
			}
		case <-run.Done():
			return false
		case <-owner.Done():
			return false
		case <-timer.C:
			return m.configRevision.Load() == rev && owner.Err() == nil && run.Err() == nil
		}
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
	m.rebuildMu.Lock()
	genCtx, genCancel, ok := m.prepareCandidateGenerationLocked(attemptRevision)
	owner := m.requestOwner
	refresh := m.forceRefreshRev
	b := m.rollingBuilderLocked(owner)
	m.rebuildMu.Unlock()
	if !ok {
		return false
	}

	// Successful installation transfers cancellation to the handler.
	// All other exits release the attempt, including rolling builds whose
	// individual watches have independent lifetimes.
	installed := false
	defer func() {
		if !installed {
			m.clearActiveCandidateCancel(attemptRevision)
			genCancel()
		}
	}()

	// Only an explicit refresh invalidates unchanged in-flight LISTs.
	// Coalesced configuration updates retain the original refresh ID.
	if refresh != 0 && refresh != batch.refresh {
		batch.discardWatches()
		if batch.window > 0 {
			batch.deadline = time.Time{}
			batch.initial = time.Time{}
		}
		batch.refresh = refresh
		batch.window = 0
	}
	// Once native stores exist, merge per namespace even if all initial
	// LISTs are still pending. Adding a healthy resource must not reset them.
	if b != nil {
		m.rollResources(genCtx, owner, attemptRevision, b, refresh, batch)
		return false
	}
	resources := make(map[string]installedResource)
	writers, waitErr := m.doRebuild(genCtx, owner, attemptRevision, resources, batch)
	if m.beforeSwap != nil {
		m.beforeSwap()
	}

	if genCtx.Err() != nil || m.configRevision.Load() != attemptRevision {
		m.logSkippedInstall(genCtx, waitErr, len(writers))
		return false
	}
	if waitErr != nil {
		if errors.Is(waitErr, ksmtypes.ErrStoreSyncTimeout) {
			if !m.hasServingStores() {
				// Startup lists can outlive an observation window, including
				// lists in a replacement for an empty or still-unready generation.
				// The gated writers return 503 until at least one store syncs.
				if gated, hasStores := writers.WithInitialSyncGates(); hasStores &&
					m.installWriters(genCtx, attemptRevision, gated, genCancel, true, resources) {
					installed = true
					batch.published()
					klog.InfoS("Kept startup stores alive after sync timeout; only synced stores can serve")
					return false
				}
			}
			// A newer request may have won the publication lock while startup
			// was attempting to install its gated snapshot. Let it adopt the LISTs.
			if genCtx.Err() != nil || m.configRevision.Load() != attemptRevision {
				return false
			}
			if len(batch.jobs) > 0 {
				m.publishMissingNamespaces(genCtx, attemptRevision, batch, false)
			}
			klog.InfoS("Store sync observation window expired; retrying remaining replacements",
				"writerCount", len(writers),
			)
			return true
		}
		m.logSkippedInstall(genCtx, waitErr, len(writers))
		return false
	}
	if m.installWriters(genCtx, attemptRevision, writers, genCancel, false, resources) {
		installed = true
		batch.published()
		klog.InfoS("Installed metrics writers after store sync", "writerCount", len(writers))
		return false
	}
	if m.onCandidateCancel != nil {
		m.onCandidateCancel()
	}
	return false
}

// New namespace watches need their initial publication window even when a
// different LIST has earned a longer retry. Count pending watches as covered
// because their sync gates already let them join scrapes independently.
func (m *MetricsHandler) needsInitialWindowLocked(name string, parts namespaceStores) bool {
	old, extra := m.resourceStores[name].namespaceStores, m.temporary[name]
	if len(parts) == 0 {
		return false
	}
	if parts[0].Namespace == "" {
		return len(old)+len(extra) == 0
	}
	covered := make(map[string]bool, len(old)+len(extra))
	for _, group := range []namespaceStores{old, extra} {
		for _, part := range group {
			covered[part.Namespace] = true
		}
	}
	return slices.ContainsFunc(parts, func(p ksmtypes.NamespaceStores) bool { return !covered[p.Namespace] && len(p.Stores) > 0 })
}

// The candidate and temporary snapshot can retire in either order. Give
// each an idempotent release function and stop the watch on the second one.
func shareNamespace(part *ksmtypes.NamespaceStores) ksmtypes.NamespaceStores {
	stop := part.Stop
	var released atomic.Bool
	release := func() {
		if released.Swap(true) {
			stop()
		}
	}
	part.Stop = sync.OnceFunc(release)
	view := *part
	view.Stop = sync.OnceFunc(release)
	return view
}

func (m *MetricsHandler) shareMissingLocked(name string, parts namespaceStores, covered map[string]bool) {
	// A single resource can contain both a slow replacement and new
	// coverage. Keep the complete job alive for the atomic swap.
	extra := m.temporary[name]
	for _, part := range extra {
		covered[part.Namespace] = true
	}
	for i := range parts {
		part := &parts[i]
		if len(part.Stores) == 0 || covered[""] || covered[part.Namespace] || (part.Namespace == "" && len(covered) > 0) {
			continue
		}
		extra = append(extra, shareNamespace(part))
	}
	if len(extra) > 0 {
		if m.temporary == nil {
			m.temporary = make(map[string]namespaceStores)
		}
		m.temporary[name] = extra
	}
}

// Independent requests must not retire serving watches until the whole
// replacement syncs. Only borrow new, non-overlapping namespaces for scrapes.
// They keep their initial sync gates and survive the retry cooldown.
func (m *MetricsHandler) publishMissingNamespaces(ctx context.Context, rev uint64, batch *candidateBatch, early bool) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if ctx.Err() != nil || (m.requestOwner != nil && m.requestOwner.Err() != nil) || m.workerStopping() || m.configRevision.Load() != rev {
		return
	}
	for name, job := range batch.jobs {
		if job.parts.stopped() || (early && !m.needsInitialWindowLocked(name, job.parts)) {
			continue
		}
		old := m.resourceStores[name].namespaceStores
		// A denied all-namespace LIST must not displace a healthy scoped
		// temporary watch, even when no installed watch covers this resource.
		if len(job.parts) == 1 && job.parts[0].Namespace == "" && !synced(job.parts[0]) && slices.ContainsFunc(m.temporary[name], synced) {
			continue
		}
		covered := make(map[string]bool, len(old))
		for _, part := range old {
			covered[part.Namespace] = true
		}
		if early {
			m.shareMissingLocked(name, job.parts, covered)
			continue
		}
		var extra namespaceStores
		job.parts = slices.DeleteFunc(job.parts, func(part ksmtypes.NamespaceStores) bool {
			if len(part.Stores) == 0 || covered[""] || covered[part.Namespace] || (part.Namespace == "" && len(old) > 0) {
				return false
			}
			extra = append(extra, part)
			return true
		})
		if len(extra) > 0 {
			if m.temporary == nil {
				m.temporary = make(map[string]namespaceStores)
			}
			// Prefer a successful retry over an unsynced watch. Keep a live
			// fallback or an equivalent pending LIST when the retry failed.
			if prior := m.temporary[name]; len(prior) > 0 {
				extra, _ = extra.merge(prior, false, true)
			}
			m.temporary[name] = extra
			// A split job is no longer a complete candidate for adoption.
			job.parts.stop()
			delete(batch.jobs, name)
		}
	}
	m.refreshTemporaryLocked(ksmtypes.FilterChanges{})
}

func (m *MetricsHandler) clearTemporaryLocked() {
	for _, parts := range m.temporary {
		parts.stop()
	}
	m.temporary = nil
	m.temporaryWriters = nil
}

// Keep compatible additions across unrelated discovery revisions. Rebuild
// each affected writer once so its old and new namespaces share one header.
func (m *MetricsHandler) refreshTemporaryLocked(changes ksmtypes.FilterChanges) {
	enabled := changes.EnabledResources
	b := m.nativeBuilder()
	for name, parts := range m.temporary {
		_, selected := slices.BinarySearch(enabled, name)
		version, custom := b.ResourceVersions(name)
		if changes.NamespaceOnly {
			parts = slices.DeleteFunc(parts, func(part ksmtypes.NamespaceStores) bool {
				if changes.Namespaces == nil || part.IgnoresFieldSelector || changes.Namespaces[part.Namespace] {
					return false
				}
				part.Stop()
				return true
			})
			for i := range parts {
				parts[i].Version = version
			}
			m.temporary[name] = parts
		}
		if (enabled != nil && !selected) || !parts.reusable(version, custom) {
			parts.stop()
			delete(m.temporary, name)
		}
	}
	m.temporaryWriters = nil
	if len(m.temporary) == 0 {
		return
	}
	writers := make(metricsstore.MetricsWriterList, 0, len(m.metricsWriters)+len(m.temporary))
	for _, w := range m.metricsWriters {
		if _, ok := m.temporary[w.ResourceName]; !ok {
			writers = append(writers, w)
		}
	}
	for name, extra := range m.temporary {
		parts := append(slices.Clone(m.resourceStores[name].namespaceStores), extra...)
		view := parts.writer(name).WithFamilyLayout(extra[0].Stores[0])
		gated, _ := (metricsstore.MetricsWriterList{view}).WithInitialSyncGates()
		writers = append(writers, gated[0])
	}
	slices.SortFunc(writers, func(a, b *metricsstore.MetricsWriter) int { return strings.Compare(a.ResourceName, b.ResourceName) })
	m.temporaryWriters = writers
}

// Native builders support independent resource handoffs. Third-party
// builders that only expose Build retain atomic swaps.
type resourceBuilder interface {
	BeginConfiguration() func(bool) ksmtypes.FilterChanges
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

type installedResource struct {
	namespaceStores
	owner   context.Context
	refresh uint64 // explicit request already applied to this resource
}

// Contexts may share a Done channel but supply different values to LISTs.
func sameOwner(a, b context.Context) bool {
	return a != nil && reflect.ValueOf(a).Comparable() && a == b
}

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
	initial  time.Time // first publication deadline, retained across discovery changes
	window   time.Duration
	refresh  uint64
	owner    context.Context
	deadline time.Time
	jobs     map[string]*replacement
}

type replacement struct {
	name string
	// Retain the retry window and failed subset across unrelated discovery
	// changes, even during cooldown when there are no active watches.
	version, custom uint64
	window          time.Duration
	deadline        time.Time
	subset          []string
	parts           namespaceStores
	wait            func(context.Context) error
}

func (batch *candidateBatch) waitUntil(ctx context.Context, names []string, deadline time.Time) error {
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for _, name := range names {
		if err := batch.jobs[name].wait(wait); err != nil {
			return err
		}
	}
	return nil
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
	if !sameOwner(owner, batch.owner) {
		batch.discardWatches()
		// A new caller cannot inherit an extended retry deadline. Preserve
		// the original startup deadline across changes before the first sync.
		if batch.window > 0 {
			batch.deadline = time.Time{}
			batch.initial = time.Time{}
		}
		batch.owner = owner
		batch.window = 0
	}
	if batch.jobs == nil {
		batch.jobs = make(map[string]*replacement)
	}
	for name, job := range batch.jobs {
		version, custom := b.ResourceVersions(name)
		if _, ok := slices.BinarySearch(names, name); !ok || job.version != version || job.custom != custom ||
			(job.wait != nil && !job.parts.reusable(version, custom)) {
			job.parts.stop()
			delete(batch.jobs, name)
		}
	}
}

func (batch *candidateBatch) start(run, owner context.Context, b resourceBuilder, job *replacement) {
	if job.wait != nil {
		return
	}
	// A non-nil empty subset requests a full retry after an incompatible
	// layout. Normalize it here even if discovery interrupted the cooldown.
	if len(job.subset) == 0 {
		job.subset = nil
	}
	job.version, job.custom = b.ResourceVersions(job.name)
	job.parts, job.wait = b.BuildResource(job.name, job.subset, func() (context.Context, context.CancelFunc) {
		return resourceContext(run, owner)
	})
	batch.jobs[job.name] = job
}

func (m *MetricsHandler) rollResources(ctx, owner context.Context, rev uint64, b resourceBuilder, refresh uint64, batch *candidateBatch) {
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
		} else if old := m.resourceStores[name]; (refresh != 0 && old.refresh != refresh) || !old.reusable(b.ResourceVersions(name)) ||
			(!sameOwner(owner, old.owner) && !old.allSynced()) {
			pending = append(pending, &replacement{name: name})
		}
	}
	m.mtx.RUnlock()

	window := m.storeSyncTimeout
	for len(pending) > 0 && ctx.Err() == nil {
		// New LISTs share one initial deadline. Wait contexts never own
		// watches, so published stores survive the timeout.
		start := time.Now()
		deadline := start.Add(window)
		waitCtx, cancel := context.WithDeadline(ctx, deadline)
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
			// An adopted LIST keeps its original absolute deadline. Otherwise
			// discovery can postpone publishing synced siblings indefinitely.
			if job.wait == nil {
				job.window = max(window, job.window)
				job.deadline = start.Add(job.window)
			}
			batch.start(m.runContext(), owner, b, job)
			m.mtx.Unlock()
			workers.Go(func() {
				wait := waitCtx
				if !job.deadline.Equal(deadline) {
					var stop context.CancelFunc
					wait, stop = context.WithDeadline(ctx, job.deadline)
					defer stop()
				}
				err := job.wait(wait)
				failed, published := m.publishResource(ctx, rev, job.name, job.parts, job.subset != nil, err != nil)
				if published {
					job.parts, job.wait, job.subset = nil, nil, failed
					if failed != nil {
						job.window = m.nextRetryDelay(job.window)
					}
				}
			})
		}
		workers.Wait()
		cancel()
		pending = slices.DeleteFunc(pending, func(job *replacement) bool {
			if job.wait == nil && job.subset == nil {
				delete(batch.jobs, job.name)
			}
			return job.subset == nil
		})
		if len(pending) == 0 || ctx.Err() != nil {
			return
		}
		m.releaseSyncWaitersThrough(rev)
		if !m.cooldown(owner, rev, window) || ctx.Err() != nil {
			return
		}
		window = m.nextRetryDelay(window)
		m.mtx.Lock()
		b.BeginResources()
		m.mtx.Unlock()
	}
}

func (parts namespaceStores) allSynced() bool {
	for _, part := range parts {
		if !synced(part) {
			return false
		}
	}
	return true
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
func (parts namespaceStores) merge(old namespaceStores, retrying, reusePending bool) (namespaceStores, []string) {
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
			if serving || (reusePending && samePendingWatch(prior, p)) {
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
	if ctx.Err() != nil || (m.requestOwner != nil && m.requestOwner.Err() != nil) || m.workerStopping() || m.configRevision.Load() != rev {
		return nil, false
	}
	previous := m.resourceStores[name]
	old := previous.namespaceStores
	if parts.stopped() {
		parts.stop()
		if old.stopped() {
			old.stop()
			delete(m.resourceStores, name)
			m.metricsWriters = slices.DeleteFunc(m.mutableWritersLocked(), func(w *metricsstore.MetricsWriter) bool {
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
	var layout *metricsstore.MetricsStore
	if (pending || retrying) && len(parts) > 0 && len(parts[0].Stores) > 0 {
		layout = parts[0].Stores[0]
	}
	var retry []string
	switch {
	case pending && len(parts) > 0 && parts[0].Namespace == "" && len(old) > 0 && old[0].Namespace != "" && slices.ContainsFunc(old, synced):
		// A cluster-wide watch overlaps every scoped watch. Retain the
		// scoped data under the new filter until the whole LIST succeeds.
		parts.stop()
		parts, retry = old, []string{}
	case pending || retrying:
		parts, retry = parts.merge(old, retrying, sameOwner(m.requestOwner, previous.owner))
	default:
		old.stop()
	}
	writer := parts.writer(name)
	if layout != nil {
		writer = writer.WithFamilyLayout(layout)
	}
	// An enabled resource with no client can produce a writer with no
	// stores. It must not establish readiness on its own.
	if pending || retrying || !parts.allSynced() {
		gated, _ := (metricsstore.MetricsWriterList{writer}).WithInitialSyncGates()
		writer = gated[0]
	}
	writers := m.mutableWritersLocked()
	i, found := slices.BinarySearchFunc(writers, name, func(w *metricsstore.MetricsWriter, n string) int { return strings.Compare(w.ResourceName, n) })
	if found {
		writers[i] = writer
	} else {
		writers = slices.Insert(writers, i, writer)
	}
	m.metricsWriters = writers
	m.writersReady.Store(true)
	m.resourceStores[name] = installedResource{namespaceStores: parts, owner: m.requestOwner, refresh: m.forceRefreshRev}
	return retry, true
}

func (m *MetricsHandler) retireRemovedResources(ctx context.Context, rev uint64, names []string) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if ctx.Err() != nil || (m.requestOwner != nil && m.requestOwner.Err() != nil) || m.workerStopping() || m.configRevision.Load() != rev {
		return
	}
	m.retireRemovedResourcesLocked(names, nil)
}

func (m *MetricsHandler) retireRemovedResourcesLocked(names []string, removed map[string]bool) {
	m.metricsWriters = slices.DeleteFunc(m.mutableWritersLocked(), func(w *metricsstore.MetricsWriter) bool {
		if _, ok := slices.BinarySearch(names, w.ResourceName); ok && !removed[w.ResourceName] && !m.resourceStores[w.ResourceName].stopped() {
			return false
		}
		if parts, ok := m.resourceStores[w.ResourceName]; ok {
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
