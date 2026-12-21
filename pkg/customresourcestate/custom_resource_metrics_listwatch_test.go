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

package customresourcestate

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestListWatchScope(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}
	const fieldSelector = "metadata.namespace!=kube-system"

	testcases := []struct {
		desc          string
		clusterScoped bool
		wantNamespace string
		wantSelector  string
	}{
		{desc: "namespaced", clusterScoped: false, wantNamespace: "ns1", wantSelector: fieldSelector},
		{desc: "cluster-scoped", clusterScoped: true, wantNamespace: "", wantSelector: ""},
	}
	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{gvr: "FooList"})
			f := customResourceMetrics{ResourceName: "foos", ClusterScoped: tc.clusterScoped}

			lw := f.ListWatch(client.Resource(gvr), "ns1", fieldSelector)
			if _, err := lw.List(metav1.ListOptions{}); err != nil {
				t.Fatal(err)
			}

			actions := client.Actions()
			if len(actions) != 1 {
				t.Fatalf("got %d actions, want 1", len(actions))
			}
			list, ok := actions[0].(k8stesting.ListAction)
			if !ok {
				t.Fatalf("got %T, want a list action", actions[0])
			}
			if got := list.GetNamespace(); got != tc.wantNamespace {
				t.Errorf("got namespace %q, want %q", got, tc.wantNamespace)
			}
			if got := list.GetListRestrictions().Fields.String(); got != tc.wantSelector {
				t.Errorf("got field selector %q, want %q", got, tc.wantSelector)
			}
		})
	}
}
