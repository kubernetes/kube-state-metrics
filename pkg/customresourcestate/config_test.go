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
	_ "embed"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/klog/v2"
	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

//go:embed example_config.yaml
var testData string

func Test_Metrics_deserialization(t *testing.T) {
	var m Metrics
	assert.NoError(t, yaml.NewDecoder(strings.NewReader(testData)).Decode(&m))
	configOverrides(&m)
	assert.Equal(t, "active_count", m.Spec.Resources[0].Metrics[0].Name)

	t.Run("can create resource factory", func(t *testing.T) {
		rf, err := NewCustomResourceMetrics(m.Spec.Resources[0])
		assert.NoError(t, err)

		t.Run("labels are merged", func(t *testing.T) {
			assert.Equal(t, map[string]string{
				"name": mustCompilePath(t, "metadata", "name").String(),
			}, toPaths(rf.(*customResourceMetrics).Families[1].LabelFromPath))
		})

		t.Run("errorLogV", func(t *testing.T) {
			assert.Equal(t, klog.Level(5), rf.(*customResourceMetrics).Families[1].ErrorLogV)
		})

		t.Run("resource name", func(t *testing.T) {
			assert.Equal(t, rf.(*customResourceMetrics).ResourceName, "foos")
		})
	})
}

func toPaths(m map[string]valuePath) map[string]string {
	out := make(map[string]string)
	for k, v := range m {
		out[k] = v.String()
	}
	return out
}

func TestPluralizeKind(t *testing.T) {
	cases := []struct {
		kind string
		want string
	}{
		// Standard Kubernetes and CRD kinds.
		{kind: "Foo", want: "foos"},
		{kind: "Pod", want: "pods"},
		{kind: "Deployment", want: "deployments"},
		{kind: "CronJob", want: "cronjobs"},
		{kind: "Service", want: "services"},
		{kind: "Secret", want: "secrets"},
		{kind: "ConfigMap", want: "configmaps"},
		{kind: "Event", want: "events"},
		{kind: "Node", want: "nodes"},
		{kind: "PersistentVolumeClaim", want: "persistentvolumeclaims"},
		{kind: "Quota", want: "quotas"},

		// -ss, -us, -alias, -ch, -sh, -x, -z, and uppercase -S acronyms.
		{kind: "Ingress", want: "ingresses"},
		{kind: "StorageClass", want: "storageclasses"},
		{kind: "Status", want: "statuses"},
		{kind: "ComponentStatus", want: "componentstatuses"},
		{kind: "Prometheus", want: "prometheuses"},
		{kind: "Alias", want: "aliases"},
		{kind: "DNSAlias", want: "dnsaliases"},
		{kind: "Batch", want: "batches"},
		{kind: "Mesh", want: "meshes"},
		{kind: "Box", want: "boxes"},
		{kind: "Prefix", want: "prefixes"},
		{kind: "Buzz", want: "buzzes"},
		{kind: "Topaz", want: "topazes"},
		{kind: "DNS", want: "dnses"},
		{kind: "TLS", want: "tlses"},

		// -sis -> -ses.
		{kind: "Analysis", want: "analyses"},
		{kind: "TrafficAnalysis", want: "trafficanalyses"},
		{kind: "Basis", want: "bases"},

		// Trailing y (consonant + y vs vowel + y vs single character).
		{kind: "NetworkPolicy", want: "networkpolicies"},
		{kind: "ServiceEntry", want: "serviceentries"},
		{kind: "Proxy", want: "proxies"},
		{kind: "Gateway", want: "gateways"},
		{kind: "Key", want: "keys"},
		{kind: "Y", want: "ys"},

		// Already-plural and uncountable kinds.
		{kind: "Endpoints", want: "endpoints"},
		{kind: "CustomEndpoints", want: "customendpoints"},
		{kind: "ENDPOINTS", want: "endpoints"},
		{kind: "Series", want: "series"},
		{kind: "TimeSeries", want: "timeseries"},
		{kind: "Species", want: "species"},
		{kind: "Chassis", want: "chassis"},
		{kind: "APIVersions", want: "apiversions"},
		{kind: "PodMetrics", want: "podmetrics"},

		// Handled irregulars and intentional regular fallback (use resourcePlural for Latin irregulars).
		{kind: "Person", want: "people"},
		{kind: "Child", want: "children"},
		{kind: "Index", want: "indexes"},
		{kind: "Matrix", want: "matrixes"},

		// Empty input.
		{kind: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			assert.Equal(t, tc.want, pluralizeKind(tc.kind))
		})
	}

	r := Resource{GroupVersionKind: GroupVersionKind{Kind: "NetworkPolicy"}}
	assert.Equal(t, "networkpolicies", r.GetResourceName())

	r.ResourcePlural = "custompolicies"
	assert.Equal(t, "custompolicies", r.GetResourceName())

	irregular := Resource{
		GroupVersionKind: GroupVersionKind{Kind: "Index"},
		ResourcePlural:   "indices",
	}
	assert.Equal(t, "indices", irregular.GetResourceName())
}

var benchResourceNameSink string

func BenchmarkGetResourceName(b *testing.B) {
	resources := []Resource{
		{GroupVersionKind: GroupVersionKind{Kind: "Pod"}},
		{GroupVersionKind: GroupVersionKind{Kind: "Deployment"}},
		{GroupVersionKind: GroupVersionKind{Kind: "Ingress"}},
		{GroupVersionKind: GroupVersionKind{Kind: "Status"}},
		{GroupVersionKind: GroupVersionKind{Kind: "NetworkPolicy"}},
		{GroupVersionKind: GroupVersionKind{Kind: "Gateway"}},
		{GroupVersionKind: GroupVersionKind{Kind: "Endpoints"}},
		{GroupVersionKind: GroupVersionKind{Kind: "StorageClass"}},
		{GroupVersionKind: GroupVersionKind{Kind: "Analysis"}},
		{GroupVersionKind: GroupVersionKind{Kind: "PersistentVolumeClaim"}},
	}
	b.ReportAllocs()
	for b.Loop() {
		for _, r := range resources {
			benchResourceNameSink = r.GetResourceName()
		}
	}
}
