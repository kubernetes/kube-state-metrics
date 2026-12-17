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
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"

	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
)

func newTestCSINode(drivers ...storagev1.CSINodeDriver) *storagev1.CSINode {
	return &storagev1.CSINode{
		Name: "worker-01",
		UID:  "csinode-uid",
		Spec: storagev1.CSINodeSpec{Drivers: drivers},
	}
}

func newTestCSINodeDriver(name string, count int32) storagev1.CSINodeDriver {
	return storagev1.CSINodeDriver{
		Name:        name,
		Allocatable: &storagev1.VolumeNodeResources{Count: &count},
	}
}

func TestCSINodeStore(t *testing.T) {
	const metadata = `
		# HELP kube_csinode_allocatable_volumes Maximum number of unique volumes supported by a CSI driver on a node.
		# HELP kube_csinode_info Information about a CSI driver registered on a node.
		# TYPE kube_csinode_allocatable_volumes gauge
		# TYPE kube_csinode_info gauge
	`

	cases := []struct {
		name string
		obj  *storagev1.CSINode
		want string
	}{
		{
			name: "single driver",
			obj:  newTestCSINode(newTestCSINodeDriver("ebs.csi.aws.com", 25)),
			want: `
				kube_csinode_allocatable_volumes{driver="ebs.csi.aws.com",node="worker-01"} 25
				kube_csinode_info{driver="ebs.csi.aws.com",node="worker-01"} 1
			`,
		},
		{
			name: "multiple drivers",
			obj: newTestCSINode(
				newTestCSINodeDriver("ebs.csi.aws.com", 25),
				newTestCSINodeDriver("pd.csi.storage.gke.io", 127),
			),
			want: `
				kube_csinode_allocatable_volumes{driver="ebs.csi.aws.com",node="worker-01"} 25
				kube_csinode_allocatable_volumes{driver="pd.csi.storage.gke.io",node="worker-01"} 127
				kube_csinode_info{driver="ebs.csi.aws.com",node="worker-01"} 1
				kube_csinode_info{driver="pd.csi.storage.gke.io",node="worker-01"} 1
			`,
		},
		{
			name: "missing allocatable",
			obj:  newTestCSINode(storagev1.CSINodeDriver{Name: "efs.csi.aws.com"}),
			want: `
				kube_csinode_info{driver="efs.csi.aws.com",node="worker-01"} 1
			`,
		},
		{
			name: "missing count",
			obj: newTestCSINode(storagev1.CSINodeDriver{
				Name:        "efs.csi.aws.com",
				Allocatable: &storagev1.VolumeNodeResources{},
			}),
			want: `
				kube_csinode_info{driver="efs.csi.aws.com",node="worker-01"} 1
			`,
		},
		{
			name: "explicit zero count",
			obj:  newTestCSINode(newTestCSINodeDriver("ebs.csi.aws.com", 0)),
			want: `
				kube_csinode_allocatable_volumes{driver="ebs.csi.aws.com",node="worker-01"} 0
				kube_csinode_info{driver="ebs.csi.aws.com",node="worker-01"} 1
			`,
		},
		{
			name: "no drivers",
			obj:  newTestCSINode(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := generateMetricsTestCase{
				Obj:         tc.obj,
				Want:        metadata + tc.want,
				MetricNames: []string{"kube_csinode_info", "kube_csinode_allocatable_volumes"},
				Func:        generator.ComposeMetricGenFuncs(csiNodeMetricFamilies),
				Headers:     generator.ExtractMetricFamilyHeaders(csiNodeMetricFamilies),
				FamilyGens:  csiNodeMetricFamilies,
			}
			if err := c.run(); err != nil {
				t.Errorf("unexpected collecting result:\n%s", err)
			}
		})
	}
}

func TestCSINodeStoreUpdate(t *testing.T) {
	store := metricsstore.NewMetricsStore(
		generator.ExtractMetricFamilyHeaders(csiNodeMetricFamilies),
		generator.ComposeMetricGenFuncs(csiNodeMetricFamilies),
	)
	if err := store.Add(newTestCSINode(newTestCSINodeDriver("ebs.csi.aws.com", 25))); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(newTestCSINode(newTestCSINodeDriver("ebs.csi.aws.com", 24))); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := metricsstore.NewMetricsWriter("csinodes", store).WriteAll(&out); err != nil {
		t.Fatal(err)
	}

	const series = `kube_csinode_allocatable_volumes{node="worker-01",driver="ebs.csi.aws.com"} `
	if got := out.String(); !strings.Contains(got, series+"24\n") || strings.Contains(got, series+"25\n") {
		t.Errorf("expected only the updated limit of 24, got:\n%s", got)
	}
}
