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
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/prometheus/common/expfmt"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
)

const (
	helpPrefix = "# HELP "
	typePrefix = "# TYPE "

	writeBatchCap  = 64 * 1024
	maxWriteBufCap = 256 * 1024
	maxSnapshotCap = 256 * 1024
)

type objCursor struct {
	blob        []byte
	pos         int
	prefixStart int
	prefixEnd   int
}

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

	// snapshotPool recycles the per-scrape cursor slice WriteAll collects each
	// store's rendered objects into, so a large store does not allocate a
	// fresh slice of that size on every scrape.
	snapshotPool = sync.Pool{
		New: func() any {
			s := make([]objCursor, 0, 1024)
			return &s
		},
	}

	// writeBufPool recycles the 64 KiB expansion scratch buffer used by WriteAll
	// to reconstruct prefix-factored metric lines and batch downstream writes.
	writeBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, writeBatchCap+4096)
			return &b
		},
	}
)

// MetricsWriterList represent a list of MetricsWriter
type MetricsWriterList []*MetricsWriter

// MetricsWriter is a struct that holds multiple MetricsStore(s) and
// implements the MetricsWriter interface.
// It should be used with stores which have the same metric headers.
//
// MetricsWriter writes out metrics from the underlying stores so that
// metrics with the same name coming from different stores end up grouped together.
// It also ensures that the metric headers are only written out once.
type MetricsWriter struct {
	stores       []*MetricsStore
	ResourceName string
}

// NewMetricsWriter creates a new MetricsWriter.
func NewMetricsWriter(resourceName string, stores ...*MetricsStore) *MetricsWriter {
	return &MetricsWriter{
		stores:       stores,
		ResourceName: resourceName,
	}
}

//go:noinline
func decodeUvarintSlow(b []byte, pos int) (int, int) {
	v, n := binary.Uvarint(b[pos:])
	return int(v), n //nolint:gosec // G115: values were encoded from valid in-memory lengths and indices.
}

func decodeUvarintLen(b []byte, pos int) (int, int) {
	if v := b[pos]; v < 0x80 {
		return int(v), 1
	}
	return decodeUvarintSlow(b, pos)
}

// flushExactBatches writes full writeBatchCap chunks so downstream 64 KiB
// bufio.Writer / ctxWriter pipelines pass each chunk straight through in a
// single write without splitting oversized buffers into a full chunk plus a
// tiny tail.
func flushExactBatches(w io.Writer, out []byte) ([]byte, error) {
	for len(out) >= writeBatchCap {
		if _, err := w.Write(out[:writeBatchCap]); err != nil {
			return out[:0], err
		}
		rem := copy(out, out[writeBatchCap:])
		out = out[:rem]
	}
	return out, nil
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
	// flat cursor slice is far cheaper to re-scan than a sharded map. It also
	// keeps a scrape self-consistent. The rendered byte blobs are immutable.
	total := 0
	for _, s := range m.stores {
		total += s.metrics.Len()
	}

	snapshot := snapshotPool.Get().(*[]objCursor)
	objects := (*snapshot)[:0]
	if cap(objects) < total {
		objects = make([]objCursor, 0, total)
	}
	defer func() {
		// Drop the references so pooled slices do not keep deleted objects'
		// rendered blobs alive.
		clear(objects)
		if cap(objects) <= maxSnapshotCap {
			*snapshot = objects[:0]
			snapshotPool.Put(snapshot)
		}
	}()
	for _, s := range m.stores {
		objects = s.metrics.appendCursors(objects)
	}

	// Headers describe the families written below, so nothing is written
	// when no store holds an object. There is one store per namespace, so
	// the first can be empty while a later one holds objects.
	if len(objects) == 0 {
		return nil
	}

	wbp := writeBufPool.Get().(*[]byte)
	out := (*wbp)[:0]
	defer func() {
		if cap(out) <= maxWriteBufCap {
			*wbp = out[:0]
			writeBufPool.Put(wbp)
		}
	}()

	for i, help := range m.stores[0].headers {
		// SanitizeHeaders blanks duplicate headers to preserve header/family
		// index alignment. An empty header means suppress the header text but
		// still emit the metric family bytes at this index.
		if help != "" {
			out = append(out, help...)
			if help[len(help)-1] != '\n' {
				out = append(out, '\n')
			}
			if len(out) >= writeBatchCap {
				var err error
				out, err = flushExactBatches(w, out)
				if err != nil {
					return fmt.Errorf("failed to write help text: %w", err)
				}
			}
		}

		for idx := range objects {
			c := &objects[idx]
			blob := c.blob
			pos := c.pos
			if pos >= len(blob) {
				continue
			}
			famIdx, n := decodeUvarintLen(blob, pos)
			if famIdx != i {
				continue
			}
			pos += n

			if c.prefixStart == c.prefixEnd {
				rawLen, n2 := decodeUvarintLen(blob, pos)
				pos += n2
				end := pos + rawLen
				out = append(out, blob[pos:end]...)
				c.pos = end
			} else {
				nameLen, n2 := decodeUvarintLen(blob, pos)
				pos += n2
				nameEnd := pos + nameLen
				metricName := blob[pos:nameEnd]
				pos = nameEnd

				numMetrics, n3 := decodeUvarintLen(blob, pos)
				pos += n3

				prefix := blob[c.prefixStart:c.prefixEnd]
				fixedLen := len(metricName) + 1 + len(prefix)
				for range numMetrics {
					tailLen, n4 := decodeUvarintLen(blob, pos)
					pos += n4
					tailEnd := pos + tailLen
					need := fixedLen + tailLen
					cur := len(out)
					if cap(out)-cur >= need {
						out = out[:cur+need]
						cur += copy(out[cur:], metricName)
						out[cur] = '{'
						cur++
						cur += copy(out[cur:], prefix)
						copy(out[cur:], blob[pos:tailEnd])
					} else {
						out = append(out, metricName...)
						out = append(out, '{')
						out = append(out, prefix...)
						out = append(out, blob[pos:tailEnd]...)
					}
					pos = tailEnd
				}
				c.pos = pos
			}

			if len(out) >= writeBatchCap {
				var err error
				out, err = flushExactBatches(w, out)
				if err != nil {
					return fmt.Errorf("failed to write metrics family: %w", err)
				}
			}
		}
	}

	if len(out) > 0 {
		if _, err := w.Write(out); err != nil {
			return fmt.Errorf("failed to write metrics family: %w", err)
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
		for i, store := range writer.stores {
			clonedStore := &MetricsStore{
				metrics:               store.metrics,
				lastResourceVersion:   store.lastResourceVersion,
				lastResourceVersionMu: store.lastResourceVersionMu,
			}
			if i == 0 {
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
			metricNames := writer.stores[0].metricNames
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
