/*
Copyright 2023 The Kubernetes Authors All rights reserved.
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

package discovery

import (
	"fmt"
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type groupVersionKindPlural struct {
	schema.GroupVersionKind
	Plural string
	// ClusterScoped is true when the CRD's spec.scope is Cluster.
	ClusterScoped bool
}

func (g groupVersionKindPlural) String() string {
	return fmt.Sprintf("%s/%s, Kind=%s, Plural=%s", g.Group, g.Version, g.Kind, g.Plural)
}

// gvkpKey includes the scope: if the informer misses a CRD deletion, a
// replacement that only changes spec.scope is delivered as an update.
func gvkpKey(gvkp groupVersionKindPlural) string {
	return gvkp.GroupVersionKind.String() + "\x00" + gvkp.Plural + "\x00" + strconv.FormatBool(gvkp.ClusterScoped)
}

type kindPlural struct {
	Kind          string
	Plural        string
	ClusterScoped bool
}

// CRDiscoverer provides a cache of the collected GVKs, along with helper utilities.
type CRDiscoverer struct {
	// CRDsAddEventsCounter tracks the number of times that the CRD informer triggered the "add" event.
	CRDsAddEventsCounter prometheus.Counter
	// CRDsUpdateEventsCounter tracks the number of times that the CRD informer triggered the "update" event.
	CRDsUpdateEventsCounter prometheus.Counter
	// CRDsDeleteEventsCounter tracks the number of times that the CRD informer triggered the "remove" event.
	CRDsDeleteEventsCounter prometheus.Counter
	// CRDsCacheCountGauge tracks the net amount of CRDs affecting the cache at this point.
	CRDsCacheCountGauge prometheus.Gauge
	// Map is a cache of the collected GVKs.
	Map map[string]map[string][]kindPlural
	// GVKToReflectorStopChanMap is a map of GVKs to channels that can be used to stop their corresponding reflector.
	GVKToReflectorStopChanMap map[string]chan struct{}
	// warnedMissingGVKs tracks fully-specified GVKs that were already logged as
	// absent from the cache. ResolveGVKToGVKPs runs on every discovery tick, so
	// this avoids re-logging the same missing CRD until it is resolved.
	warnedMissingGVKs map[string]struct{}
	// m is a mutex to protect the cache.
	m sync.RWMutex
	// ShouldUpdate is a flag that indicates whether the cache was updated.
	WasUpdated bool
	// cacheRevision changes whenever the discoverable GVK set changes.
	// Reconciliation uses it to keep WasUpdated set when the cache changes
	// again while it reconciles, and to reset the backoff of a failed rebuild
	// when the cache changes.
	cacheRevision uint64
}

// SafeRead executes the given function while holding a read lock.
func (r *CRDiscoverer) SafeRead(f func()) {
	r.m.RLock()
	defer r.m.RUnlock()
	f()
}

// SafeWrite executes the given function while holding a write lock.
func (r *CRDiscoverer) SafeWrite(f func()) {
	r.m.Lock()
	defer r.m.Unlock()
	f()
}

// markMissingGVKWarned records that the given GVK was found missing and reports
// whether this is the first time, so the caller logs only once per missing
// episode. The cache mutex protects warnedMissingGVKs.
func (r *CRDiscoverer) markMissingGVKWarned(gvk schema.GroupVersionKind) bool {
	firstTime := false
	r.SafeWrite(func() {
		firstTime = r.markMissingGVKWarnedLocked(gvk)
	})
	return firstTime
}

// markMissingGVKWarnedLocked is markMissingGVKWarned for a caller that already
// holds the cache lock. sync.RWMutex is not reentrant, so such a caller must not
// go through SafeWrite.
func (r *CRDiscoverer) markMissingGVKWarnedLocked(gvk schema.GroupVersionKind) bool {
	if r.warnedMissingGVKs == nil {
		r.warnedMissingGVKs = map[string]struct{}{}
	}
	key := gvk.String()
	if _, ok := r.warnedMissingGVKs[key]; ok {
		return false
	}
	r.warnedMissingGVKs[key] = struct{}{}
	return true
}

// clearMissingGVKWarningLocked forgets a previously recorded "missing" warning
// for the given GVK so that a future disappearance is logged again. The caller
// must hold the cache lock.
func (r *CRDiscoverer) clearMissingGVKWarningLocked(gvk schema.GroupVersionKind) {
	delete(r.warnedMissingGVKs, gvk.String())
}

// AppendToMap appends the given GVKs to the cache.
// It returns true when at least one kind entry was added or an existing kind's
// plural or scope changed.
func (r *CRDiscoverer) AppendToMap(gvkps ...groupVersionKindPlural) bool {
	changed := false
	if r.Map == nil {
		r.Map = map[string]map[string][]kindPlural{}
	}
	if r.GVKToReflectorStopChanMap == nil {
		r.GVKToReflectorStopChanMap = map[string]chan struct{}{}
	}
	for _, gvkp := range gvkps {
		if _, ok := r.Map[gvkp.Group]; !ok {
			r.Map[gvkp.Group] = map[string][]kindPlural{}
		}
		if _, ok := r.Map[gvkp.Group][gvkp.Version]; !ok {
			r.Map[gvkp.Group][gvkp.Version] = []kindPlural{}
		}
		alreadyExists := false
		for i, existing := range r.Map[gvkp.Group][gvkp.Version] {
			if existing.Kind == gvkp.Kind {
				alreadyExists = true
				if existing.Plural != gvkp.Plural || existing.ClusterScoped != gvkp.ClusterScoped {
					r.Map[gvkp.Group][gvkp.Version][i].Plural = gvkp.Plural
					r.Map[gvkp.Group][gvkp.Version][i].ClusterScoped = gvkp.ClusterScoped
					changed = true
					r.replaceStopChan(gvkp.GroupVersionKind.String())
				}
				break
			}
		}
		if !alreadyExists {
			r.Map[gvkp.Group][gvkp.Version] = append(r.Map[gvkp.Group][gvkp.Version], kindPlural{Kind: gvkp.Kind, Plural: gvkp.Plural, ClusterScoped: gvkp.ClusterScoped})
			changed = true
		}
		if _, exists := r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()]; !exists {
			r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()] = make(chan struct{})
		}
	}
	if changed {
		r.cacheRevision++
	}
	return changed
}

func (r *CRDiscoverer) replaceStopChan(gvk string) {
	if old, ok := r.GVKToReflectorStopChanMap[gvk]; ok {
		close(old)
	}
	r.GVKToReflectorStopChanMap[gvk] = make(chan struct{})
}

// GetStopChanForGVK returns the stop channel for the given GVK under the read lock.
func (r *CRDiscoverer) GetStopChanForGVK(gvk string) chan struct{} {
	var ch chan struct{}
	r.SafeRead(func() {
		ch = r.GVKToReflectorStopChanMap[gvk]
	})
	return ch
}

// RemoveFromMap removes the given GVKs from the cache.
// It returns true when at least one kind entry was removed. Stop channels are
// closed only for GVKs that were actually present.
func (r *CRDiscoverer) RemoveFromMap(gvkps ...groupVersionKindPlural) bool {
	changed := false
	for _, gvkp := range gvkps {
		if _, ok := r.Map[gvkp.Group]; !ok {
			continue
		}
		if _, ok := r.Map[gvkp.Group][gvkp.Version]; !ok {
			continue
		}
		for i, el := range r.Map[gvkp.Group][gvkp.Version] {
			if el.Kind == gvkp.Kind {
				if _, ok := r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()]; ok {
					close(r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()])
					delete(r.GVKToReflectorStopChanMap, gvkp.GroupVersionKind.String())
				}
				changed = true
				if len(r.Map[gvkp.Group][gvkp.Version]) == 1 {
					delete(r.Map[gvkp.Group], gvkp.Version)
					if len(r.Map[gvkp.Group]) == 0 {
						delete(r.Map, gvkp.Group)
					}
					break
				}
				r.Map[gvkp.Group][gvkp.Version] = append(r.Map[gvkp.Group][gvkp.Version][:i], r.Map[gvkp.Group][gvkp.Version][i+1:]...)
				break
			}
		}
	}
	if changed {
		r.cacheRevision++
	}
	return changed
}

// applyCRDUpdate applies only the changed GVKs from a CRD update. Status-only
// or metadata-only updates preserve existing reflector stop channels.
// The caller must hold r.m for writing.
func (r *CRDiscoverer) applyCRDUpdate(oldGVKPs, newGVKPs []groupVersionKindPlural) bool {
	// nil means extractGVKPs could not read the object, or a version-level parse
	// failure left an otherwise empty result. Treating that as "all versions
	// removed" would close live reflector channels for a CRD that still exists,
	// so skip the event. A non-nil empty slice means every version was
	// successfully read as unserved; tear those GVKs down.
	if newGVKPs == nil {
		return false
	}
	if equalGVKPSet(oldGVKPs, newGVKPs) {
		return false
	}
	removed, added := diffGVKPs(oldGVKPs, newGVKPs)
	changed := r.RemoveFromMap(removed...)
	if r.AppendToMap(added...) {
		changed = true
	}
	if changed {
		r.WasUpdated = true
	}
	return changed
}

// equalGVKPSet reports whether a and b contain the same GVK+plural+scope entries,
// ignoring order.
func equalGVKPSet(a, b []groupVersionKindPlural) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, gvkp := range a {
		counts[gvkpKey(gvkp)]++
	}
	for _, gvkp := range b {
		key := gvkpKey(gvkp)
		if counts[key] == 0 {
			return false
		}
		counts[key]--
	}
	return true
}

// diffGVKPs returns entries present only in old and only in new.
func diffGVKPs(oldGVKPs, newGVKPs []groupVersionKindPlural) (removed, added []groupVersionKindPlural) {
	oldSet := make(map[string]groupVersionKindPlural, len(oldGVKPs))
	newSet := make(map[string]groupVersionKindPlural, len(newGVKPs))
	for _, gvkp := range oldGVKPs {
		oldSet[gvkpKey(gvkp)] = gvkp
	}
	for _, gvkp := range newGVKPs {
		newSet[gvkpKey(gvkp)] = gvkp
	}
	for key, gvkp := range oldSet {
		if _, ok := newSet[key]; !ok {
			removed = append(removed, gvkp)
		}
	}
	for key, gvkp := range newSet {
		if _, ok := oldSet[key]; !ok {
			added = append(added, gvkp)
		}
	}
	return removed, added
}
