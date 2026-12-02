/*
Copyright 2018 The Kubernetes Authors All rights reserved.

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

package metricsstore

import (
	"encoding/binary"
	"math"
	"runtime"
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/cache"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
)

var _ cache.TransformingStore = &MetricsStore{}

const numMetricShards = 64

type storeEntry struct {
	blob  []byte
	rv    uint64
	gen   uint32
	hasRV bool
}

type shardEntry struct {
	uid types.UID
	storeEntry
}

type metricsShard struct {
	mu      sync.RWMutex
	entries []shardEntry
	index   map[types.UID]int
}

// shardedMetricsMap stores per-object compact metric blobs partitioned across
// fixed shards. Each shard keeps a dense entry slice paired with a UID->index
// lookup map: typed slice elements avoid sync.Map's per-entry interface boxing
// and pointer chasing, give WriteAll fast deterministic linear scans, allow
// in-place generation updates during Replace, and preserve pointer sharing
// across cloned MetricsStores.
type shardedMetricsMap struct {
	shards [numMetricShards]metricsShard
	count  atomic.Int64
}

func newShardedMetricsMap() *shardedMetricsMap {
	return &shardedMetricsMap{}
}

func shardIndex(uid types.UID) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(uid); i++ {
		h ^= uint32(uid[i])
		h *= prime32
	}
	return h & (numMetricShards - 1)
}

func (sm *shardedMetricsMap) Len() int {
	n := sm.count.Load()
	if n <= 0 {
		return 0
	}
	return int(n)
}

func (sm *shardedMetricsMap) loadEntry(uid types.UID) (storeEntry, bool) {
	sh := &sm.shards[shardIndex(uid)]
	sh.mu.RLock()
	var e storeEntry
	var ok bool
	if sh.index != nil {
		var idx int
		if idx, ok = sh.index[uid]; ok {
			e = sh.entries[idx].storeEntry
		}
	}
	sh.mu.RUnlock()
	return e, ok
}

// Load implements the subset of sync.Map.Load used by unit tests.
func (sm *shardedMetricsMap) Load(uid types.UID) ([]byte, bool) {
	e, ok := sm.loadEntry(uid)
	return e.blob, ok
}

func (sm *shardedMetricsMap) store(uid types.UID, e storeEntry) {
	sh := &sm.shards[shardIndex(uid)]
	sh.mu.Lock()
	if sh.index == nil {
		sh.index = make(map[types.UID]int)
	}
	idx, existed := sh.index[uid]
	if existed {
		sh.entries[idx].storeEntry = e
	} else {
		sh.index[uid] = len(sh.entries)
		sh.entries = append(sh.entries, shardEntry{uid: uid, storeEntry: e})
	}
	sh.mu.Unlock()
	if !existed {
		sm.count.Add(1)
	}
}

func (sm *shardedMetricsMap) deleteUID(uid types.UID) bool {
	sh := &sm.shards[shardIndex(uid)]
	sh.mu.Lock()
	if sh.index == nil {
		sh.mu.Unlock()
		return false
	}
	idx, existed := sh.index[uid]
	if existed {
		last := len(sh.entries) - 1
		if idx != last {
			moved := sh.entries[last]
			sh.entries[idx] = moved
			sh.index[moved.uid] = idx
		}
		sh.entries[last] = shardEntry{}
		sh.entries = sh.entries[:last]
		delete(sh.index, uid)
		if len(sh.entries) == 0 && cap(sh.entries) > 64 {
			sh.entries = nil
			sh.index = nil
		}
	}
	sh.mu.Unlock()
	if existed {
		sm.count.Add(-1)
	}
	return existed
}

func (sm *shardedMetricsMap) markIfExists(uid types.UID, gen uint32) bool {
	sh := &sm.shards[shardIndex(uid)]
	sh.mu.Lock()
	if sh.index == nil {
		sh.mu.Unlock()
		return false
	}
	idx, ok := sh.index[uid]
	if !ok {
		sh.mu.Unlock()
		return false
	}
	e := &sh.entries[idx]
	newlyMarked := e.gen != gen
	if newlyMarked {
		e.gen = gen
	}
	sh.mu.Unlock()
	return newlyMarked
}

func (sm *shardedMetricsMap) markGenIfEqual(uid types.UID, fromGen, toGen uint32) {
	sh := &sm.shards[shardIndex(uid)]
	sh.mu.Lock()
	if sh.index != nil {
		if idx, ok := sh.index[uid]; ok && sh.entries[idx].gen == fromGen {
			sh.entries[idx].gen = toGen
		}
	}
	sh.mu.Unlock()
}

func (sm *shardedMetricsMap) sweepNotGen(gen uint32) {
	var deleted int64
	for i := range sm.shards {
		sh := &sm.shards[i]
		sh.mu.Lock()
		write := 0
		for read := range sh.entries {
			e := sh.entries[read]
			if e.gen != gen {
				delete(sh.index, e.uid)
				deleted++
				continue
			}
			if write != read {
				sh.entries[write] = e
				sh.index[e.uid] = write
			}
			write++
		}
		if write < len(sh.entries) {
			clear(sh.entries[write:])
			sh.entries = sh.entries[:write]
			switch {
			case write == 0 && cap(sh.entries) > 64:
				sh.entries = nil
				sh.index = nil
			case cap(sh.entries) > 64 && write*4 < cap(sh.entries):
				shrunk := make([]shardEntry, write)
				copy(shrunk, sh.entries)
				sh.entries = shrunk
			}
		}
		sh.mu.Unlock()
	}
	if deleted > 0 {
		sm.count.Add(-deleted)
	}
}

func (sm *shardedMetricsMap) resetGen() {
	for i := range sm.shards {
		sh := &sm.shards[i]
		sh.mu.Lock()
		for j := range sh.entries {
			sh.entries[j].gen = 0
		}
		sh.mu.Unlock()
	}
}

func (sm *shardedMetricsMap) appendCursors(dst []objCursor) []objCursor {
	for i := range sm.shards {
		sh := &sm.shards[i]
		sh.mu.RLock()
		for j := range sh.entries {
			blob := sh.entries[j].blob
			var c objCursor
			if len(blob) > 0 {
				prefixLen, off := decodeUvarintLen(blob, 0)
				prefixEnd := off + prefixLen
				c = objCursor{
					blob:        blob,
					pos:         prefixEnd,
					prefixStart: off,
					prefixEnd:   prefixEnd,
				}
			}
			dst = append(dst, c)
		}
		sh.mu.RUnlock()
	}
	return dst
}

// Range implements the subset of sync.Map.Range used by unit tests.
func (sm *shardedMetricsMap) Range(fn func(key, value any) bool) {
	for i := range sm.shards {
		sh := &sm.shards[i]
		sh.mu.RLock()
		for j := range sh.entries {
			if !fn(sh.entries[j].uid, sh.entries[j].blob) {
				sh.mu.RUnlock()
				return
			}
		}
		sh.mu.RUnlock()
	}
}

// parseNumericRV parses canonical base-10 uint64 Kubernetes ResourceVersions
// (such as etcd revisions) without allocating. Empty, non-numeric, or
// leading-zero strings return ok=false so they are never deduplicated.
func parseNumericRV(rv string) (uint64, bool) {
	if len(rv) == 0 || len(rv) > 20 || (len(rv) > 1 && rv[0] == '0') {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(rv); i++ {
		c := rv[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// MetricsStore implements the k8s.io/client-go/tools/cache.Store
// interface. Instead of storing entire Kubernetes objects, it stores metrics
// generated based on those objects.
type MetricsStore struct {
	// metrics points to a sharded map indexed by Kubernetes object id, containing
	// a compact prefix-factored encoded byte blob of non-empty metric families.
	// It's a pointer so cloned stores can safely share the same backing storage
	// without copying or mutating it.
	metrics *shardedMetricsMap

	// lastResourceVersion points to a string containing the last resource version seen.
	// It's a pointer so cloned stores can safely share the same resource version.
	lastResourceVersion *string
	// lastResourceVersionMu points to a mutex protecting lastResourceVersion.
	lastResourceVersionMu *sync.RWMutex

	// generateMetricsFunc generates metrics based on a given Kubernetes object
	// and returns them grouped by metric family.
	generateMetricsFunc func(any) []metric.FamilyInterface
	// headers contains the header (TYPE and HELP) of each metric family. It is
	// later on zipped with with their corresponding metric families in
	// MetricStore.WriteAll().
	headers []string

	headersOpenMetrics []string
	headersTextPlain   []string
	metricNames        []string

	// objectLimit is the maximum number of objects kept in the store, 0 means
	// no limit. objectCount tracks the number of objects currently stored and
	// is only maintained when a limit is set. It is only accessed by Add,
	// Delete and Replace, which the reflector calls from a single goroutine,
	// so it needs no synchronization.
	objectLimit int64
	objectCount int64
	// replaceGen tracks the active Replace generation on the reflector goroutine
	// so unlisted entries can be swept without allocating a listed UID map.
	replaceGen uint32
	// onObjectDropped is called for every add or update of an object that is
	// not stored because objectLimit was reached.
	onObjectDropped func()
}

// Option configures a MetricsStore.
type Option func(*MetricsStore)

// WithObjectLimit limits the number of objects the store keeps. Once the limit
// is reached, new objects are not stored until existing ones are deleted;
// updates to objects already in the store are still applied. onDropped, if not
// nil, is called for every add or update of an object that is not stored. A
// limit of 0 disables it.
func WithObjectLimit(limit int64, onDropped func()) Option {
	return func(s *MetricsStore) {
		s.objectLimit = limit
		s.onObjectDropped = onDropped
	}
}

// NewMetricsStore returns a new MetricsStore
func NewMetricsStore(headers []string, generateFunc func(any) []metric.FamilyInterface, opts ...Option) *MetricsStore {
	rv := ""
	headersOpenMetrics, headersTextPlain, metricNames := precomputeHeaders(headers)
	s := &MetricsStore{
		generateMetricsFunc:   generateFunc,
		headers:               headers,
		headersOpenMetrics:    headersOpenMetrics,
		headersTextPlain:      headersTextPlain,
		metricNames:           metricNames,
		metrics:               newShardedMetricsMap(),
		lastResourceVersion:   &rv,
		lastResourceVersionMu: &sync.RWMutex{},
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// precomputeHeaders parses each header once at store construction, returning the
// rewritten header for both exposition formats plus the metric name it declares.
// SanitizeHeaders runs on every scrape and would otherwise redo this work per
// header, per store, per request.
func precomputeHeaders(headers []string) (headersOpenMetrics, headersTextPlain, metricNames []string) {
	headersOpenMetrics = make([]string, len(headers))
	headersTextPlain = make([]string, len(headers))
	metricNames = make([]string, len(headers))
	for i, h := range headers {
		mName, rHeaderOM := parseHeaderStatic(h, false)
		_, rHeaderText := parseHeaderStatic(h, true)
		headersOpenMetrics[i] = rHeaderOM
		headersTextPlain[i] = rHeaderText
		metricNames[i] = mName
	}
	return headersOpenMetrics, headersTextPlain, metricNames
}

// Implementing k8s.io/client-go/tools/cache.Store interface

// Add inserts adds to the MetricsStore by calling the metrics generator functions and
// adding the generated metrics to the metrics map that underlies the MetricStore.
func (s *MetricsStore) Add(obj any) error {
	// Objects rendered by Transformer are only expected in Replace at the end
	// of a WatchList initial sync, which stores them itself; this keeps Add
	// working should a reflector hand one over directly.
	if r, ok := obj.(*renderedObject); ok {
		if r.reused {
			if existing, exists := s.metrics.loadEntry(r.uid); exists && existing.hasRV && existing.rv == r.rv {
				return nil
			}
		}
		if !s.admit(r.uid) {
			return nil
		}
		s.metrics.store(r.uid, storeEntry{
			blob:  r.wait(),
			rv:    r.rv,
			hasRV: r.hasRV,
			gen:   s.replaceGen,
		})
		return nil
	}

	o, err := meta.Accessor(obj)
	if err != nil {
		return err
	}

	rvStr := o.GetResourceVersion()
	s.setLastResourceVersion(rvStr)

	uid := o.GetUID()
	rv, hasRV := parseNumericRV(rvStr)

	existing, exists := s.metrics.loadEntry(uid)
	if !exists {
		// The object limit has to be enforced here and not only on List: objects
		// created after the initial List, and updates to objects the List dropped,
		// arrive through the watch.
		if s.objectLimit > 0 {
			if s.objectCount >= s.objectLimit {
				if s.onObjectDropped != nil {
					s.onObjectDropped()
				}
				return nil
			}
			s.objectCount++
		}
	} else if hasRV && existing.hasRV && existing.rv == rv {
		return nil
	}

	families := s.generateMetricsFunc(obj)

	s.metrics.store(uid, storeEntry{
		blob:  renderFamilies(families),
		rv:    rv,
		hasRV: hasRV,
		gen:   s.replaceGen,
	})

	return nil
}

// admit reports whether the object with the given UID may be stored under the
// object limit, and counts it if it is new. It calls onObjectDropped for an
// object that is not admitted.
func (s *MetricsStore) admit(uid types.UID) bool {
	if s.objectLimit <= 0 {
		return true
	}
	if _, exists := s.metrics.loadEntry(uid); exists {
		return true
	}
	if s.objectCount >= s.objectLimit {
		if s.onObjectDropped != nil {
			s.onObjectDropped()
		}
		return false
	}
	s.objectCount++
	return true
}

// objectUID returns the UID an object is stored under.
func objectUID(obj any) (types.UID, error) {
	if r, ok := obj.(*renderedObject); ok {
		return r.uid, nil
	}
	o, err := meta.Accessor(obj)
	if err != nil {
		return "", err
	}
	return o.GetUID(), nil
}

// byteAppender is implemented by families that can render themselves into a
// caller-provided buffer, letting all families of one object share a single
// allocation.
type byteAppender interface {
	AppendBytes(b []byte) []byte
	SizeHint() int
}

const maxRenderScratchCap = 1 << 20

type renderScratch struct {
	prefix []byte
	tail   []byte
	body   []byte
}

var renderBufPool = sync.Pool{
	New: func() any {
		return &renderScratch{
			prefix: make([]byte, 0, 512),
			tail:   make([]byte, 0, 512),
			body:   make([]byte, 0, 4096),
		}
	},
}

func appendUvarintLen(b []byte, n int) []byte {
	if n < 0x80 {
		return append(b, byte(n)) //nolint:gosec // G115: callers pass non-negative lengths and indices (< 0x80).
	}
	return binary.AppendUvarint(b, uint64(n)) //nolint:gosec // G115: callers pass non-negative lengths and indices.
}

func unwrapFamily(f metric.FamilyInterface) (*metric.Family, bool) {
	switch v := f.(type) {
	case *metric.Family:
		return v, true
	case metric.Family:
		return &v, true
	default:
		return nil, false
	}
}

// commonLabelPrefix inspects all metrics across families and computes the
// longest shared leading (key, value) label prefix when every family is a
// concrete metric.Family and all label slices are well-formed.
func commonLabelPrefix(families []metric.FamilyInterface) (refKeys, refVals []string, prefixCount, totalMetrics int, ok bool) {
	prefixCount = -1
	for _, f := range families {
		fam, isConcrete := unwrapFamily(f)
		if !isConcrete {
			return nil, nil, 0, 0, false
		}
		if fam == nil || len(fam.Metrics) == 0 {
			continue
		}
		totalMetrics += len(fam.Metrics)
		for _, m := range fam.Metrics {
			if len(m.LabelKeys) != len(m.LabelValues) {
				// Let AppendBytes trigger the standard panic with exact message.
				return nil, nil, 0, 0, false
			}
			if prefixCount < 0 {
				prefixCount = len(m.LabelKeys)
				refKeys = m.LabelKeys
				refVals = m.LabelValues
				if prefixCount == 0 {
					return nil, nil, 0, totalMetrics, false
				}
				continue
			}
			if len(m.LabelKeys) < prefixCount {
				prefixCount = len(m.LabelKeys)
			}
			for j := 0; j < prefixCount; j++ {
				if m.LabelKeys[j] != refKeys[j] || m.LabelValues[j] != refVals[j] {
					prefixCount = j
					break
				}
			}
			if prefixCount == 0 {
				return nil, nil, 0, totalMetrics, false
			}
		}
	}
	return refKeys, refVals, prefixCount, totalMetrics, true
}

func encodePrefixFactoredBlob(sc *renderScratch, families []metric.FamilyInterface, prefixKeys, prefixVals []string) []byte {
	prefixCount := len(prefixKeys)
	sc.prefix = metric.AppendPrefixLabels(sc.prefix[:0], prefixKeys, prefixVals)
	b := appendUvarintLen(sc.body[:0], len(sc.prefix))
	b = append(b, sc.prefix...)

	for i, f := range families {
		fam, _ := unwrapFamily(f)
		if fam == nil || len(fam.Metrics) == 0 {
			continue
		}
		b = appendUvarintLen(b, i)
		b = appendUvarintLen(b, len(fam.Name))
		b = append(b, fam.Name...)
		b = appendUvarintLen(b, len(fam.Metrics))
		for _, m := range fam.Metrics {
			tail := m.AppendTailFrom(sc.tail[:0], prefixCount)
			sc.tail = tail
			b = appendUvarintLen(b, len(tail))
			b = append(b, tail...)
		}
	}
	sc.body = b
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func encodeRawBlob(sc *renderScratch, families []metric.FamilyInterface) []byte {
	// Raw fallback path (prefixLen == 0): single-metric objects, zero-label
	// metrics, heterogeneous label keys, or custom FamilyInterface implementations.
	b := sc.body[:0]
	b = append(b, 0)
	hasAny := false
	for i, f := range families {
		var famBytes []byte
		if a, ok := f.(byteAppender); ok {
			famBytes = a.AppendBytes(sc.tail[:0])
			sc.tail = famBytes
		} else {
			famBytes = f.ByteSlice()
		}
		if len(famBytes) == 0 {
			continue
		}
		hasAny = true
		b = appendUvarintLen(b, i)
		b = appendUvarintLen(b, len(famBytes))
		b = append(b, famBytes...)
	}
	sc.body = b
	if !hasAny {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// renderFamilies renders every non-empty family of an object into a single
// pointer-free, prefix-factored compact byte blob using pooled scratch buffers.
// When multiple metrics across an object share leading (key, value) label pairs,
// the common prefix is formatted and stored once per object and expanded during
// WriteAll, eliminating per-family slice headers, GC pointers, and repeated
// label prefixes from steady-state heap and WatchList relist residency.
func renderFamilies(families []metric.FamilyInterface) []byte {
	if len(families) == 0 {
		return nil
	}

	refKeys, refVals, prefixCount, totalMetrics, canPrefix := commonLabelPrefix(families)
	if canPrefix && totalMetrics == 0 {
		return nil
	}

	sc := renderBufPool.Get().(*renderScratch)
	defer func() {
		if cap(sc.prefix) <= maxRenderScratchCap && cap(sc.tail) <= maxRenderScratchCap && cap(sc.body) <= maxRenderScratchCap {
			sc.prefix = sc.prefix[:0]
			sc.tail = sc.tail[:0]
			sc.body = sc.body[:0]
			renderBufPool.Put(sc)
		}
	}()

	if canPrefix && prefixCount > 0 && totalMetrics >= 2 {
		return encodePrefixFactoredBlob(sc, families, refKeys[:prefixCount], refVals[:prefixCount])
	}
	return encodeRawBlob(sc, families)
}

// Update updates the existing entry in the MetricsStore.
func (s *MetricsStore) Update(obj any) error {
	return s.Add(obj)
}

// Delete deletes an existing entry in the MetricsStore.
func (s *MetricsStore) Delete(obj any) error {

	o, err := meta.Accessor(obj)
	if err != nil {
		return err
	}

	s.setLastResourceVersion(o.GetResourceVersion())

	if s.metrics.deleteUID(o.GetUID()) && s.objectLimit > 0 {
		s.objectCount--
	}

	return nil
}

// List implements the List method of the store interface.
func (s *MetricsStore) List() []any {
	return nil
}

// ListKeys implements the ListKeys method of the store interface.
func (s *MetricsStore) ListKeys() []string {
	return nil
}

// Get implements the Get method of the store interface.
func (s *MetricsStore) Get(_ any) (item any, exists bool, err error) {
	return nil, false, nil
}

// GetByKey implements the GetByKey method of the store interface.
func (s *MetricsStore) GetByKey(_ string) (item any, exists bool, err error) {
	return nil, false, nil
}

// Replace will delete the contents of the store, using instead the given list,
// and records the provided resourceVersion as the last sync resource version.
//
// The store is read concurrently by WriteAll, so it is never emptied: the
// objects missing from the list are deleted first, and only then is every
// listed object upserted. A scrape during a relist therefore sees each surviving
// object, rather than whatever subset had been re-added so far, and never sees
// a deleted object next to the objects that were created since.
func (s *MetricsStore) Replace(list []any, resourceVersion string) error {
	if s.replaceGen >= math.MaxUint32-1 {
		s.metrics.resetGen()
		s.replaceGen = 0
	}
	// Two distinct generations separate surviving pre-Replace entries (markGen)
	// from entries modified or stored during this Replace (storeGen). Only an
	// entry still at markGen is eligible for the unchanged-RV fast path, so
	// duplicate UIDs with changing RVs in the same list always render and apply
	// in strict list order even while earlier entries are still in flight.
	markGen := s.replaceGen + 1
	storeGen := s.replaceGen + 2
	s.replaceGen = storeGen
	hasExisting := s.metrics.Len() > 0

	var kept int64
	for _, o := range list {
		uid, err := objectUID(o)
		if err != nil {
			return err
		}
		if hasExisting && s.metrics.markIfExists(uid, markGen) {
			kept++
		}
	}

	if hasExisting {
		s.metrics.sweepNotGen(markGen)
	}
	// The objects kept are the ones counted against the limit; the upsert
	// below admits new ones while there is room.
	if s.objectLimit > 0 {
		s.objectCount = kept
	}

	// Render every object that is not rendered yet on the shared workers,
	// and store them in list order. Objects from a WatchList initial sync
	// were handed to the workers by Transformer as they arrived; objects from
	// a List are full objects and are handed over here. A bounded number of
	// objects is in flight at a time, so that on a relist each object's old
	// metrics are replaced, and can be collected, soon after its new ones are
	// rendered, rather than once the whole list is. The bound is several
	// objects per worker, so a slow object at the head does not idle them.
	maxInFlight := 32 * runtime.GOMAXPROCS(0)
	var inFlight []*renderedObject
	var pendingAdmitted map[types.UID]struct{}
	if s.objectLimit > 0 {
		pendingAdmitted = make(map[types.UID]struct{})
	}
	admitOnce := func(uid types.UID) bool {
		if s.objectLimit <= 0 {
			return true
		}
		// An admitted object is only stored once it is rendered, so
		// admit cannot tell that it was counted already.
		if _, alreadyAdmitted := pendingAdmitted[uid]; alreadyAdmitted {
			return true
		}
		if !s.admit(uid) {
			return false
		}
		pendingAdmitted[uid] = struct{}{}
		return true
	}
	storeRendered := func(keep int) {
		for len(inFlight) > keep {
			r := inFlight[0]
			inFlight[0] = nil
			inFlight = inFlight[1:]
			s.metrics.store(r.uid, storeEntry{
				blob:  r.wait(),
				rv:    r.rv,
				hasRV: r.hasRV,
				gen:   storeGen,
			})
		}
	}
	for _, o := range list {
		r := s.prepareReplaceItem(o, hasExisting, markGen, storeGen, admitOnce)
		if r == nil {
			continue
		}
		inFlight = append(inFlight, r)
		storeRendered(maxInFlight)
	}
	storeRendered(0)

	s.setLastResourceVersion(resourceVersion)

	return nil
}

// prepareReplaceItem returns the renderedObject to enqueue for o during Replace,
// or nil if o is unchanged in the store or rejected by objectLimit.
func (s *MetricsStore) prepareReplaceItem(o any, hasExisting bool, markGen, storeGen uint32, admitOnce func(types.UID) bool) *renderedObject {
	if r, ok := o.(*renderedObject); ok {
		if hasExisting && s.skipOrMarkStale(r.uid, markGen, storeGen, r.rv, r.reused && r.hasRV) {
			return nil
		}
		if !admitOnce(r.uid) {
			return nil
		}
		return r
	}

	metaObj, _ := meta.Accessor(o) // validated by Replace before sweeping
	uid := metaObj.GetUID()
	rv, hasRV := parseNumericRV(metaObj.GetResourceVersion())

	if hasExisting && s.skipOrMarkStale(uid, markGen, storeGen, rv, hasRV) {
		return nil
	}
	if !admitOnce(uid) {
		return nil
	}
	return s.renderAsync(uid, o, rv, hasRV)
}

// skipOrMarkStale checks whether uid already holds an unmodified markGen entry
// at rv (returning true to skip re-rendering/rewriting). If uid holds a markGen
// entry that is being replaced, its generation is moved to storeGen so any
// later duplicate UID in the same Replace list cannot skip against the stale RV.
func (s *MetricsStore) skipOrMarkStale(uid types.UID, markGen, storeGen uint32, rv uint64, canReuse bool) bool {
	existing, exists := s.metrics.loadEntry(uid)
	if !exists || existing.gen != markGen {
		return false
	}
	if canReuse && existing.hasRV && existing.rv == rv {
		return true
	}
	s.metrics.markGenIfEqual(uid, markGen, storeGen)
	return false
}

// Resync implements the Resync method of the store interface.
func (s *MetricsStore) Resync() error {
	return nil
}

// Transformer implements the cache.TransformingStore interface. During a
// WatchList initial sync, the reflector holds every object of the resource in
// a temporary store until the initial events end, and applies this transform
// to each object it puts there. Generating the metrics here lets the temporary
// store hold the metrics this store keeps anyway instead of whole objects,
// which lowers the memory peak of the initial sync.
//
// The rendered objects are not runtime.Objects, so client-go's WatchList data
// consistency check (KUBE_WATCHLIST_INCONSISTENCY_DETECTOR) cannot be used with
// this store.
//
// Unchanged objects during a relist reuse their existing immutable blob without
// regenerating metrics or duplicating heap memory. New or changed objects are
// rendered concurrently, see renderAsync.
func (s *MetricsStore) Transformer() cache.TransformFunc {
	return func(obj any) (any, error) {
		o, err := meta.Accessor(obj)
		if err != nil {
			return obj, nil
		}
		uid := o.GetUID()
		rv, hasRV := parseNumericRV(o.GetResourceVersion())
		if hasRV && s.metrics.Len() > 0 {
			if existing, exists := s.metrics.loadEntry(uid); exists && existing.hasRV && existing.rv == rv {
				return &renderedObject{
					uid:    uid,
					blob:   existing.blob,
					rv:     rv,
					hasRV:  true,
					reused: true,
				}, nil
			}
		}
		return s.renderAsync(uid, obj, rv, hasRV), nil
	}
}

// renderSlots bounds the number of objects rendered at the same time, across
// all stores. The reflectors of the different resources already sync
// concurrently, so a bound per store would oversubscribe the CPUs.
var renderSlots = make(chan struct{}, runtime.GOMAXPROCS(0))

// renderAsync renders obj on a worker and returns at once. When every worker
// is busy it blocks until one is free, so a reflector feeding objects faster
// than they render is slowed down instead of accumulating unrendered objects.
// This keeps the memory peak of a WatchList initial sync close to that of
// rendering inline, while spreading the rendering of a large resource, which
// would otherwise run on its reflector's goroutine alone, over all CPUs.
//
// The store's generate function is therefore called concurrently, and must be
// safe for concurrent use.
func (s *MetricsStore) renderAsync(uid types.UID, obj any, rv uint64, hasRV bool) *renderedObject {
	r := &renderedObject{
		uid:   uid,
		rv:    rv,
		hasRV: hasRV,
	}
	renderSlots <- struct{}{}
	r.wg.Go(func() {
		// Report a panic as the reflector goroutine the rendering moved
		// from would have.
		defer utilruntime.HandleCrash()
		defer func() { <-renderSlots }()
		r.blob = renderFamilies(s.generateMetricsFunc(obj))
	})
	return r
}

// renderedObject stands in for an object in the reflector's temporary store,
// and for a listed object in Replace, while its metrics are rendered.
type renderedObject struct {
	uid types.UID
	// blob is set once wg is done, or immediately when reused is true.
	blob   []byte
	wg     sync.WaitGroup
	rv     uint64
	hasRV  bool
	reused bool
}

// wait blocks until the object is rendered and returns its compact metric blob.
func (r *renderedObject) wait() []byte {
	r.wg.Wait()
	return r.blob
}

// Bookmark implements the Bookmark method of the store interface.
func (s *MetricsStore) Bookmark(resourceVersion string) {
	s.setLastResourceVersion(resourceVersion)
}

// LastStoreSyncResourceVersion implements the LastStoreSyncResourceVersion method of the store interface.
func (s *MetricsStore) LastStoreSyncResourceVersion() string {
	s.lastResourceVersionMu.RLock()
	defer s.lastResourceVersionMu.RUnlock()
	return *s.lastResourceVersion
}

func (s *MetricsStore) setLastResourceVersion(rv string) {
	s.lastResourceVersionMu.Lock()
	defer s.lastResourceVersionMu.Unlock()
	*s.lastResourceVersion = rv
}
