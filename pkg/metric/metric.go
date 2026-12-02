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

package metric

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
)

// Type represents the type of the metric. See https://github.com/prometheus/OpenMetrics/blob/v1.0.0/specification/OpenMetrics.md#metric-types.
type Type string

// Supported metric types.
var (

	// Gauge defines an OpenMetrics gauge.
	Gauge Type = "gauge"

	// Info defines an OpenMetrics info.
	Info Type = "info"

	// StateSet defines an OpenMetrics stateset.
	StateSet Type = "stateset"

	// Counter defines an OpenMetrics counter.
	Counter Type = "counter"
)

// Metric represents a single time series.
type Metric struct {
	// The name of a metric is injected by its family to reduce duplication.
	LabelKeys   []string
	LabelValues []string
	Value       float64
}

func (m *Metric) Write(s *bytes.Buffer) {
	var stack [256]byte
	s.Write(m.AppendBytes(stack[:0]))
}

// AppendBytes appends the full Prometheus/OpenMetrics text representation of m
// (labels, value, and trailing newline) directly to b without intermediate
// bytes.Buffer or sync.Pool allocations.
func (m *Metric) AppendBytes(b []byte) []byte {
	if len(m.LabelKeys) != len(m.LabelValues) {
		panic(fmt.Sprintf(
			"expected labelKeys %q to be of same length as labelValues %q",
			m.LabelKeys, m.LabelValues,
		))
	}

	if len(m.LabelKeys) > 0 {
		b = append(b, '{')
		b = AppendPrefixLabels(b, m.LabelKeys, m.LabelValues)
		b = append(b, '}')
	}
	b = append(b, ' ')
	b = appendFloat(b, m.Value)
	return append(b, '\n')
}

// AppendPrefixLabels appends comma-separated key="escaped_value" pairs for
// keys and values without enclosing braces.
func AppendPrefixLabels(b []byte, keys, values []string) []byte {
	if len(keys) != len(values) {
		panic(fmt.Sprintf(
			"expected labelKeys %q to be of same length as labelValues %q",
			keys, values,
		))
	}
	for i := range keys {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, keys[i]...)
		b = append(b, '=', '"')
		b = appendEscapedString(b, values[i])
		b = append(b, '"')
	}
	return b
}

// AppendTailFrom appends the suffix of m starting after prefixCount leading
// labels, including any remaining labels (with a leading comma when
// prefixCount > 0 or an opening brace when prefixCount == 0), closing brace
// (when len(m.LabelKeys) > 0), space, value, and newline.
func (m *Metric) AppendTailFrom(b []byte, prefixCount int) []byte {
	if len(m.LabelKeys) != len(m.LabelValues) {
		panic(fmt.Sprintf(
			"expected labelKeys %q to be of same length as labelValues %q",
			m.LabelKeys, m.LabelValues,
		))
	}
	if prefixCount < 0 || prefixCount > len(m.LabelKeys) {
		panic(fmt.Sprintf(
			"prefixCount %d out of range for %d labels",
			prefixCount, len(m.LabelKeys),
		))
	}

	switch {
	case len(m.LabelKeys) > prefixCount:
		for i := prefixCount; i < len(m.LabelKeys); i++ {
			if i == 0 {
				b = append(b, '{')
			} else {
				b = append(b, ',')
			}
			b = append(b, m.LabelKeys[i]...)
			b = append(b, '=', '"')
			b = appendEscapedString(b, m.LabelValues[i])
			b = append(b, '"')
		}
		b = append(b, '}', ' ')
	case prefixCount > 0:
		b = append(b, '}', ' ')
	default:
		b = append(b, ' ')
	}

	b = appendFloat(b, m.Value)
	return append(b, '\n')
}

// appendEscapedString replaces '\' by '\\', new line character by '\n', and '"'
// by '\"' while avoiding allocations when no characters require escaping.
// Taken from github.com/prometheus/common/expfmt/text_create.go.
func appendEscapedString(b []byte, v string) []byte {
	start := 0
	for i := 0; i < len(v); i++ {
		var esc string
		switch v[i] {
		case '\\':
			esc = `\\`
		case '\n':
			esc = `\n`
		case '"':
			esc = `\"`
		default:
			continue
		}
		b = append(b, v[start:i]...)
		b = append(b, esc...)
		start = i + 1
	}
	return append(b, v[start:]...)
}

// appendFloat is equivalent to fmt.Fprint with a float64 argument but hardcodes
// a few common cases for increased efficiency. For non-hardcoded cases, it uses
// strconv.AppendFloat directly into b to avoid allocations.
// Taken from github.com/prometheus/common/expfmt/text_create.go.
func appendFloat(b []byte, f float64) []byte {
	switch {
	case f == 1:
		return append(b, '1')
	case f == 0:
		return append(b, '0')
	case f == -1:
		return append(b, '-', '1')
	case math.IsNaN(f):
		return append(b, 'N', 'a', 'N')
	case math.IsInf(f, +1):
		return append(b, '+', 'I', 'n', 'f')
	case math.IsInf(f, -1):
		return append(b, '-', 'I', 'n', 'f')
	default:
		return strconv.AppendFloat(b, f, 'g', -1, 64)
	}
}
