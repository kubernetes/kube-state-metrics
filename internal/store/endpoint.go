/*
Copyright 2017 The Kubernetes Authors All rights reserved.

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
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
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
	descEndpointAnnotationsName     = "kube_endpoint_annotations"
	descEndpointAnnotationsHelp     = "Kubernetes annotations converted to Prometheus labels."
	descEndpointLabelsName          = "kube_endpoint_labels"
	descEndpointLabelsHelp          = "Kubernetes labels converted to Prometheus labels."
	descEndpointLabelsDefaultLabels = []string{"namespace", "endpoint"}
)

func wrapEndpointDefaultLabels(labels []string) []string {
	return mergeKeys(descEndpointLabelsDefaultLabels, labels)
}

func endpointMetricFamilies(allowAnnotationsList, allowLabelsList []string) []generator.FamilyGenerator {
	addressLabelKeys := []string{"port_protocol", "port_number", "port_name", "ip", "ready"}
	portsLabelKeys := []string{"port_name", "port_protocol", "port_number"}

	return []generator.FamilyGenerator{
		*generator.NewFamilyGeneratorWithLabels(
			"kube_endpoint_info",
			"Information about endpoint.",
			metric.Gauge,
			basemetrics.STABLE,
			"",
			wrapEndpointDefaultLabels(nil),
			wrapEndpointFunc(func(_ *v1.Endpoints) *metric.Family {
				return &metric.Family{
					Metrics: []*metric.Metric{
						{
							Value: 1,
						},
					},
				}
			}),
		),
		*generator.NewFamilyGeneratorWithLabels(
			"kube_endpoint_created",
			"Unix creation timestamp",
			metric.Gauge,
			basemetrics.STABLE,
			"",
			wrapEndpointDefaultLabels(nil),
			wrapEndpointFunc(func(e *v1.Endpoints) *metric.Family {
				ms := []*metric.Metric{}

				if !e.CreationTimestamp.IsZero() {
					ms = append(ms, &metric.Metric{

						Value: float64(e.CreationTimestamp.Unix()),
					})
				}

				return &metric.Family{
					Metrics: ms,
				}
			}),
		),
		*generator.NewFamilyGeneratorWithStability(
			descEndpointAnnotationsName,
			descEndpointAnnotationsHelp,
			metric.Gauge,
			basemetrics.ALPHA,
			"",
			wrapEndpointFunc(func(e *v1.Endpoints) *metric.Family {
				if len(allowAnnotationsList) == 0 {
					return &metric.Family{}
				}
				annotationKeys, annotationValues := createPrometheusLabelKeysValues("annotation", e.Annotations, allowAnnotationsList)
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
		*generator.NewFamilyGeneratorWithLabels(
			descEndpointLabelsName,
			descEndpointLabelsHelp,
			metric.Gauge,
			basemetrics.STABLE,
			"",
			wrapEndpointDefaultLabels([]string{"label_ENDPOINT_LABEL"}),
			wrapEndpointFunc(func(e *v1.Endpoints) *metric.Family {
				if len(allowLabelsList) == 0 {
					return &metric.Family{}
				}
				labelKeys, labelValues := createPrometheusLabelKeysValues("label", e.Labels, allowLabelsList)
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
		*generator.NewFamilyGeneratorWithLabels(
			"kube_endpoint_address",
			"Information about Endpoint available and non available addresses.",
			metric.Gauge,
			basemetrics.STABLE,
			"",
			wrapEndpointDefaultLabels(addressLabelKeys),
			wrapEndpointFunc(func(e *v1.Endpoints) *metric.Family {
				ms := []*metric.Metric{}
				// The API allows the same address and port in more than one
				// subset, which would otherwise produce identical series.
				seen := map[string]struct{}{}
				add := func(labelValues []string) {
					key := strings.Join(labelValues, "\x00")
					if _, ok := seen[key]; ok {
						return
					}
					seen[key] = struct{}{}
					ms = append(ms, &metric.Metric{
						LabelValues: labelValues,
						LabelKeys:   addressLabelKeys,
						Value:       1,
					})
				}

				for _, s := range e.Subsets {
					for _, port := range s.Ports {
						for _, available := range s.Addresses {
							add([]string{string(port.Protocol), strconv.FormatInt(int64(port.Port), 10), port.Name, available.IP, "true"})
						}
						for _, notReadyAddresses := range s.NotReadyAddresses {
							add([]string{string(port.Protocol), strconv.FormatInt(int64(port.Port), 10), port.Name, notReadyAddresses.IP, "false"})
						}
					}
				}
				return &metric.Family{
					Metrics: ms,
				}
			}),
		),
		*generator.NewFamilyGeneratorWithLabels(
			"kube_endpoint_ports",
			"Information about the Endpoint ports.",
			metric.Gauge,
			basemetrics.STABLE,
			"v2.14.0",
			wrapEndpointDefaultLabels(portsLabelKeys),
			wrapEndpointFunc(func(e *v1.Endpoints) *metric.Family {
				ms := []*metric.Metric{}
				// Subsets may list the same port more than once.
				seen := map[string]struct{}{}
				for _, s := range e.Subsets {
					for _, port := range s.Ports {
						key := port.Name + "\x00" + string(port.Protocol) + "\x00" + strconv.FormatInt(int64(port.Port), 10)
						if _, ok := seen[key]; ok {
							continue
						}
						seen[key] = struct{}{}
						ms = append(ms, &metric.Metric{
							LabelValues: []string{port.Name, string(port.Protocol), strconv.FormatInt(int64(port.Port), 10)},
							LabelKeys:   portsLabelKeys,
							Value:       1,
						})
					}
				}
				return &metric.Family{
					Metrics: ms,
				}
			}),
		),
	}
}

func wrapEndpointFunc(f func(*v1.Endpoints) *metric.Family) func(any) *metric.Family {
	return func(obj any) *metric.Family {
		endpoint := obj.(*v1.Endpoints)

		metricFamily := f(endpoint)

		for _, m := range metricFamily.Metrics {
			m.LabelKeys, m.LabelValues = mergeKeyValues(descEndpointLabelsDefaultLabels, []string{endpoint.Namespace, endpoint.Name}, m.LabelKeys, m.LabelValues)
		}

		return metricFamily
	}
}

func createEndpointsListWatch(kubeClient clientset.Interface, ns string, fieldSelector string) cache.ListerWatcher {
	return &cache.ListWatch{
		ListFunc: func(opts metav1.ListOptions) (runtime.Object, error) {
			opts.FieldSelector = fieldSelector
			return kubeClient.CoreV1().Endpoints(ns).List(context.TODO(), opts)
		},
		WatchFunc: func(opts metav1.ListOptions) (watch.Interface, error) {
			opts.FieldSelector = fieldSelector
			return kubeClient.CoreV1().Endpoints(ns).Watch(context.TODO(), opts)
		},
	}
}
