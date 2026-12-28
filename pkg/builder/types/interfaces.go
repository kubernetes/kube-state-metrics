/*
Copyright 2019 The Kubernetes Authors All rights reserved.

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

package types

import (
	"context"
	"errors"
	"time"

	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"

	"github.com/prometheus/client_golang/prometheus"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// BuilderInterface represent all methods that a Builder should implements
type BuilderInterface interface {
	WithMetrics(r prometheus.Registerer)
	WithEnabledResources(c []string) error
	WithNamespaces(n options.NamespaceList)
	WithFieldSelectorFilter(fieldSelectors string)
	WithSharding(shard int32, totalShards int)
	WithContext(ctx context.Context)
	WithKubeClient(c clientset.Interface)
	WithCustomResourceClients(cs map[string]any)
	WithUsingAPIServerCache(u bool)
	WithFamilyGeneratorFilter(l generator.FamilyGeneratorFilter)
	WithAllowAnnotations(a map[string][]string) error
	WithAllowLabels(l map[string][]string) error
	WithGenerateStoresFunc(f BuildStoresFunc)
	DefaultGenerateStoresFunc() BuildStoresFunc
	DefaultGenerateCustomResourceStoresFunc() BuildCustomResourceStoresFunc
	WithCustomResourceStoreFactories(fs ...customresource.RegistryFactory)
	Build() metricsstore.MetricsWriterList
	BuildStores() [][]cache.Store
	WithGenerateCustomResourceStoresFunc(f BuildCustomResourceStoresFunc)
	WithReleaseMemoryAfterInitialSync()
}

// CustomResourceReplacer replaces the discovered custom resource set while preserving built-in names.
type CustomResourceReplacer interface {
	ReplaceEnabledCustomResources(c []string) error
}

// ErrStoreSyncTimeout means the store-sync timeout elapsed before every running reflector listed.
// A deadline on the caller's context is a different error.
var ErrStoreSyncTimeout = errors.New("store sync timed out")

// FilterChanges identifies previously rendered data that a committed
// configuration can no longer safely serve while replacement LISTs run.
type FilterChanges struct {
	// EnabledResources is non-nil when the enabled set changed.
	EnabledResources []string
	// RemovedClients lists resources whose backing client was withdrawn.
	RemovedClients map[string]bool
	// A nil map leaves namespace coverage unchanged.
	Namespaces map[string]bool
	// NamespaceOnly permits explicit watches still in scope to adopt the new
	// version when no other global watch settings changed.
	NamespaceOnly       bool
	FamilyFilter        generator.FamilyGeneratorFilter
	SelectorChanged     bool
	Labels, Annotations map[string]bool
}

// NamespaceStores is one independently replaceable part of a resource.
// Cluster-scoped and all-namespace watches use the empty namespace.
type NamespaceStores struct {
	Namespace string
	Stores    []*metricsstore.MetricsStore
	Stop      context.CancelFunc
	// Done indicates that the reflector has stopped. The versions distinguish
	// refreshes from changes to the LIST, shard or metric configuration.
	Done          <-chan struct{}
	Version       uint64
	CustomVersion uint64
	// Built-in cluster-scoped watches ignore the namespaced field selector.
	IgnoresFieldSelector bool
}

// StoreSyncBuilder waits for reflector stores to sync after Build().
type StoreSyncBuilder interface {
	// WaitForStoresSync waits until each reflector has listed or stopped.
	// nil means every reflector listed; ErrStoreSyncTimeout means the observation window expired; a canceled ctx returns ctx.Err().
	WaitForStoresSync(ctx context.Context, timeout time.Duration) error
}

// BuildStoresFunc function signature that is used to return a list of cache.Store
type BuildStoresFunc func(metricFamilies []generator.FamilyGenerator,
	expectedType any,
	listWatchFunc func(kubeClient clientset.Interface, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool, limit int64,
) []cache.Store

// BuildCustomResourceStoresFunc function signature that is used to return a list of custom resource cache.Store
type BuildCustomResourceStoresFunc func(resourceName string,
	metricFamilies []generator.FamilyGenerator,
	expectedType any,
	listWatchFunc func(customResourceClient any, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool, limit int64,
) []cache.Store

// ContextCustomResourceListWatchFactory receives the build context for CR LIST/WATCH calls.
type ContextCustomResourceListWatchFactory func(ctx context.Context, customResourceClient any, ns string, fieldSelector string) cache.ListerWatcher

// BuildCustomResourceStoresFuncWithContext is the context-aware CR store builder signature.
type BuildCustomResourceStoresFuncWithContext func(resourceName string,
	metricFamilies []generator.FamilyGenerator,
	expectedType any,
	listWatchFunc ContextCustomResourceListWatchFactory,
	useAPIServerCache bool, limit int64,
) []cache.Store

// AllowDenyLister interface for AllowDeny lister that can allow or exclude metrics by there names
type AllowDenyLister interface {
	IsIncluded(string) bool
	IsExcluded(string) bool
}
