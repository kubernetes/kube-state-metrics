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

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	basemetrics "k8s.io/component-base/metrics"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

var (
	descCSINodeAnnotationsName     = "kube_csinode_annotations"
	descCSINodeAnnotationsHelp     = "Kubernetes annotations converted to Prometheus labels."
	descCSINodeLabelsName          = "kube_csinode_labels"
	descCSINodeLabelsHelp          = "Kubernetes labels converted to Prometheus labels."
	descCSINodeLabelsDefaultLabels = []string{"node"}
)

func csiNodeMetricFamilies(allowAnnotationsList, allowLabelsList []string) []generator.FamilyGenerator {
	return []generator.FamilyGenerator{
		*generator.NewFamilyGeneratorWithStability(
			descCSINodeAnnotationsName,
			descCSINodeAnnotationsHelp,
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapCSINodeFunc(func(n *storagev1.CSINode) *metric.Family {
				if len(allowAnnotationsList) == 0 {
					return &metric.Family{}
				}
				annotationKeys, annotationValues := createPrometheusLabelKeysValues("annotation", n.Annotations, allowAnnotationsList)
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   annotationKeys,
							LabelValues: annotationValues,
							Value:       1,
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			descCSINodeLabelsName,
			descCSINodeLabelsHelp,
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapCSINodeFunc(func(n *storagev1.CSINode) *metric.Family {
				if len(allowLabelsList) == 0 {
					return &metric.Family{}
				}
				labelKeys, labelValues := createPrometheusLabelKeysValues("label", n.Labels, allowLabelsList)
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							LabelKeys:   labelKeys,
							LabelValues: labelValues,
							Value:       1,
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_csinode_created",
			"Unix creation timestamp",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapCSINodeFunc(func(n *storagev1.CSINode) *metric.Family {
				ms := []*metric.Metric{}
				if !n.CreationTimestamp.IsZero() {
					ms = append(ms, &metric.Metric{
						Value: float64(n.CreationTimestamp.Unix()),
					})
				}
				return &metric.Family{Metrics: ms}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_csinode_driver_info",
			"Information about a CSI driver registered on a node.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapCSINodeFunc(func(n *storagev1.CSINode) *metric.Family {
				ms := make([]*metric.Metric, 0, len(n.Spec.Drivers))
				for _, driver := range n.Spec.Drivers {
					ms = append(ms, &metric.Metric{
						LabelKeys:   []string{"driver"},
						LabelValues: []string{driver.Name},
						Value:       1,
					})
				}
				return &metric.Family{Metrics: ms}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			"kube_csinode_driver_allocatable_volumes",
			"Maximum number of unique volumes supported by a CSI driver on a node.",
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapCSINodeFunc(func(n *storagev1.CSINode) *metric.Family {
				ms := make([]*metric.Metric, 0, len(n.Spec.Drivers))
				for _, driver := range n.Spec.Drivers {
					if driver.Allocatable == nil || driver.Allocatable.Count == nil {
						continue
					}
					ms = append(ms, &metric.Metric{
						LabelKeys:   []string{"driver"},
						LabelValues: []string{driver.Name},
						Value:       float64(*driver.Allocatable.Count),
					})
				}
				return &metric.Family{Metrics: ms}
			}),
		),
	}
}

func wrapCSINodeFunc(f func(*storagev1.CSINode) *metric.Family) func(any) *metric.Family {
	return func(obj any) *metric.Family {
		csiNode := obj.(*storagev1.CSINode)

		metricFamily := f(csiNode)

		metricFamily.SetDefaultLabels(descCSINodeLabelsDefaultLabels, csiNode.Name)

		return metricFamily
	}
}

func createCSINodeListWatch(kubeClient clientset.Interface, _ string, _ string) cache.ListerWatcher {
	return &cache.ListWatch{
		ListFunc: func(opts metav1.ListOptions) (runtime.Object, error) {
			return kubeClient.StorageV1().CSINodes().List(context.TODO(), opts)
		},
		WatchFunc: func(opts metav1.ListOptions) (watch.Interface, error) {
			return kubeClient.StorageV1().CSINodes().Watch(context.TODO(), opts)
		},
	}
}
