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

package customresourcestate

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
)

var cr map[string]any

func init() {
	type Obj map[string]any
	type Array []any
	bytes, err := json.Marshal(Obj{
		"spec": Obj{
			"replicas": 1,
			"version":  "v0.0.0",
			"order": Array{
				Obj{
					"id":    1,
					"value": true,
				},
				Obj{
					"id":    3,
					"value": false,
				},
			},
		},
		"status": Obj{
			"active": Obj{
				"type-a": 1,
				"type-b": 3,
			},
			"phase":  "foo",
			"sparse": Array{nil, 2},
			"nullable": Obj{
				"value": nil,
			},
			"sub": Obj{
				"type-a": Obj{
					"active": 1,
					"ready":  2,
				},
				"type-b": Obj{
					"active": 3,
					"ready":  4,
				},
			},
			"uptime":            43.21,
			"quantity_milli":    "250m",
			"quantity_binarySI": "5Gi",
			"percentage":        "28%",
			"unparsable": Obj{
				"byKey": Obj{
					"a": Obj{"v": "notanumber", "n": 1},
					"b": Obj{"v": "alsonotanumber"},
				},
				"byList": Array{Obj{"v": "notanumber"}},
				"withSibling": Obj{
					"ready": 3,
					"sub":   Obj{"ready": "notanumber"},
				},
				"withoutKey": Obj{
					"name":   "foo",
					"labels": Obj{"ready": "notanumber"},
				},
				// Like a pod template's metadata: no field that is not an object.
				"onlyObjects": Obj{
					"labels":      Obj{"ready": "notanumber"},
					"annotations": Obj{},
				},
				"withNullKey": Obj{
					"ready": nil,
					"sub":   Obj{"ready": "notanumber"},
				},
			},
			"condition_values": Array{
				Obj{
					"name":  "a",
					"value": 45,
				},
				Obj{
					"name":  "b",
					"value": 66,
				},
			},
			"conditions": Array{
				Obj{
					"type":   "Ready",
					"status": "True",
				},
				Obj{
					"type":   "Provisioned",
					"status": "False",
				},
			},
		},
		"metadata": Obj{
			"name": "foo",
			"labels": Obj{
				"foo": "bar",
			},
			"annotations": Obj{
				"qux": "quxx",
				"bar": "baz",
			},
			"percentage":        "39%",
			"creationTimestamp": "2022-06-28T00:00:00Z",
		},
	})
	if err != nil {
		panic(err)
	}
	_ = json.Unmarshal(bytes, &cr)
}

func Test_addPathLabels(t *testing.T) {
	type args struct {
		obj    any
		labels map[string]valuePath
		want   map[string]string
	}
	tests := []struct {
		name string
		args args
	}{
		{name: "all", args: args{
			obj: cr,
			labels: map[string]valuePath{
				"bool":   mustCompilePath(t, "spec", "order", "-1", "value"),
				"number": mustCompilePath(t, "spec", "replicas"),
				"string": mustCompilePath(t, "metadata", "labels", "foo"),
			},
			want: map[string]string{
				"bool":   "false",
				"number": "1",
				"string": "bar",
			},
		}},
		{name: "*", args: args{
			obj: cr,
			labels: map[string]valuePath{
				"*1":             mustCompilePath(t, "metadata", "annotations"),
				"bar":            mustCompilePath(t, "metadata", "labels", "foo"),
				"label_object_*": mustCompilePath(t, "metadata", "annotations"),
			},
			want: map[string]string{
				"qux":              "quxx",
				"bar":              "bar",
				"label_object_qux": "quxx",
				"label_object_bar": "baz",
			},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := make(map[string]string)
			addPathLabels(tt.args.obj, tt.args.labels, nil, m)
			assert.Equal(t, tt.args.want, m)
		})
	}
}

// Keys copied with a "*" label come from the object, so they must not produce
// label names that break the scrape or spoof labels that are already set or
// protected.
func Test_addPathLabels_wildcardKeys(t *testing.T) {
	obj := map[string]any{
		"metadata": map[string]any{
			"labels": map[string]any{
				"":                     "empty",
				"1password.com/vault":  "a",
				"__name__":             "evil",
				"customresource_kind":  "Spoofed",
				"customresource.group": "spoofed.io",
				"team":                 "copied",
				"a.b":                  "first",
				"a_b":                  "second",
				"ok":                   "yes",
			},
		},
	}
	m := map[string]string{"team": "common"}
	protected := map[string]string{gvkGroupLabel: "", gvkVersionLabel: "", gvkKindLabel: ""}
	addPathLabels(obj, map[string]valuePath{
		"*": mustCompilePath(t, "metadata", "labels"),
	}, protected, m)
	assert.Equal(t, map[string]string{
		"team": "common",
		"a_b":  "second",
		"ok":   "yes",
	}, m)

	// A prefix makes names valid that would not be on their own.
	m = map[string]string{}
	addPathLabels(obj, map[string]valuePath{
		"p_*": mustCompilePath(t, "metadata", "labels"),
	}, protected, m)
	assert.Equal(t, map[string]string{
		"p_":                     "empty",
		"p_1password_com_vault":  "a",
		"p___name__":             "evil",
		"p_customresource_kind":  "Spoofed",
		"p_customresource_group": "spoofed.io",
		"p_team":                 "copied",
		"p_a_b":                  "second",
		"p_ok":                   "yes",
	}, m)

	// Of two "*" entries copying the same key, the later sorted one wins, and
	// an explicit label wins over both.
	obj["metadata"].(map[string]any)["annotations"] = map[string]any{"ok": "annotation", "a_b": "annotation"}
	m = map[string]string{}
	addPathLabels(obj, map[string]valuePath{
		"*":   mustCompilePath(t, "metadata", "labels"),
		"*2":  mustCompilePath(t, "metadata", "annotations"),
		"a_b": mustCompilePath(t, "metadata", "labels", "ok"),
	}, nil, m)
	assert.Equal(t, "annotation", m["ok"])
	assert.Equal(t, "yes", m["a_b"])
}

// An index past the end of a list does not resolve, so it must be skipped like
// any other unresolvable path rather than surfacing as a label value.
func Test_addPathLabels_indexOutOfRange(t *testing.T) {
	m := make(map[string]string)
	addPathLabels(cr, map[string]valuePath{
		"idx": mustCompilePath(t, "spec", "order", "5"),
	}, nil, m)
	assert.Equal(t, map[string]string{}, m)
}

// compileCommon returns a nil *compiledCommon alongside its error, so a metric
// whose path fails to compile must report the error rather than panic.
func Test_newCompiledMetric_compileError(t *testing.T) {
	// "[Ready]" is a list lookup with no "key=value", which compilePath rejects.
	// compileCommon compiles both path and labelsFromPath, so either can fail.
	badPath := MetricMeta{Path: []string{"status", "conditions", "[Ready]"}}
	badLabels := MetricMeta{LabelsFromPath: map[string][]string{
		"cond": {"status", "conditions", "[Ready]"},
	}}

	for _, tt := range []struct {
		name string
		m    Metric
	}{
		{name: "gauge path", m: Metric{Type: metric.Gauge, Gauge: &MetricGauge{MetricMeta: badPath}}},
		{name: "info path", m: Metric{Type: metric.Info, Info: &MetricInfo{MetricMeta: badPath}}},
		{name: "stateSet path", m: Metric{Type: metric.StateSet, StateSet: &MetricStateSet{MetricMeta: badPath}}},
		{name: "gauge labelsFromPath", m: Metric{Type: metric.Gauge, Gauge: &MetricGauge{MetricMeta: badLabels}}},
		{name: "info labelsFromPath", m: Metric{Type: metric.Info, Info: &MetricInfo{MetricMeta: badLabels}}},
		{name: "stateSet labelsFromPath", m: Metric{Type: metric.StateSet, StateSet: &MetricStateSet{MetricMeta: badLabels}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newCompiledMetric(tt.m, nil)
			assert.Nil(t, got)
			assert.ErrorContains(t, err, "invalid list lookup: [Ready]")
		})
	}
}

func Test_values(t *testing.T) {
	type tc struct {
		name       string
		each       compiledEach
		wantResult []eachValue
		wantErrors []error
	}

	tests := []tc{
		{name: "single", each: &compiledGauge{
			path: mustCompilePath(t, "spec", "replicas"),
		}, wantResult: []eachValue{newEachValue(t, 1)}},
		{name: "obj", each: &compiledGauge{
			path:         mustCompilePath(t, "status", "active"),
			labelFromKey: "type",
		}, wantResult: []eachValue{
			newEachValue(t, 1, "type", "type-a"),
			newEachValue(t, 3, "type", "type-b"),
		}},
		{name: "deep obj", each: &compiledGauge{
			path: mustCompilePath(t, "status", "sub"),
			labelFromPath: map[string]valuePath{
				"active": mustCompilePath(t, "active"),
			},
			labelFromKey: "type",
			ValueFrom:    mustCompilePath(t, "ready"),
		}, wantResult: []eachValue{
			newEachValue(t, 2, "type", "type-a", "active", "1"),
			newEachValue(t, 4, "type", "type-b", "active", "3"),
		}},
		{name: "path-relative valueFrom value", each: &compiledGauge{
			path: mustCompilePath(t, "metadata"),
			labelFromPath: map[string]valuePath{
				"name": mustCompilePath(t, "name"),
			},
			ValueFrom: mustCompilePath(t, "creationTimestamp"),
		}, wantResult: []eachValue{
			newEachValue(t, 1.6563744e+09, "name", "foo"),
		}},
		{name: "non-existent path", each: &compiledGauge{
			path: mustCompilePath(t, "foo"),
			labelFromPath: map[string]valuePath{
				"name": mustCompilePath(t, "name"),
			},
			ValueFrom: mustCompilePath(t, "creationTimestamp"),
		}, wantResult: nil, wantErrors: nil},
		{name: "non-numeric value", each: &compiledGauge{
			path: mustCompilePath(t, "metadata", "name"),
		}, wantResult: nil, wantErrors: []error{
			errors.New("[metadata,name]: []: strconv.ParseFloat: parsing \"foo\": invalid syntax"),
		}},
		{name: "nil element in array", each: &compiledGauge{
			path: mustCompilePath(t, "status", "sparse"),
		}, wantResult: []eachValue{
			newEachValue(t, 2),
		}, wantErrors: nil},
		{name: "non-existent path with nilIsZero", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "non-existent"),
			ValueFrom: mustCompilePath(t, "value"),
			NilIsZero: true,
		}, wantResult: []eachValue{
			newEachValue(t, 0),
		}, wantErrors: nil},
		{name: "nil value at valueFrom key in map", each: &compiledGauge{
			path:         mustCompilePath(t, "status", "nullable"),
			labelFromKey: "key",
			ValueFrom:    mustCompilePath(t, "value"),
		}, wantResult: nil, wantErrors: nil},
		{name: "nil value at valueFrom key in map with nilIsZero", each: &compiledGauge{
			path:         mustCompilePath(t, "status", "nullable"),
			labelFromKey: "key",
			ValueFrom:    mustCompilePath(t, "value"),
			NilIsZero:    true,
		}, wantResult: []eachValue{
			newEachValue(t, 0, "key", "value"),
		}, wantErrors: nil},
		{name: "exist path but valueFrom path is non-existent single", each: &compiledGauge{
			path:      mustCompilePath(t, "spec", "replicas"),
			ValueFrom: mustCompilePath(t, "non-existent"),
		}, wantResult: nil, wantErrors: nil,
		},
		{name: "exist path but valueFrom path non-existent array", each: &compiledGauge{
			path: mustCompilePath(t, "status", "condition_values"),
			labelFromPath: map[string]valuePath{
				"name": mustCompilePath(t, "name"),
			},
			ValueFrom: mustCompilePath(t, "non-existent"),
		}, wantResult: nil, wantErrors: nil,
		},
		{name: "array", each: &compiledGauge{
			path: mustCompilePath(t, "status", "condition_values"),
			labelFromPath: map[string]valuePath{
				"name": mustCompilePath(t, "name"),
			},
			ValueFrom: mustCompilePath(t, "value"),
		}, wantResult: []eachValue{
			newEachValue(t, 45, "name", "a"),
			newEachValue(t, 66, "name", "b"),
		}},
		{name: "timestamp", each: &compiledGauge{
			path: mustCompilePath(t, "metadata", "creationTimestamp"),
		}, wantResult: []eachValue{
			newEachValue(t, 1656374400),
		}},
		{name: "quantity_milli", each: &compiledGauge{
			path: mustCompilePath(t, "status", "quantity_milli"),
		}, wantResult: []eachValue{
			newEachValue(t, 0.25),
		}},
		{name: "quantity_binarySI", each: &compiledGauge{
			path: mustCompilePath(t, "status", "quantity_binarySI"),
		}, wantResult: []eachValue{
			newEachValue(t, 5.36870912e+09),
		}},
		{name: "percentage", each: &compiledGauge{
			path: mustCompilePath(t, "status", "percentage"),
		}, wantResult: []eachValue{
			newEachValue(t, 0.28),
		}},
		{name: "path-relative valueFrom percentage", each: &compiledGauge{
			path: mustCompilePath(t, "metadata"),
			labelFromPath: map[string]valuePath{
				"name": mustCompilePath(t, "name"),
			},
			ValueFrom: mustCompilePath(t, "percentage"),
		}, wantResult: []eachValue{
			newEachValue(t, 0.39, "name", "foo"),
		}},
		{name: "boolean_string", each: &compiledGauge{
			path:      mustCompilePath(t, "spec", "paused"),
			NilIsZero: true,
		}, wantResult: []eachValue{
			newEachValue(t, 0),
		}},
		{name: "info", each: &compiledInfo{
			labelFromPath: map[string]valuePath{
				"version": mustCompilePath(t, "spec", "version"),
			},
		}, wantResult: []eachValue{
			newEachValue(t, 1, "version", "v0.0.0"),
		}},
		{name: "info nil path", each: &compiledInfo{
			path: mustCompilePath(t, "does", "not", "exist"),
		}, wantResult: nil},
		{name: "info label from key", each: &compiledInfo{
			path:         mustCompilePath(t, "status", "active"),
			labelFromKey: "type",
		}, wantResult: []eachValue{
			newEachValue(t, 1, "type", "type-a"),
			newEachValue(t, 1, "type", "type-b"),
		}},
		{name: "info label from path", each: &compiledInfo{
			path: mustCompilePath(t, "status", "sub"),
			labelFromPath: map[string]valuePath{
				"active": mustCompilePath(t, "active"),
			},
		}, wantResult: []eachValue{
			newEachValue(t, 1, "active", "1"),
			newEachValue(t, 1, "active", "3"),
		}},
		{name: "stateset", each: &compiledStateSet{
			path:      mustCompilePath(t, "status", "phase"),
			LabelName: "phase",
			List:      []string{"foo", "bar"},
		}, wantResult: []eachValue{
			newEachValue(t, 0, "phase", "bar"),
			newEachValue(t, 1, "phase", "foo"),
		}},
		{name: "stateset nil path", each: &compiledStateSet{
			path:      mustCompilePath(t, "does", "not", "exist"),
			LabelName: "phase",
			List:      []string{"foo", "bar"},
		}, wantResult: nil, wantErrors: nil},
		{name: "stateset nil valueFrom", each: &compiledStateSet{
			path:      mustCompilePath(t, "status"),
			ValueFrom: mustCompilePath(t, "does", "not", "exist"),
			LabelName: "phase",
			List:      []string{"foo", "bar"},
		}, wantResult: nil, wantErrors: nil},
		{name: "stateset non-string value", each: &compiledStateSet{
			path:      mustCompilePath(t, "spec", "replicas"),
			LabelName: "phase",
			List:      []string{"1", "2"},
		}, wantResult: nil, wantErrors: []error{
			errors.New("[spec,replicas]: expected value for path to be string, got float64"),
		}},
		{name: "stateset non-string valueFrom", each: &compiledStateSet{
			path:      mustCompilePath(t, "status"),
			ValueFrom: mustCompilePath(t, "uptime"),
			LabelName: "phase",
			List:      []string{"foo", "bar"},
		}, wantResult: nil, wantErrors: []error{
			errors.New("[status,uptime]: expected value for path to be string, got float64"),
		}},
		{name: "status_conditions", each: &compiledGauge{
			path: mustCompilePath(t, "status", "conditions", "[type=Ready]", "status"),
		}, wantResult: []eachValue{
			newEachValue(t, 1),
		}},
		{name: "status_conditions_all", each: &compiledGauge{
			path: mustCompilePath(t, "status", "conditions"),
			labelFromPath: map[string]valuePath{
				"type": mustCompilePath(t, "type"),
			},
			ValueFrom: mustCompilePath(t, "status"),
		}, wantResult: []eachValue{
			newEachValue(t, 0, "type", "Provisioned"),
			newEachValue(t, 1, "type", "Ready"),
		}},
		{name: "= expression matching", each: &compiledInfo{
			labelFromPath: map[string]valuePath{
				"bar": mustCompilePath(t, "metadata", "annotations", "bar=baz"),
			},
		}, wantResult: []eachValue{
			newEachValue(t, 1, "bar", "baz"),
		}},
		{name: "unparsable valueFrom in array", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "unparsable", "byList"),
			ValueFrom: mustCompilePath(t, "v"),
		}, wantErrors: []error{
			errors.New(`[status,unparsable,byList]: [0]: [v]: strconv.ParseFloat: parsing "notanumber": invalid syntax`),
		}},
		// Reported as for an array, in a stable order.
		{name: "unparsable valueFrom in map", each: &compiledGauge{
			path:         mustCompilePath(t, "status", "unparsable", "byKey"),
			labelFromKey: "key",
			ValueFrom:    mustCompilePath(t, "v"),
		}, wantErrors: []error{
			errors.New(`[status,unparsable,byKey]: [a]: [v]: strconv.ParseFloat: parsing "notanumber": invalid syntax`),
			errors.New(`[status,unparsable,byKey]: [b]: [v]: strconv.ParseFloat: parsing "alsonotanumber": invalid syntax`),
		}},
		// Without valueFrom every field of the object is a candidate value, so
		// fields that are not numbers are skipped without an error.
		{name: "unparsable field of object without valueFrom", each: &compiledGauge{
			path:         mustCompilePath(t, "status", "unparsable", "byKey", "a"),
			labelFromKey: "key",
		}, wantResult: []eachValue{
			newEachValue(t, 1, "key", "n"),
		}},
		{name: "unparsable valueFrom naming the key of an object", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "unparsable", "byKey", "a"),
			ValueFrom: mustCompilePath(t, "v"),
		}, wantErrors: []error{
			errors.New(`[status,unparsable,byKey,a]: [v]: strconv.ParseFloat: parsing "notanumber": invalid syntax`),
		}},
		// When valueFrom names a key of the object, the value comes from that
		// key: a field next to it holding the same key, e.g. labels, which
		// anyone who can edit the object sets, is not reported.
		{name: "unparsable valueFrom in a field next to the key it names", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "unparsable", "withSibling"),
			ValueFrom: mustCompilePath(t, "ready"),
		}, wantResult: []eachValue{
			newEachValue(t, 3),
		}},
		// Nor is it when the object does not hold the key, e.g. a status field
		// that is not set yet.
		{name: "unparsable valueFrom in a field of an object without the key it names", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "unparsable", "withoutKey"),
			ValueFrom: mustCompilePath(t, "ready"),
		}},
		// labelFromKey does not make an object holding the key valueFrom
		// names a map of entries: its labels are not reported either.
		{name: "unparsable valueFrom in a field next to the key it names with labelFromKey", each: &compiledGauge{
			path:         mustCompilePath(t, "status", "unparsable", "withSibling"),
			labelFromKey: "key",
			ValueFrom:    mustCompilePath(t, "ready"),
		}, wantResult: []eachValue{
			newEachValue(t, 3, "key", "ready"),
		}},
		// Without labelFromKey the map is an object whatever its fields hold.
		{name: "unparsable valueFrom in a field of an object with only objects", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "unparsable", "onlyObjects"),
			ValueFrom: mustCompilePath(t, "ready"),
		}},
		{name: "unparsable valueFrom in a field of an object with the key it names null", each: &compiledGauge{
			path:      mustCompilePath(t, "status", "unparsable", "withNullKey"),
			ValueFrom: mustCompilePath(t, "ready"),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotResult, gotErrors := scrapeValuesFor(tt.each, cr)
			assert.Equal(t, tt.wantResult, gotResult)
			if tt.wantErrors == nil {
				assert.Nil(t, gotErrors)
			} else if assert.Len(t, gotErrors, len(tt.wantErrors)) {
				for i, wantErr := range tt.wantErrors {
					assert.EqualError(t, gotErrors[i], wantErr.Error())
				}
			}
		})
	}
}

func Test_compiledFamily_BaseLabels(t *testing.T) {
	tests := []struct {
		name   string
		fields compiledFamily
		want   map[string]string
	}{
		{name: "both", fields: compiledFamily{
			Labels: map[string]string{
				"hello": "world",
			},
			LabelFromPath: map[string]valuePath{
				"foo": mustCompilePath(t, "metadata", "annotations", "bar"),
			},
		}, want: map[string]string{
			"hello": "world",
			"foo":   "baz",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fields
			if got := f.BaseLabels(cr); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("BaseLabels() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_eachValue_DefaultLabels(t *testing.T) {
	tests := []struct {
		name     string
		Labels   map[string]string
		defaults map[string]string
		want     map[string]string
	}{
		{name: "all", Labels: map[string]string{
			"foo": "bar",
		}, defaults: map[string]string{
			"foo": "baz",
			"baz": "quxx",
		}, want: map[string]string{
			"foo": "bar",
			"baz": "quxx",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := eachValue{
				Labels: tt.Labels,
			}
			e.DefaultLabels(tt.defaults)
			assert.Equal(t, tt.want, e.Labels)
		})
	}
}

func Test_eachValue_ToMetric(t *testing.T) {
	assert.Equal(t, &metric.Metric{
		Value:       123,
		LabelKeys:   []string{"bar", "foo", "quxx"},
		LabelValues: []string{"baz", "bar", "qux"},
	}, eachValue{
		Labels: map[string]string{
			"foo":  "bar",
			"bar":  "baz",
			"quxx": "qux",
		},
		Value: 123,
	}.ToMetric())
}

func Test_fullName(t *testing.T) {
	type args struct {
		resource Resource
		f        Generator
	}
	count := Generator{
		Name: "count",
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "defaults",
			args: args{
				resource: r(nil),
				f:        count,
			},
			want: "kube_customresource_count",
		},
		{
			name: "no prefix",
			args: args{
				resource: r(new("")),
				f:        count,
			},
			want: "count",
		},
		{
			name: "custom",
			args: args{
				resource: r(new("bar_baz")),
				f:        count,
			},
			want: "bar_baz_count",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fullName(tt.args.resource, tt.args.f); got != tt.want {
				t.Errorf("fullName() = %v, want %v", got, tt.want)
			}
		})
	}
}

func r(metricNamePrefix *string) Resource {
	return Resource{MetricNamePrefix: metricNamePrefix, GroupVersionKind: gkv("apps", "v1", "Deployment")}
}

func gkv(group, version, kind string) GroupVersionKind {
	return GroupVersionKind{
		Group:   group,
		Version: version,
		Kind:    kind,
	}
}

func Test_valuePath_Get(t *testing.T) {

	type testCase struct {
		name string
		p    []string
		want any
	}
	tt := func(name string, want any, path ...string) testCase {
		return testCase{
			name: name,
			p:    path,
			want: want,
		}
	}
	tests := []testCase{
		tt("obj", float64(1), "spec", "replicas"),
		tt("array", float64(66), "status", "condition_values", "[name=b]", "value"),
		tt("array index", true, "spec", "order", "0", "value"),
		tt("string", "bar", "metadata", "labels", "foo"),
		tt("match number", false, "spec", "order", "[id=3]", "value"),
		tt("match bool", float64(3), "spec", "order", "[value=false]", "id"),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := mustCompilePath(t, tt.p...)
			assert.Equal(t, tt.want, p.Get(cr))
		})
	}
}

func newEachValue(t *testing.T, value float64, labels ...string) eachValue {
	t.Helper()
	if len(labels)%2 != 0 {
		t.Fatalf("labels must be even: %v", labels)
	}
	m := make(map[string]string)
	for i := 0; i+1 < len(labels); i += 2 {
		m[labels[i]] = labels[i+1]
	}
	return eachValue{
		Value:  value,
		Labels: m,
	}
}

func mustCompilePath(t *testing.T, path ...string) valuePath {
	t.Helper()
	out, err := compilePath(path)
	if err != nil {
		t.Fatalf("path %v: %v", path, err)
	}
	return out
}

// Wildcard resolution compiles one Resource copy per GVK off a shared
// CommonLabels map, so writing GVK labels into it would clobber every copy.
func Test_compile_doesNotShareCommonLabels(t *testing.T) {
	configured := map[string]string{"team": "myteam"}
	base := Resource{
		Labels: Labels{CommonLabels: configured},
		Metrics: []Generator{{
			Name: "foo",
			Each: Metric{Type: metric.Gauge, Gauge: &MetricGauge{MetricMeta: MetricMeta{Path: []string{"status"}}}},
		}},
	}

	v1 := base
	v1.GroupVersionKind = GroupVersionKind{Group: "myteam.io", Version: "v1", Kind: "Foo"}
	familiesV1, err := compile(v1)
	assert.NoError(t, err)

	v2 := base
	v2.GroupVersionKind = GroupVersionKind{Group: "myteam.io", Version: "v2", Kind: "Bar"}
	familiesV2, err := compile(v2)
	assert.NoError(t, err)

	assert.Equal(t, "v1", familiesV1[0].Labels[customResourceState+"_version"])
	assert.Equal(t, "Foo", familiesV1[0].Labels[customResourceState+"_kind"])
	assert.Equal(t, "v2", familiesV2[0].Labels[customResourceState+"_version"])
	assert.Equal(t, "Bar", familiesV2[0].Labels[customResourceState+"_kind"])

	assert.Equal(t, map[string]string{"team": "myteam"}, configured)
}

// commonLabels only fill in labels an each value has not set, so keys copied
// by an each-level "*" must not replace them, while an explicit each-level
// label still may.
func Test_generate_wildcardKeepsCommonLabels(t *testing.T) {
	obj := map[string]any{
		"metadata": map[string]any{
			"labels": map[string]any{"team": "copied", "env": "copied", "app": "foo"},
		},
	}
	families, err := compile(Resource{
		GroupVersionKind: GroupVersionKind{Group: "myteam.io", Version: "v1", Kind: "Foo"},
		Labels:           Labels{CommonLabels: map[string]string{"team": "common", "env": "common"}},
		Metrics: []Generator{{
			Name: "foo_info",
			Each: Metric{Type: metric.Info, Info: &MetricInfo{MetricMeta: MetricMeta{
				LabelsFromPath: map[string][]string{
					"*":   {"metadata", "labels"},
					"env": {"metadata", "labels", "env"},
				},
			}}},
		}},
	})
	assert.NoError(t, err)

	got := generate(&unstructured.Unstructured{Object: obj}, families[0], klog.V(0))
	assert.Len(t, got.Metrics, 1)
	labels := map[string]string{}
	for i, k := range got.Metrics[0].LabelKeys {
		labels[k] = got.Metrics[0].LabelValues[i]
	}
	assert.Equal(t, map[string]string{
		"team":          "common",
		"env":           "copied",
		"app":           "foo",
		gvkGroupLabel:   "myteam.io",
		gvkVersionLabel: "v1",
		gvkKindLabel:    "Foo",
	}, labels)
}
