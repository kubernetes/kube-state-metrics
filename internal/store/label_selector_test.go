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

package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

func TestWithLabelSelectorFilter(t *testing.T) {
	b := NewBuilder()
	if err := b.WithLabelSelectorFilter("team=payments"); err != nil {
		t.Fatal(err)
	}
	if b.labelSelectorFilter != "team=payments" {
		t.Fatalf("selector = %q, want team=payments", b.labelSelectorFilter)
	}
	if err := b.WithLabelSelectorFilter("team in ("); err == nil {
		t.Fatal("expected invalid selector to fail")
	}
	if b.labelSelectorFilter != "team=payments" {
		t.Fatal("invalid selector replaced the previous value")
	}
	if err := b.WithLabelSelectorFilter(""); err != nil || b.labelSelectorFilter != "" {
		t.Fatalf("clearing selector: %q, %v", b.labelSelectorFilter, err)
	}
}

func TestBuilderLabelSelectorReachesListAndWatch(t *testing.T) {
	for _, namespaces := range []options.NamespaceList{{v1.NamespaceAll}, {"ns1", "ns2"}} {
		for _, selector := range []string{"", "team=payments"} {
			t.Run(fmt.Sprintf("%v/%s", namespaces, selector), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				client := fake.NewSimpleClientset()
				actions := make(chan clienttesting.Action, 20)
				client.PrependReactor("list", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
					select {
					case actions <- action:
					case <-ctx.Done():
					}
					return false, nil, nil
				})
				client.PrependWatchReactor("*", func(action clienttesting.Action) (bool, watch.Interface, error) {
					select {
					case actions <- action:
					case <-ctx.Done():
					}
					return false, nil, nil
				})
				b := NewBuilder()
				b.WithContext(ctx)
				b.WithMetrics(prometheus.NewRegistry())
				b.WithKubeClient(client)
				b.WithNamespaces(namespaces)
				b.WithSharding(1, 2)
				b.WithUsingAPIServerCache(true)
				b.WithFieldSelectorFilter("spec.nodeName=node1")
				filter, err := allowdenylist.New(nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				b.WithFamilyGeneratorFilter(filter)
				b.WithGenerateStoresFunc(b.DefaultGenerateStoresFunc())
				if err := b.WithLabelSelectorFilter(selector); err != nil {
					t.Fatal(err)
				}
				b.buildNodeStores()
				b.buildPodStores()
				seen := map[string]bool{}
				want := 2 * (len(namespaces) + 1)
				for len(seen) < want {
					select {
					case action := <-actions:
						key := action.GetVerb() + "/" + action.GetResource().Resource + "/" + action.GetNamespace()
						seen[key] = true
						var labelSelector, fieldSelector string
						switch a := action.(type) {
						case clienttesting.ListAction:
							labelSelector = a.GetListRestrictions().Labels.String()
							fieldSelector = a.GetListRestrictions().Fields.String()
						case clienttesting.WatchAction:
							labelSelector = a.GetWatchRestrictions().Labels.String()
							fieldSelector = a.GetWatchRestrictions().Fields.String()
						}
						if labelSelector != selector {
							t.Errorf("%s selector = %q, want %q", key, labelSelector, selector)
						}
						if action.GetResource().Resource == "pods" && fieldSelector != "spec.nodeName=node1" {
							t.Errorf("%s lost field selector: %q", key, fieldSelector)
						}
					case <-ctx.Done():
						t.Fatalf("timed out waiting for list/watch requests: %v", seen)
					}
				}
			})
		}
	}
}

// Every resource factory must apply the selector to both API operations.
func TestResourceListWatchLabelSelector(t *testing.T) {
	factories := map[string]func(clientset.Interface, string, string, string) cache.ListerWatcher{
		"createCSRListWatch":                              createCSRListWatch,
		"createClusterRoleListWatch":                      createClusterRoleListWatch,
		"createClusterRoleBindingListWatch":               createClusterRoleBindingListWatch,
		"createConfigMapListWatch":                        createConfigMapListWatch,
		"createCronJobListWatch":                          createCronJobListWatch,
		"createDaemonSetListWatch":                        createDaemonSetListWatch,
		"createDeploymentListWatch":                       createDeploymentListWatch,
		"createEndpointsListWatch":                        createEndpointsListWatch,
		"createEndpointSliceListWatch":                    createEndpointSliceListWatch,
		"createHPAListWatch":                              createHPAListWatch,
		"createIngressListWatch":                          createIngressListWatch,
		"createIngressClassListWatch":                     createIngressClassListWatch,
		"createJobListWatch":                              createJobListWatch,
		"createLeaseListWatch":                            createLeaseListWatch,
		"createLimitRangeListWatch":                       createLimitRangeListWatch,
		"createMutatingAdmissionPolicyListWatch":          createMutatingAdmissionPolicyListWatch,
		"createMutatingAdmissionPolicyBindingListWatch":   createMutatingAdmissionPolicyBindingListWatch,
		"createMutatingWebhookConfigurationListWatch":     createMutatingWebhookConfigurationListWatch,
		"createNamespaceListWatch":                        createNamespaceListWatch,
		"createNetworkPolicyListWatch":                    createNetworkPolicyListWatch,
		"createNodeListWatch":                             createNodeListWatch,
		"createPersistentVolumeListWatch":                 createPersistentVolumeListWatch,
		"createPersistentVolumeClaimListWatch":            createPersistentVolumeClaimListWatch,
		"createPodListWatch":                              createPodListWatch,
		"createPodDisruptionBudgetListWatch":              createPodDisruptionBudgetListWatch,
		"createReplicaSetListWatch":                       createReplicaSetListWatch,
		"createReplicationControllerListWatch":            createReplicationControllerListWatch,
		"createResourceQuotaListWatch":                    createResourceQuotaListWatch,
		"createRoleListWatch":                             createRoleListWatch,
		"createRoleBindingListWatch":                      createRoleBindingListWatch,
		"createSecretListWatch":                           createSecretListWatch,
		"createServiceListWatch":                          createServiceListWatch,
		"createServiceAccountListWatch":                   createServiceAccountListWatch,
		"createStatefulSetListWatch":                      createStatefulSetListWatch,
		"createStorageClassListWatch":                     createStorageClassListWatch,
		"createValidatingAdmissionPolicyListWatch":        createValidatingAdmissionPolicyListWatch,
		"createValidatingAdmissionPolicyBindingListWatch": createValidatingAdmissionPolicyBindingListWatch,
		"createValidatingWebhookConfigurationListWatch":   createValidatingWebhookConfigurationListWatch,
		"createVolumeAttachmentListWatch":                 createVolumeAttachmentListWatch,
	}
	for name, factory := range factories {
		for _, selector := range []string{"", "team=payments"} {
			t.Run(name+"/"+selector, func(t *testing.T) {
				client := fake.NewSimpleClientset()
				lw := factory(client, "ns1", "", selector)
				if _, err := lw.List(metav1.ListOptions{}); err != nil { //nolint:staticcheck
					t.Fatal(err)
				}
				watcher, err := lw.Watch(metav1.ListOptions{}) //nolint:staticcheck
				if err != nil {
					t.Fatal(err)
				}
				defer watcher.Stop()
				for _, action := range client.Actions() {
					var got string
					switch a := action.(type) {
					case clienttesting.ListAction:
						got = a.GetListRestrictions().Labels.String()
					case clienttesting.WatchAction:
						got = a.GetWatchRestrictions().Labels.String()
					default:
						t.Fatalf("unexpected action %T", action)
					}
					if got != selector {
						t.Errorf("%s label selector = %q, want %q", action.GetVerb(), got, selector)
					}
				}
			})
		}
	}
}
