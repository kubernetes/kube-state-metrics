/*
Copyright 2021 The Kubernetes Authors All rights reserved.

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
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/common/expfmt"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

const (
	helpPrefix = "# HELP "
	typePrefix = "# TYPE "
)

var (
	infoTypeString     = string(metric.Info)
	stateSetTypeString = string(metric.StateSet)
	gaugeTypeString    = string(metric.Gauge)
	// gaugeNewline is the pre-built suffix used when rewriting info/stateset TYPE lines.
	// Pre-computing it reduces rewriteTypeLine to a 2-string concat (concatstring2),
	// avoiding the overhead of a 3-string concat (concatstring3) on every rewrite.
	gaugeNewline = gaugeTypeString + "\n"

	seenPool = sync.Pool{
		New: func() any {
			return make(map[string]struct{})
		},
	}

	// snapshotPool recycles the per-scrape slice WriteAll collects each
	// store's rendered objects into, so a large store does not allocate a
	// fresh slice of that size on every scrape.
	snapshotPool = sync.Pool{
		New: func() any {
			s := make([][][]byte, 0, 1024)
			return &s
		},
	}
)

// MetricsWriterList represent a list of MetricsWriter
type MetricsWriterList []*MetricsWriter

// WithInitialSyncGates returns writers that omit stores until their first
// successful Replace. The stores remain live and join later scrapes as they sync.
// The second result reports whether the writers have any stores to wait for.
func (writers MetricsWriterList) WithInitialSyncGates() (MetricsWriterList, bool) {
	gated := make(MetricsWriterList, 0, len(writers))
	hasStores := false
	for _, writer := range writers {
		gatedWriter := *writer
		gatedWriter.gateInitialSync = true
		gated = append(gated, &gatedWriter)
		hasStores = hasStores || len(writer.stores) > 0
	}
	return gated, hasStores
}

// HasSyncedStores reports whether any store completed its initial LIST.
func (writers MetricsWriterList) HasSyncedStores() bool {
	for _, writer := range writers {
		for _, store := range writer.stores {
			if store.hasSynced() {
				return true
			}
		}
	}
	return false
}

// CanServe reports whether these writers can serve a scrape. Writers gated on
// startup need at least one store to finish its initial sync.
func (writers MetricsWriterList) CanServe() bool {
	for _, writer := range writers {
		if !writer.gateInitialSync {
			return true
		}
	}
	return len(writers) == 0 || writers.HasSyncedStores()
}

// MetricsWriter is a struct that holds multiple MetricsStore(s) and
// implements the MetricsWriter interface.
// It should be used with stores which have the same metric headers.
//
// MetricsWriter writes out metrics from the underlying stores so that
// metrics with the same name coming from different stores end up grouped together.
// It also ensures that the metric headers are only written out once.
type MetricsWriter struct {
	stores          []*MetricsStore
	gateInitialSync bool
	ResourceName    string
}

// NewMetricsWriter creates a new MetricsWriter.
func NewMetricsWriter(resourceName string, stores ...*MetricsStore) *MetricsWriter {
	return &MetricsWriter{
		stores:       stores,
		ResourceName: resourceName,
	}
}

func (s *MetricsStore) familyView(layout *MetricsStore, indexes []int) *MetricsStore {
	return &MetricsStore{
		metrics:            s.metrics,
		initialSyncDone:    s.initialSyncDone,
		headers:            layout.headers,
		families:           layout.families,
		metricNames:        layout.metricNames,
		headersTextPlain:   layout.headersTextPlain,
		headersOpenMetrics: layout.headersOpenMetrics,
		familyIndexes:      indexes,
	}
}

// WithoutMetadata returns a read-only view of an existing store. The
// rendered samples cannot be split into individual Kubernetes keys, so
// hide the affected families until the new generator has listed.
func (s *MetricsStore) WithoutMetadata(labels, annotations bool) *MetricsStore {
	var indexes []int
	for i, name := range s.metricNames {
		hide := labels && strings.HasSuffix(name, "_labels") || annotations && strings.HasSuffix(name, "_annotations")
		if !hide {
			continue
		}
		if indexes == nil {
			indexes = slices.Clone(s.familyIndexes)
			if indexes == nil {
				indexes = make([]int, len(s.headers))
				for j := range indexes {
					indexes[j] = j
				}
			}
		}
		indexes[i] = -1
	}
	if indexes == nil {
		return s
	}
	return s.familyView(s, indexes)
}

// WithoutMetadata applies metadata restrictions to a new scrape snapshot.
func (m *MetricsWriter) WithoutMetadata(labels, annotations bool) *MetricsWriter {
	view := *m
	view.stores = slices.Clone(m.stores)
	for i, store := range view.stores {
		view.stores[i] = store.WithoutMetadata(labels, annotations)
	}
	return &view
}

// RestrictFallback keeps only the permitted stores and families of a
// published snapshot. Returns nil if no safe data remains.
func (m *MetricsWriter) RestrictFallback(removed map[<-chan struct{}]bool, filter generator.FamilyGeneratorFilter) *MetricsWriter {
	if len(removed) > 0 {
		view := *m
		view.stores = slices.DeleteFunc(slices.Clone(m.stores), func(s *MetricsStore) bool {
			// A projected store shares its original initial sync channel.
			return removed[s.InitialSyncDone()]
		})
		m = &view
	}
	if len(m.stores) == 0 {
		return nil
	}
	if filter == nil {
		return m
	}
	// All stores in a writer share the same output layout. A custom store
	// without generator definitions cannot safely evaluate an arbitrary filter.
	families := m.stores[0].families
	allowed := generator.FilterFamilyGenerators(filter, families)
	if len(allowed) == 0 {
		return nil
	}
	if len(allowed) == len(families) {
		return m
	}
	layout := &MetricsStore{families: allowed, headers: generator.ExtractMetricFamilyHeaders(allowed)}
	layout.headersOpenMetrics, layout.headersTextPlain, layout.metricNames = precomputeHeaders(layout.headers)
	view := m.WithFamilyLayout(layout)
	if len(view.stores) == 0 {
		return nil
	}
	return view
}

// WithFamilyLayout aligns retained namespace stores with the current metric
// filter. Only identical headers can share samples. Build the mapping once
// at publication, leaving the backing watches and older scrapes untouched.
func (m *MetricsWriter) WithFamilyLayout(layout *MetricsStore) *MetricsWriter {
	var aligned []*MetricsStore
	for i, store := range m.stores {
		if store.SameFamilies(layout) {
			if aligned != nil {
				aligned = append(aligned, store)
			}
			continue
		}
		if aligned == nil {
			aligned = make([]*MetricsStore, i, len(m.stores))
			copy(aligned, m.stores[:i])
		}
		columns := make(map[string]int, len(store.headers))
		for j, header := range store.headers {
			column := j
			if store.familyIndexes != nil {
				column = store.familyIndexes[j]
			}
			columns[header] = column
		}
		indexes := make([]int, len(layout.headers))
		shared := false
		for j, header := range layout.headers {
			if column, ok := columns[header]; ok && column >= 0 {
				indexes[j] = column
				shared = true
			} else {
				indexes[j] = -1
			}
		}
		if shared {
			aligned = append(aligned, store.familyView(layout, indexes))
		}
	}
	if aligned == nil {
		return m
	}
	view := *m
	view.stores = aligned
	return &view
}

// WriteAll writes out metrics from the underlying stores to the given writer.
//
// WriteAll writes metrics so that the ones with the same name
// are grouped together when written out.
func (m MetricsWriter) WriteAll(w io.Writer) error {
	if len(m.stores) == 0 {
		return nil
	}

	// Snapshot every store once: the output is walked once per family, and a
	// flat slice is far cheaper to re-scan than a sync.Map. It also keeps a
	// scrape self-consistent. The rendered byte slices are immutable.
	snapshot := snapshotPool.Get().(*[][][]byte)
	objects := (*snapshot)[:0]
	defer func() {
		// Drop the references so pooled slices do not keep deleted objects'
		// rendered bytes alive.
		clear(objects)
		*snapshot = objects[:0]
		snapshotPool.Put(snapshot)
	}()
	// Group adjacent objects with the same layout. In the usual case all
	// stores share one range and no per-object mapping is needed.
	type group struct {
		start, end int
		indexes    []int
	}
	var groups []group
	first := 0
	for _, s := range m.stores {
		if m.gateInitialSync && !s.hasSynced() {
			continue
		}
		start := len(objects)
		s.metrics.Range(func(_ any, value any) bool {
			objects = append(objects, value.([][]byte))
			return true
		})
		if s.familyIndexes != nil && len(objects) > start {
			if start > first {
				groups = append(groups, group{first, start, nil})
			}
			groups = append(groups, group{start, len(objects), s.familyIndexes})
			first = len(objects)
		}
	}

	// Headers describe the families written below, so nothing is written
	// when no store holds an object. There is one store per namespace, so
	// the first can be empty while a later one holds objects.
	if len(objects) == 0 {
		return nil
	}

	for i, help := range m.stores[0].headers {
		// SanitizeHeaders blanks duplicate headers to preserve header/family
		// index alignment. An empty header means suppress the header text but
		// still emit the metric family bytes at this index.
		if help != "" {
			// Avoid allocating a new string if the header lacks a trailing newline:
			// check once and emit "\n" as a second write if needed.
			needsNewline := help[len(help)-1] != '\n'
			if _, err := io.WriteString(w, help); err != nil {
				return fmt.Errorf("failed to write help text: %w", err)
			}
			if needsNewline {
				if _, err := io.WriteString(w, "\n"); err != nil {
					return fmt.Errorf("failed to write help text: %w", err)
				}
			}
		}

		for _, g := range groups {
			column := i
			if g.indexes != nil {
				column = g.indexes[i]
			}
			if column >= 0 {
				if err := writeFamily(w, objects[g.start:g.end], column); err != nil {
					return err
				}
			}
		}
		if err := writeFamily(w, objects[first:], i); err != nil {
			return err
		}
	}
	return nil
}

func writeFamily(w io.Writer, objects [][][]byte, column int) error {
	for _, families := range objects {
		if family := families[column]; len(family) != 0 {
			if _, err := w.Write(family); err != nil {
				return fmt.Errorf("failed to write metrics family: %w", err)
			}
		}
	}
	return nil
}

// parseHeaderStatic parses and potentially rewrites a header string.
// It returns the extracted metricName (if any) and the normalized/rewritten header string.
func parseHeaderStatic(header string, isTextPlain bool) (metricName string, rewrittenHeader string) {
	rest := header
	// Parse HELP line.
	if len(rest) > len(helpPrefix) && rest[:len(helpPrefix)] == helpPrefix {
		rest = rest[len(helpPrefix):]
		if spaceIdx := strings.IndexByte(rest, ' '); spaceIdx > 0 {
			metricName = rest[:spaceIdx]
		}
		// Advance past the rest of the HELP line.
		nl := strings.IndexByte(rest, '\n')
		if nl == -1 {
			rewrittenHeader = header
			if len(rewrittenHeader) > 0 && rewrittenHeader[len(rewrittenHeader)-1] != '\n' {
				rewrittenHeader += "\n"
			}
			return metricName, rewrittenHeader
		}
		rest = rest[nl+1:]
	}

	needsModification := false
	typeLastSpace := -1
	// Parse TYPE line.
	if len(rest) > len(typePrefix) && rest[:len(typePrefix)] == typePrefix {
		rest = rest[len(typePrefix):]
		if spaceIdx := strings.IndexByte(rest, ' '); spaceIdx > 0 {
			// Record the position of the space before the type suffix within the
			// original header string so rewriteTypeLine can avoid recomputing it.
			typeLastSpace = len(header) - len(rest) + spaceIdx
			if isTextPlain {
				typeSuffix := rest[spaceIdx+1:]
				if l := len(typeSuffix); l > 0 && typeSuffix[l-1] == '\n' {
					typeSuffix = typeSuffix[:l-1]
				}
				needsModification = typeSuffix == infoTypeString || typeSuffix == stateSetTypeString
			}
		}
	}

	if !needsModification {
		rewrittenHeader = header
	} else {
		if rewritten := rewriteTypeLine(header, typeLastSpace); rewritten != "" {
			rewrittenHeader = rewritten
		} else {
			rewrittenHeader = header
		}
	}

	if len(rewrittenHeader) > 0 && rewrittenHeader[len(rewrittenHeader)-1] != '\n' {
		rewrittenHeader += "\n"
	}

	return metricName, rewrittenHeader
}

// rewriteTypeLine replaces an OpenMetrics-only type suffix (info/stateset) with "gauge"
// in the TYPE line of header and returns the updated header.
// lastSpace is the pre-computed byte offset of the space before the type suffix.
func rewriteTypeLine(header string, lastSpace int) string {
	if lastSpace < 0 {
		return ""
	}
	return header[:lastSpace+1] + gaugeNewline
}

// SanitizeHeaders sanitizes the headers of the given MetricsWriterList.
func SanitizeHeaders(contentType expfmt.Format, writers MetricsWriterList) MetricsWriterList {
	isTextPlain := contentType.FormatType() == expfmt.TypeTextPlain
	// A single map replaces the former seenHELP+seenTYPE pair: HELP and TYPE lines
	// always share the same metric name, so one lookup per header suffices.
	seen := seenPool.Get().(map[string]struct{})
	defer func() {
		clear(seen)
		seenPool.Put(seen)
	}()

	clonedWriters := make(MetricsWriterList, 0, len(writers))
	for _, writer := range writers {
		clonedStores := make([]*MetricsStore, 0, len(writer.stores))
		var metricNames []string
		for _, store := range writer.stores {
			if writer.gateInitialSync && !store.hasSynced() {
				continue
			}
			clonedStore := &MetricsStore{
				metrics:               store.metrics,
				familyIndexes:         store.familyIndexes,
				lastResourceVersion:   store.lastResourceVersion,
				lastResourceVersionMu: store.lastResourceVersionMu,
			}
			if len(clonedStores) == 0 {
				metricNames = store.metricNames
				clonedHeaders := make([]string, len(store.headers))
				if isTextPlain {
					copy(clonedHeaders, store.headersTextPlain)
				} else {
					copy(clonedHeaders, store.headersOpenMetrics)
				}
				clonedStore.headers = clonedHeaders
			}
			clonedStores = append(clonedStores, clonedStore)
		}

		// Deduplicate and rewrite headers on the cloned store in the same pass.
		if len(clonedStores) > 0 {
			headers := clonedStores[0].headers
			for i, mName := range metricNames {
				if headers[i] == "" {
					continue
				}
				if mName != "" {
					if _, isSeen := seen[mName]; isSeen {
						headers[i] = ""
						continue
					}
					seen[mName] = struct{}{}
				}
			}
		}

		clonedWriters = append(clonedWriters, &MetricsWriter{stores: clonedStores, ResourceName: writer.ResourceName})
	}

	return clonedWriters
}
