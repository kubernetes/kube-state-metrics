/*
Copyright 2022 The Kubernetes Authors All rights reserved.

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
	"reflect"
	"testing"

	"k8s.io/kube-state-metrics/v2/pkg/metric"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestCustomResourceListWatchLabelSelector(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "example.test", Version: "v1", Resource: "widgets"}
	for _, selector := range []string{"", "team=payments"} {
		t.Run(selector, func(t *testing.T) {
			client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WidgetList"})
			factory := customResourceMetrics{}
			lw := factory.ListWatch(client.Resource(gvr), "ns1", "metadata.name=sample", selector)
			if _, err := lw.List(metav1.ListOptions{}); err != nil { //nolint:staticcheck
				t.Fatal(err)
			}
			watcher, err := lw.Watch(metav1.ListOptions{}) //nolint:staticcheck
			if err != nil {
				t.Fatal(err)
			}
			defer watcher.Stop()
			for _, action := range client.Actions() {
				var labelSelector, fieldSelector string
				switch a := action.(type) {
				case clienttesting.ListAction:
					labelSelector = a.GetListRestrictions().Labels.String()
					fieldSelector = a.GetListRestrictions().Fields.String()
				case clienttesting.WatchAction:
					labelSelector = a.GetWatchRestrictions().Labels.String()
					fieldSelector = a.GetWatchRestrictions().Fields.String()
				default:
					t.Fatalf("unexpected action %T", action)
				}
				if labelSelector != selector || fieldSelector != "metadata.name=sample" || action.GetNamespace() != "ns1" {
					t.Errorf("%s: namespace=%q, field selector=%q, label selector=%q", action.GetVerb(), action.GetNamespace(), fieldSelector, labelSelector)
				}
			}
		})
	}
}

func TestNewCustomResourceMetrics(t *testing.T) {

	tests := []struct {
		r          Resource
		wantErr    bool
		wantResult *customResourceMetrics
		name       string
	}{
		{
			// https://github.com/kubernetes/kube-state-metrics/issues/1886
			name: "cr metric with dynamic metric type",
			r: Resource{
				GroupVersionKind: GroupVersionKind{
					Group:   "apps",
					Version: "v1",
					Kind:    "Deployment",
				},
				Labels: Labels{
					LabelsFromPath: map[string][]string{
						"name": {"metadata", "name"},
					},
					CommonLabels: map[string]string{
						"hello": "world",
					},
				},
				Metrics: []Generator{
					{
						Name: "test_metrics",
						Help: "metrics for testing",
						Each: Metric{
							Type: metric.Info,
							Info: &MetricInfo{
								Path: []string{
									"metadata",
									"annotations",
								},
								LabelFromKey: "test",
							},
						},
					},
				},
			},
			wantErr: false,
			wantResult: &customResourceMetrics{
				MetricNamePrefix: "kube_customresource",
				GroupVersionKind: schema.GroupVersionKind{
					Group:   "apps",
					Version: "v1",
					Kind:    "Deployment",
				},
				ResourceName: "deployments",
				Families: []compiledFamily{
					{
						Name: "kube_customresource_test_metrics",
						Help: "metrics for testing",
						Each: &compiledInfo{},
						Labels: map[string]string{
							"customresource_group":   "apps",
							"customresource_kind":    "Deployment",
							"customresource_version": "v1",
							"hello":                  "world",
						},
						LabelFromPath: map[string]valuePath{
							"name": mustCompilePath(t, "metadata", "name"),
						},
					},
				},
			},
		},
		{
			name: "cr metric with custom prefix",
			r: Resource{
				GroupVersionKind: GroupVersionKind{
					Group:   "apps",
					Version: "v1",
					Kind:    "Deployment",
				},
				Labels: Labels{
					LabelsFromPath: map[string][]string{
						"name": {"metadata", "name"},
					},
					CommonLabels: map[string]string{
						"hello": "world",
					},
				},
				Metrics: []Generator{
					{
						Name: "test_metrics",
						Help: "metrics for testing",
						Each: Metric{
							Type: metric.Info,
							Info: &MetricInfo{
								Path: []string{
									"metadata",
									"annotations",
								},
								LabelFromKey: "test",
							},
						},
					},
				},
				MetricNamePrefix: new("apps_deployment"),
			},
			wantErr: false,
			wantResult: &customResourceMetrics{
				MetricNamePrefix: "apps_deployment",
				GroupVersionKind: schema.GroupVersionKind{
					Group:   "apps",
					Version: "v1",
					Kind:    "Deployment",
				},
				ResourceName: "deployments",
				Families: []compiledFamily{
					{
						Name: "apps_deployment_test_metrics",
						Help: "metrics for testing",
						Each: &compiledInfo{},
						Labels: map[string]string{
							"customresource_group":   "apps",
							"customresource_kind":    "Deployment",
							"customresource_version": "v1",
							"hello":                  "world",
						},
						LabelFromPath: map[string]valuePath{
							"name": mustCompilePath(t, "metadata", "name"),
						},
					},
				},
			},
		},
		{
			name: "cr metric with custom prefix - expect error",
			r: Resource{
				GroupVersionKind: GroupVersionKind{
					Group:   "apps",
					Version: "v1",
					Kind:    "Deployment",
				},
				Labels: Labels{
					LabelsFromPath: map[string][]string{
						"name": {"metadata", "name"},
					},
					CommonLabels: map[string]string{
						"hello": "world",
					},
				},
				Metrics: []Generator{
					{
						Name: "test_metrics",
						Help: "metrics for testing",
						Each: Metric{
							Type: metric.Info,
							Info: &MetricInfo{
								Path: []string{
									"metadata",
									"annotations",
								},
								LabelFromKey: "test",
							},
						},
					},
				},
				MetricNamePrefix: new("apps_deployment"),
			},
			wantErr: true,
			wantResult: &customResourceMetrics{
				GroupVersionKind: schema.GroupVersionKind{
					Group:   "apps",
					Version: "v1",
					Kind:    "Deployment",
				},
				ResourceName: "deployments",
				Families: []compiledFamily{
					{
						Name: "apps_deployment_test_metrics",
						Help: "metrics for testing",
						Each: &compiledInfo{},
						Labels: map[string]string{
							"customresource_group":   "apps",
							"customresource_kind":    "Deployment",
							"customresource_version": "v1",
							"hello":                  "world",
						},
						LabelFromPath: map[string]valuePath{
							"name": mustCompilePath(t, "metadata", "name"),
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := NewCustomResourceMetrics(tt.r)
			if err != nil {
				t.Error(err.Error())
			}

			// convert to JSON for easier nil comparison
			ttWantJSON, _ := json.Marshal(tt.wantResult)
			customResourceMetricJSON, _ := json.Marshal(v.(*customResourceMetrics))

			if !tt.wantErr && !reflect.DeepEqual(ttWantJSON, customResourceMetricJSON) {
				t.Errorf("NewCustomResourceMetrics: error expected %v", tt.wantErr)
				t.Errorf("NewCustomResourceMetrics:\n %#v\n is not deep equal\n %#v", v, tt.wantResult)
			}

			if tt.wantErr && reflect.DeepEqual(ttWantJSON, customResourceMetricJSON) {
				t.Errorf("NewCustomResourceMetrics: error expected %v", tt.wantErr)
				t.Errorf("NewCustomResourceMetrics:\n %#v\n is not deep equal\n %#v", v, tt.wantResult)
			}
		})
	}
}
