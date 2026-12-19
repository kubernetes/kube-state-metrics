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
	"testing"
	"time"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

func TestCSINodeStore(t *testing.T) {
	const metadata = `
		# HELP kube_csinode_annotations Kubernetes annotations converted to Prometheus labels.
		# HELP kube_csinode_created Unix creation timestamp
		# HELP kube_csinode_driver_allocatable_volumes Maximum number of unique volumes supported by a CSI driver on a node.
		# HELP kube_csinode_driver_info Information about a CSI driver registered on a node.
		# HELP kube_csinode_labels Kubernetes labels converted to Prometheus labels.
		# TYPE kube_csinode_annotations gauge
		# TYPE kube_csinode_created gauge
		# TYPE kube_csinode_driver_allocatable_volumes gauge
		# TYPE kube_csinode_driver_info gauge
		# TYPE kube_csinode_labels gauge
	`
	limit, zero := int32(25), int32(0)

	cases := []generateMetricsTestCase{
		{
			// A driver without a count supports an unbounded number of volumes,
			// so no limit is reported for it. A count of zero is a limit.
			Obj: &storagev1.CSINode{
				Name: "worker-01",
				Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{
					{Name: "limited.csi", Allocatable: &storagev1.VolumeNodeResources{Count: &limit}},
					{Name: "zero.csi", Allocatable: &storagev1.VolumeNodeResources{Count: &zero}},
					{Name: "no-count.csi", Allocatable: &storagev1.VolumeNodeResources{}},
					{Name: "no-allocatable.csi"},
				}},
			},
			Want: metadata + `
				kube_csinode_driver_allocatable_volumes{driver="limited.csi",node="worker-01"} 25
				kube_csinode_driver_allocatable_volumes{driver="zero.csi",node="worker-01"} 0
				kube_csinode_driver_info{driver="limited.csi",node="worker-01"} 1
				kube_csinode_driver_info{driver="no-allocatable.csi",node="worker-01"} 1
				kube_csinode_driver_info{driver="no-count.csi",node="worker-01"} 1
				kube_csinode_driver_info{driver="zero.csi",node="worker-01"} 1
			`,
		},
		{
			// A node without any CSI driver.
			Obj: &storagev1.CSINode{
				Name:              "worker-02",
				CreationTimestamp: metav1.Time{Time: time.Unix(1500000000, 0)},
			},
			Want: metadata + `
				kube_csinode_created{node="worker-02"} 1.5e+09
			`,
		},
		{
			// Only allowed annotations and labels are reported.
			AllowAnnotationsList: []string{"storage.alpha.kubernetes.io/migrated-plugins"},
			AllowLabelsList:      []string{"team"},
			Obj: &storagev1.CSINode{
				Name: "worker-03",
				Annotations: map[string]string{
					"storage.alpha.kubernetes.io/migrated-plugins": "kubernetes.io/aws-ebs",
					"other": "ignored",
				},
				Labels: map[string]string{"team": "storage", "other": "ignored"},
			},
			Want: metadata + `
				kube_csinode_annotations{annotation_storage_alpha_kubernetes_io_migrated_plugins="kubernetes.io/aws-ebs",node="worker-03"} 1
				kube_csinode_labels{label_team="storage",node="worker-03"} 1
			`,
		},
	}
	for i, c := range cases {
		families := csiNodeMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList)
		c.Func = generator.ComposeMetricGenFuncs(families)
		c.Headers = generator.ExtractMetricFamilyHeaders(families)
		c.FamilyGens = families
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %dth run:\n%s", i, err)
		}
	}
}
