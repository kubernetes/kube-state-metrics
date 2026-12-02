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
	"math"
	"strings"
	"testing"
)

func TestFamilyString(t *testing.T) {
	m := Metric{
		LabelKeys:   []string{"namespace"},
		LabelValues: []string{"default"},
		Value:       1,
	}

	f := Family{
		Name:    "kube_pod_info",
		Metrics: []*Metric{&m},
	}

	expected := "kube_pod_info{namespace=\"default\"} 1"
	got := strings.TrimSpace(string(f.ByteSlice()))

	if got != expected {
		t.Fatalf("expected %v but got %v", expected, got)
	}
}

func TestMetricAppendBytesAndPrefixTailParity(t *testing.T) {
	cases := []struct {
		name   string
		metric Metric
		want   string
	}{
		{
			name:   "no labels",
			metric: Metric{Value: 1},
			want:   " 1\n",
		},
		{
			name:   "zero and negative zero",
			metric: Metric{Value: math.Copysign(0, -1)},
			want:   " 0\n",
		},
		{
			name:   "negative one",
			metric: Metric{LabelKeys: []string{"k"}, LabelValues: []string{"v"}, Value: -1},
			want:   "{k=\"v\"} -1\n",
		},
		{
			name:   "special floats NaN",
			metric: Metric{LabelKeys: []string{"a", "b"}, LabelValues: []string{"1", "2"}, Value: math.NaN()},
			want:   "{a=\"1\",b=\"2\"} NaN\n",
		},
		{
			name:   "special floats +Inf",
			metric: Metric{LabelKeys: []string{"a"}, LabelValues: []string{"1"}, Value: math.Inf(1)},
			want:   "{a=\"1\"} +Inf\n",
		},
		{
			name:   "special floats -Inf",
			metric: Metric{LabelKeys: []string{"a"}, LabelValues: []string{"1"}, Value: math.Inf(-1)},
			want:   "{a=\"1\"} -Inf\n",
		},
		{
			name: "escaped characters in prefix and tail",
			metric: Metric{
				LabelKeys:   []string{"namespace", "pod", "msg"},
				LabelValues: []string{`ns\"1`, "line1\nline2", `path\\to\"file` + "\nend"},
				Value:       35.7,
			},
			want: `{namespace="ns\\\"1",pod="line1\nline2",msg="path\\\\to\\\"file\nend"} 35.7` + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tc.metric.Write(&buf)
			if got := buf.String(); got != tc.want {
				t.Fatalf("Write() = %q, want %q", got, tc.want)
			}
			if got := string(tc.metric.AppendBytes(nil)); got != tc.want {
				t.Fatalf("AppendBytes() = %q, want %q", got, tc.want)
			}
			for prefixCount := 0; prefixCount <= len(tc.metric.LabelKeys); prefixCount++ {
				var assembled []byte
				if prefixCount > 0 {
					assembled = append(assembled, '{')
					assembled = AppendPrefixLabels(assembled, tc.metric.LabelKeys[:prefixCount], tc.metric.LabelValues[:prefixCount])
				}
				assembled = tc.metric.AppendTailFrom(assembled, prefixCount)
				if got := string(assembled); got != tc.want {
					t.Fatalf("prefixCount=%d assembled = %q, want %q", prefixCount, got, tc.want)
				}
			}
		})
	}
}

func TestMetricAppendPanicsOnInvalidInput(t *testing.T) {
	mismatched := Metric{LabelKeys: []string{"a", "b"}, LabelValues: []string{"1"}}
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic, got none", name)
			}
		}()
		fn()
	}

	assertPanics("AppendBytes mismatched", func() { _ = mismatched.AppendBytes(nil) })
	assertPanics("AppendPrefixLabels mismatched", func() { _ = AppendPrefixLabels(nil, mismatched.LabelKeys, mismatched.LabelValues) })
	assertPanics("AppendTailFrom mismatched", func() { _ = mismatched.AppendTailFrom(nil, 1) })

	valid := Metric{LabelKeys: []string{"a"}, LabelValues: []string{"1"}, Value: 1}
	assertPanics("AppendTailFrom negative prefixCount", func() { _ = valid.AppendTailFrom(nil, -1) })
	assertPanics("AppendTailFrom oversized prefixCount", func() { _ = valid.AppendTailFrom(nil, 2) })
}

func BenchmarkMetricWrite(b *testing.B) {
	tests := []struct {
		testName       string
		metric         Metric
		expectedLength int
	}{
		{
			testName: "value-1",
			metric: Metric{
				LabelKeys:   []string{"container", "container_id", "image", "image_id", "namespace", "pod"},
				LabelValues: []string{"container2", "docker://cd456", "k8s.gcr.io/hyperkube2", "docker://sha256:bbb", "ns2", "pod2"},
				Value:       float64(1),
			},
			expectedLength: 145,
		},
		{
			testName: "value-35.7",
			metric: Metric{
				LabelKeys:   []string{"container", "container_id", "image", "image_id", "namespace", "pod"},
				LabelValues: []string{"container2", "docker://cd456", "k8s.gcr.io/hyperkube2", "docker://sha256:bbb", "ns2", "pod2"},
				Value:       35.7,
			},
			expectedLength: 148,
		},
	}

	for _, test := range tests {
		b.Run(test.testName, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				builder := bytes.Buffer{}

				test.metric.Write(&builder)

				s := builder.Bytes()

				// Ensuring that the string is actually build, not optimized
				// away by compilation.
				got := len(s)
				if test.expectedLength != got {
					b.Fatalf("expected string of length %v but got %v", test.expectedLength, got)
				}
			}
		})
	}
}
