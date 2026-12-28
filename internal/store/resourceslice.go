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

package store

import (
	"context"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	basemetrics "k8s.io/component-base/metrics"
	"k8s.io/utils/ptr"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

var (
	descResourceSliceLabelsDefaultLabels = []string{"resourceslice"}
	descResourceSliceAnnotationsName     = "kube_resourceslice_annotations"
	descResourceSliceAnnotationsHelp     = "Kubernetes annotations converted to Prometheus labels."
	descResourceSliceLabelsName          = "kube_resourceslice_labels" //nolint:gosec
	descResourceSliceLabelsHelp          = "Kubernetes labels converted to Prometheus labels."
)

func resourceSliceMetricFamilies(allowAnnotationsList, allowLabelsList []string) []generator.FamilyGenerator {
	return []generator.FamilyGenerator{
		*generator.NewFamilyGeneratorWithStability(
			"kube_resourceslice_created",
			"Unix creation timestamp",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				ms := []*metric.Metric{}

				if !rs.CreationTimestamp.IsZero() {
					ms = append(ms, &metric.Metric{
						Value: float64(rs.CreationTimestamp.Unix()),
					})
				}

				return &metric.Family{
					Metrics: ms,
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_resourceslice_info",
			"Information about resource slice.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   []string{"driver", "pool", "node", "node_selection"},
							LabelValues: []string{rs.Spec.Driver, rs.Spec.Pool.Name, resourceSliceNodeName(rs), resourceSliceNodeSelection(rs)},
							Value:       1,
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_resourceslice_devices",
			"The total count of devices published by this resource slice.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   []string{"driver", "pool", "node"},
							LabelValues: []string{rs.Spec.Driver, rs.Spec.Pool.Name, resourceSliceNodeName(rs)},
							Value:       float64(len(rs.Spec.Devices)),
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_resourceslice_device_taint",
			"The taint of a device published by this resource slice. `node` is the device's node when it sets one, otherwise the slice's.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				ms := []*metric.Metric{}
				sliceNode := resourceSliceNodeName(rs)
				for _, d := range rs.Spec.Devices {
					node := ptr.Deref(d.NodeName, sliceNode)
					for _, taint := range d.Taints {
						ms = append(ms, &metric.Metric{
							LabelKeys:   []string{"driver", "pool", "node", "device", "key", "value", "effect"},
							LabelValues: []string{rs.Spec.Driver, rs.Spec.Pool.Name, node, d.Name, taint.Key, taint.Value, string(taint.Effect)},
							Value:       1,
						})
					}
				}
				return &metric.Family{
					Metrics: ms,
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_resourceslice_pool_generation",
			"The generation of the pool this resource slice belongs to. Slices with a lower generation than the highest one in their pool are outdated.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   []string{"driver", "pool"},
							LabelValues: []string{rs.Spec.Driver, rs.Spec.Pool.Name},
							Value:       float64(rs.Spec.Pool.Generation),
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_resourceslice_pool_resource_slices",
			"The total number of resource slices in the pool at this generation.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   []string{"driver", "pool"},
							LabelValues: []string{rs.Spec.Driver, rs.Spec.Pool.Name},
							Value:       float64(rs.Spec.Pool.ResourceSliceCount),
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			descResourceSliceAnnotationsName,
			descResourceSliceAnnotationsHelp,
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				if len(allowAnnotationsList) == 0 {
					return &metric.Family{}
				}
				keys, values := createPrometheusLabelKeysValues("annotation", rs.Annotations, allowAnnotationsList)
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   keys,
							LabelValues: values,
							Value:       1,
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			descResourceSliceLabelsName,
			descResourceSliceLabelsHelp,
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapResourceSliceFunc(func(rs *resourcev1.ResourceSlice) *metric.Family {
				if len(allowLabelsList) == 0 {
					return &metric.Family{}
				}
				keys, values := createPrometheusLabelKeysValues("label", rs.Labels, allowLabelsList)
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   keys,
							LabelValues: values,
							Value:       1,
						},
					},
				}
			}),
		),
	}
}

func wrapResourceSliceFunc(f func(*resourcev1.ResourceSlice) *metric.Family) func(any) *metric.Family {
	return func(obj any) *metric.Family {
		rs := obj.(*resourcev1.ResourceSlice)

		metricFamily := f(rs)

		metricFamily.SetDefaultLabels(descResourceSliceLabelsDefaultLabels, rs.Name)

		return metricFamily
	}
}

// resourceSliceNodeName returns the node the slice is local to, if any.
func resourceSliceNodeName(rs *resourcev1.ResourceSlice) string {
	return ptr.Deref(rs.Spec.NodeName, "")
}

// resourceSliceNodeSelection reports which of the mutually exclusive node
// selection fields is set on the slice.
func resourceSliceNodeSelection(rs *resourcev1.ResourceSlice) string {
	switch {
	case resourceSliceNodeName(rs) != "":
		return "node_name"
	case rs.Spec.NodeSelector != nil:
		return "node_selector"
	case ptr.Deref(rs.Spec.AllNodes, false):
		return "all_nodes"
	case ptr.Deref(rs.Spec.PerDeviceNodeSelection, false):
		return "per_device"
	default:
		return ""
	}
}

func createResourceSliceListWatch(kubeClient clientset.Interface, _ string, _ string) cache.ListerWatcher {
	return &cache.ListWatch{
		ListFunc: func(opts metav1.ListOptions) (runtime.Object, error) {
			return kubeClient.ResourceV1().ResourceSlices().List(context.TODO(), opts)
		},
		WatchFunc: func(opts metav1.ListOptions) (watch.Interface, error) {
			return kubeClient.ResourceV1().ResourceSlices().Watch(context.TODO(), opts)
		},
	}
}
