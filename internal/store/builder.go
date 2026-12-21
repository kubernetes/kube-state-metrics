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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscaling "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	certv1 "k8s.io/api/certificates/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	ksmtypes "k8s.io/kube-state-metrics/v2/pkg/builder/types"
	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/options"
	"k8s.io/kube-state-metrics/v2/pkg/sharding"
	"k8s.io/kube-state-metrics/v2/pkg/util"
	"k8s.io/kube-state-metrics/v2/pkg/watch"
)

// ResourceDiscoveryTimeout is the timeout for the resource discovery.
const ResourceDiscoveryTimeout = 10 * time.Second

// ResourceDiscoveryInterval is the interval for the resource discovery.
const ResourceDiscoveryInterval = 100 * time.Millisecond

// Make sure the internal Builder implements the public BuilderInterface.
// New Builder methods should be added to the public BuilderInterface.
var _ ksmtypes.BuilderInterface = &Builder{}

// Builder helps to build store. It follows the builder pattern
// (https://en.wikipedia.org/wiki/Builder_pattern).
type Builder struct {
	kubeClient                    clientset.Interface
	ctx                           context.Context
	familyGeneratorFilter         generator.FamilyGeneratorFilter
	customResourceClients         map[string]any
	listWatchMetrics              *watch.ListWatchMetrics
	shardingMetrics               *sharding.Metrics
	buildStoresFunc               ksmtypes.BuildStoresFunc
	buildCustomResourceStoresFunc ksmtypes.BuildCustomResourceStoresFunc
	allowAnnotationsList          map[string][]string
	allowLabelsList               map[string][]string
	labelSelectorFilters          map[string]string
	utilOptions                   *options.Options
	// namespaceFilter is inside fieldSelectorFilter
	fieldSelectorFilter string
	namespaces          options.NamespaceList
	// enabledResourcesMu guards enabledResources, which WithEnabledResources
	// appends to from the custom resource discovery goroutine while Build reads
	// it from the goroutine driving the rebuild.
	enabledResourcesMu sync.RWMutex
	enabledResources   []string
	totalShards        int
	shard              int32
	useAPIServerCache  bool
	objectLimit        int64
	memoryReleaser     *memoryReleaser

	GetGVKStopChan func(gvk string) chan struct{}
}

// NewBuilder returns a new builder.
func NewBuilder() *Builder {
	b := &Builder{}
	return b
}

// WithUtilOptions sets the utilOptions property of a Builder.
// These are the options that are necessary for the util package.
func (b *Builder) WithUtilOptions(opts *options.Options) {
	b.utilOptions = options.NewOptions()
	b.utilOptions.Apiserver = opts.Apiserver
	b.utilOptions.Kubeconfig = opts.Kubeconfig
}

// WithMetrics sets the metrics property of a Builder.
func (b *Builder) WithMetrics(r prometheus.Registerer) {
	b.listWatchMetrics = watch.NewListWatchMetrics(r)
	b.shardingMetrics = sharding.NewShardingMetrics(r)
}

// WithEnabledResources sets the enabledResources property of a Builder.
func (b *Builder) WithEnabledResources(r []string) error {
	for _, resource := range r {
		if !resourceExists(resource) {
			return fmt.Errorf("resource %s does not exist. Available resources: %s", resource, strings.Join(availableResources(), ","))
		}
	}

	b.enabledResourcesMu.Lock()
	defer b.enabledResourcesMu.Unlock()

	b.enabledResources = append(b.enabledResources, r...)
	slices.Sort(b.enabledResources)
	b.enabledResources = slices.Compact(b.enabledResources)

	return nil
}

// ReplaceEnabledCustomResources enables exactly the given discovered custom
// resources while preserving built-in enabled resource names.
func (b *Builder) ReplaceEnabledCustomResources(r []string) error {
	for _, resource := range r {
		if !resourceExists(resource) {
			return fmt.Errorf("resource %s does not exist. Available resources: %s", resource, strings.Join(availableResources(), ","))
		}
	}

	b.enabledResourcesMu.Lock()
	defer b.enabledResourcesMu.Unlock()

	var kept []string
	for _, name := range b.enabledResources {
		if !isCustomResourceEnabledName(name) {
			kept = append(kept, name)
		}
	}
	b.enabledResources = kept
	b.enabledResources = append(b.enabledResources, r...)
	slices.Sort(b.enabledResources)
	b.enabledResources = slices.Compact(b.enabledResources)

	return nil
}

func isCustomResourceEnabledName(name string) bool {
	return strings.Contains(name, "/") || strings.Contains(name, ", Resource=")
}

// WithFieldSelectorFilter sets the fieldSelector property of a Builder.
func (b *Builder) WithFieldSelectorFilter(fieldSelectorFilter string) {
	b.fieldSelectorFilter = fieldSelectorFilter
}

// WithLabelSelectorFilters sets resource-specific label selectors for built-in resources.
func (b *Builder) WithLabelSelectorFilters(labelSelectorFilters map[string]string) error {
	if len(labelSelectorFilters) == 0 {
		b.labelSelectorFilters = nil
		return nil
	}

	resolved := make(map[string]string, len(labelSelectorFilters))
	for resource, selector := range labelSelectorFilters {
		if !resourceExists(resource) {
			return fmt.Errorf("resource %s does not exist. Available resources: %s", resource, strings.Join(availableResources(), ","))
		}
		resolved[resource] = selector
	}

	b.labelSelectorFilters = resolved
	return nil
}

// WithNamespaces sets the namespaces property of a Builder.
func (b *Builder) WithNamespaces(n options.NamespaceList) {
	b.namespaces = n
}

// MergeFieldSelectors merges multiple fieldSelectors using AND operator.
func (b *Builder) MergeFieldSelectors(selectors []string) (string, error) {
	return options.MergeFieldSelectors(selectors)
}

// WithSharding sets the shard and totalShards property of a Builder.
func (b *Builder) WithSharding(shard int32, totalShards int) {
	b.shard = shard
	labels := map[string]string{sharding.LabelOrdinal: strconv.Itoa(int(shard))}
	b.shardingMetrics.Ordinal.Reset()
	b.shardingMetrics.Ordinal.With(labels).Set(float64(shard))
	b.totalShards = totalShards
	b.shardingMetrics.Total.Set(float64(totalShards))
}

// WithContext sets the ctx property of a Builder.
func (b *Builder) WithContext(ctx context.Context) {
	b.ctx = ctx
}

// WithKubeClient sets the kubeClient property of a Builder.
func (b *Builder) WithKubeClient(c clientset.Interface) {
	b.kubeClient = c
}

// WithCustomResourceClients sets the customResourceClients property of a Builder.
func (b *Builder) WithCustomResourceClients(cs map[string]any) {
	b.customResourceClients = cs
}

// WithUsingAPIServerCache configures whether using APIServer cache or not.
func (b *Builder) WithUsingAPIServerCache(u bool) {
	b.useAPIServerCache = u
}

// WithObjectLimit sets a limit on how many objects of each resource are listed from the APIServer
// and kept in each store, including objects that arrive later through the watch.
// This is to protect kube-state-metrics from running out of memory if the APIServer has a lot of objects.
func (b *Builder) WithObjectLimit(l int64) {
	b.objectLimit = l
}

// WithReleaseMemoryAfterInitialSync makes the stores return the memory freed
// after their initial sync to the operating system.
func (b *Builder) WithReleaseMemoryAfterInitialSync() {
	b.memoryReleaser = newMemoryReleaser()
}

// WithFamilyGeneratorFilter configures the family generator filter which decides which
// metrics are to be exposed by the store build by the Builder.
func (b *Builder) WithFamilyGeneratorFilter(l generator.FamilyGeneratorFilter) {
	b.familyGeneratorFilter = l
}

// WithGenerateStoresFunc configures a custom generate store function
func (b *Builder) WithGenerateStoresFunc(f ksmtypes.BuildStoresFunc) {
	b.buildStoresFunc = f
}

// WithGenerateCustomResourceStoresFunc configures a custom generate custom resource store function
func (b *Builder) WithGenerateCustomResourceStoresFunc(f ksmtypes.BuildCustomResourceStoresFunc) {
	b.buildCustomResourceStoresFunc = f
}

// DefaultGenerateStoresFunc returns default buildStores function
func (b *Builder) DefaultGenerateStoresFunc() ksmtypes.BuildStoresFunc {
	return b.buildStores
}

// DefaultGenerateCustomResourceStoresFunc returns default buildCustomResourceStores function
func (b *Builder) DefaultGenerateCustomResourceStoresFunc() ksmtypes.BuildCustomResourceStoresFunc {
	return b.buildCustomResourceStores
}

// WithCustomResourceStoreFactories returns configures a custom resource stores factory
func (b *Builder) WithCustomResourceStoreFactories(fs ...customresource.RegistryFactory) {
	for i := range fs {
		f := fs[i]
		gvr, err := util.GVRFromType(f.Name(), f.ExpectedType())
		if err != nil {
			klog.ErrorS(err, "Failed to get GVR from type", "resourceName", f.Name(), "expectedType", f.ExpectedType())
		}
		var gvrString string
		if gvr != nil {
			gvrString = gvr.String()
		} else {
			gvrString = f.Name()
		}
		replaced := registerStore(gvrString, func(b *Builder) []cache.Store {
			return b.buildCustomResourceStoresFunc(
				f.Name(),
				f.MetricFamilyGenerators(),
				f.ExpectedType(),
				f.ListWatch,
				b.useAPIServerCache,
				b.objectLimit,
			)
		})
		if replaced {
			klog.InfoS("Updating store", "GVR", gvrString)
		}
	}
}

// allowList validates the given map and checks if the resources exists.
// If there is a '*' as key, return new map with all enabled resources.
func (b *Builder) allowList(list map[string][]string) (map[string][]string, error) {
	if len(list) == 0 {
		return nil, nil
	}

	for l := range list {
		if !resourceExists(l) && l != "*" {
			return nil, fmt.Errorf("resource %s does not exist. Available resources: %s", l, strings.Join(availableResources(), ","))
		}
	}

	// "*" takes precedence over other specifications
	allowedList, ok := list["*"]
	if !ok {
		return list, nil
	}
	m := make(map[string][]string)
	for _, resource := range b.enabledResourcesSnapshot() {
		m[resource] = allowedList
	}
	return m, nil
}

// WithAllowAnnotations configures which annotations can be returned for metrics
func (b *Builder) WithAllowAnnotations(annotations map[string][]string) error {
	var err error
	b.allowAnnotationsList, err = b.allowList(annotations)
	return err
}

// WithAllowLabels configures which labels can be returned for metrics
func (b *Builder) WithAllowLabels(labels map[string][]string) error {
	var err error
	b.allowLabelsList, err = b.allowList(labels)
	return err
}

// enabledResourcesSnapshot returns a copy of the enabled resources. Callers take
// a copy rather than holding the lock for the whole build: the store
// constructors mutate the builder as they run, so holding it across them would
// be both a longer critical section than needed and a write under a read lock.
func (b *Builder) enabledResourcesSnapshot() []string {
	b.enabledResourcesMu.RLock()
	defer b.enabledResourcesMu.RUnlock()
	return slices.Clone(b.enabledResources)
}

// Build initializes and registers all enabled stores.
// It returns metrics writers which can be used to write out
// metrics from the stores.
func (b *Builder) Build() metricsstore.MetricsWriterList {
	if b.familyGeneratorFilter == nil {
		panic("familyGeneratorFilter should not be nil")
	}

	var metricsWriters metricsstore.MetricsWriterList
	var activeStoreNames []string

	for _, c := range b.enabledResourcesSnapshot() {
		constructor, ok := lookupStore(c)
		if ok {
			stores := cacheStoresToMetricStores(constructor(b))
			activeStoreNames = append(activeStoreNames, c)
			metricsWriters = append(metricsWriters, metricsstore.NewMetricsWriter(c, stores...))
		}
	}

	if len(activeStoreNames) > 0 {
		klog.InfoS("Active resources", "activeStoreNames", strings.Join(activeStoreNames, ","))
	}

	return metricsWriters
}

// BuildStores initializes and registers all enabled stores.
// It returns metric stores which can be used to consume
// the generated metrics from the stores.
func (b *Builder) BuildStores() [][]cache.Store {
	if b.familyGeneratorFilter == nil {
		panic("familyGeneratorFilter should not be nil")
	}

	var allStores [][]cache.Store
	var activeStoreNames []string

	for _, c := range b.enabledResourcesSnapshot() {
		constructor, ok := lookupStore(c)
		if ok {
			stores := constructor(b)
			activeStoreNames = append(activeStoreNames, c)
			allStores = append(allStores, stores)
		}
	}

	klog.InfoS("Active resources", "activeStoreNames", strings.Join(activeStoreNames, ","))

	return allStores
}

// availableStoresMu guards availableStores. The map is package state seeded with
// the built-in resources, but WithCustomResourceStoreFactories adds to it from
// the custom resource discovery goroutine while Build reads it from whichever
// goroutine triggered the rebuild -- the autosharding informer, for instance.
// A concurrent map read and write is a fatal runtime throw, not a recoverable
// panic, so every access goes through the helpers below.
var availableStoresMu sync.RWMutex

var availableStores = map[string]func(f *Builder) []cache.Store{
	"certificatesigningrequests":        func(b *Builder) []cache.Store { return b.buildCsrStores() },
	"clusterroles":                      func(b *Builder) []cache.Store { return b.buildClusterRoleStores() },
	"clustertrustbundles":               func(b *Builder) []cache.Store { return b.buildClusterTrustBundleStores() },
	"configmaps":                        func(b *Builder) []cache.Store { return b.buildConfigMapStores() },
	"clusterrolebindings":               func(b *Builder) []cache.Store { return b.buildClusterRoleBindingStores() },
	"cronjobs":                          func(b *Builder) []cache.Store { return b.buildCronJobStores() },
	"csinodes":                          func(b *Builder) []cache.Store { return b.buildCSINodeStores() },
	"daemonsets":                        func(b *Builder) []cache.Store { return b.buildDaemonSetStores() },
	"deployments":                       func(b *Builder) []cache.Store { return b.buildDeploymentStores() },
	"deviceclasses":                     func(b *Builder) []cache.Store { return b.buildDeviceClassStores() },
	"devicetaintrules":                  func(b *Builder) []cache.Store { return b.buildDeviceTaintRuleStores() },
	"endpoints":                         func(b *Builder) []cache.Store { return b.buildEndpointsStores() },
	"endpointslices":                    func(b *Builder) []cache.Store { return b.buildEndpointSlicesStores() },
	"horizontalpodautoscalers":          func(b *Builder) []cache.Store { return b.buildHPAStores() },
	"ingresses":                         func(b *Builder) []cache.Store { return b.buildIngressStores() },
	"ingressclasses":                    func(b *Builder) []cache.Store { return b.buildIngressClassStores() },
	"jobs":                              func(b *Builder) []cache.Store { return b.buildJobStores() },
	"leases":                            func(b *Builder) []cache.Store { return b.buildLeasesStores() },
	"limitranges":                       func(b *Builder) []cache.Store { return b.buildLimitRangeStores() },
	"mutatingadmissionpolicies":         func(b *Builder) []cache.Store { return b.buildMutatingAdmissionPolicyStores() },
	"mutatingadmissionpolicybindings":   func(b *Builder) []cache.Store { return b.buildMutatingAdmissionPolicyBindingStores() },
	"mutatingwebhookconfigurations":     func(b *Builder) []cache.Store { return b.buildMutatingWebhookConfigurationStores() },
	"namespaces":                        func(b *Builder) []cache.Store { return b.buildNamespaceStores() },
	"networkpolicies":                   func(b *Builder) []cache.Store { return b.buildNetworkPolicyStores() },
	"nodes":                             func(b *Builder) []cache.Store { return b.buildNodeStores() },
	"persistentvolumeclaims":            func(b *Builder) []cache.Store { return b.buildPersistentVolumeClaimStores() },
	"persistentvolumes":                 func(b *Builder) []cache.Store { return b.buildPersistentVolumeStores() },
	"poddisruptionbudgets":              func(b *Builder) []cache.Store { return b.buildPodDisruptionBudgetStores() },
	"pods":                              func(b *Builder) []cache.Store { return b.buildPodStores() },
	"replicasets":                       func(b *Builder) []cache.Store { return b.buildReplicaSetStores() },
	"replicationcontrollers":            func(b *Builder) []cache.Store { return b.buildReplicationControllerStores() },
	"resourceclaims":                    func(b *Builder) []cache.Store { return b.buildResourceClaimStores() },
	"resourceclaimtemplates":            func(b *Builder) []cache.Store { return b.buildResourceClaimTemplateStores() },
	"resourcequotas":                    func(b *Builder) []cache.Store { return b.buildResourceQuotaStores() },
	"resourceslices":                    func(b *Builder) []cache.Store { return b.buildResourceSliceStores() },
	"roles":                             func(b *Builder) []cache.Store { return b.buildRoleStores() },
	"rolebindings":                      func(b *Builder) []cache.Store { return b.buildRoleBindingStores() },
	"secrets":                           func(b *Builder) []cache.Store { return b.buildSecretStores() },
	"serviceaccounts":                   func(b *Builder) []cache.Store { return b.buildServiceAccountStores() },
	"services":                          func(b *Builder) []cache.Store { return b.buildServiceStores() },
	"statefulsets":                      func(b *Builder) []cache.Store { return b.buildStatefulSetStores() },
	"storageclasses":                    func(b *Builder) []cache.Store { return b.buildStorageClassStores() },
	"validatingadmissionpolicies":       func(b *Builder) []cache.Store { return b.buildValidatingAdmissionPolicyStores() },
	"validatingadmissionpolicybindings": func(b *Builder) []cache.Store { return b.buildValidatingAdmissionPolicyBindingStores() },
	"validatingwebhookconfigurations":   func(b *Builder) []cache.Store { return b.buildValidatingWebhookConfigurationStores() },
	"volumeattachments":                 func(b *Builder) []cache.Store { return b.buildVolumeAttachmentStores() },
	"volumeattributesclasses":           func(b *Builder) []cache.Store { return b.buildVolumeAttributesClassStores() },
}

// lookupStore returns the store constructor registered for name.
func lookupStore(name string) (func(*Builder) []cache.Store, bool) {
	availableStoresMu.RLock()
	defer availableStoresMu.RUnlock()
	constructor, ok := availableStores[name]
	return constructor, ok
}

// registerStore records the store constructor for name, replacing any previous
// one, and reports whether it replaced an existing entry.
func registerStore(name string, constructor func(*Builder) []cache.Store) bool {
	availableStoresMu.Lock()
	defer availableStoresMu.Unlock()
	_, existed := availableStores[name]
	availableStores[name] = constructor
	return existed
}

func resourceExists(name string) bool {
	_, ok := lookupStore(name)
	return ok
}

func availableResources() []string {
	availableStoresMu.RLock()
	defer availableStoresMu.RUnlock()
	c := []string{}
	for name := range availableStores {
		c = append(c, name)
	}
	return c
}

func (b *Builder) buildConfigMapStores() []cache.Store {
	return b.buildStoresFunc(configMapMetricFamilies(b.allowAnnotationsList["configmaps"], b.allowLabelsList["configmaps"]), &v1.ConfigMap{}, createConfigMapListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildCronJobStores() []cache.Store {
	return b.buildStoresFunc(cronJobMetricFamilies(b.allowAnnotationsList["cronjobs"], b.allowLabelsList["cronjobs"]), &batchv1.CronJob{}, createCronJobListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildDaemonSetStores() []cache.Store {
	return b.buildStoresFunc(daemonSetMetricFamilies(b.allowAnnotationsList["daemonsets"], b.allowLabelsList["daemonsets"]), &appsv1.DaemonSet{}, createDaemonSetListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildDeploymentStores() []cache.Store {
	return b.buildStoresFunc(deploymentMetricFamilies(b.allowAnnotationsList["deployments"], b.allowLabelsList["deployments"]), &appsv1.Deployment{}, createDeploymentListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildEndpointsStores() []cache.Store {
	return b.buildStoresFunc(endpointMetricFamilies(b.allowAnnotationsList["endpoints"], b.allowLabelsList["endpoints"]), &v1.Endpoints{}, createEndpointsListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildEndpointSlicesStores() []cache.Store {
	return b.buildStoresFunc(endpointSliceMetricFamilies(b.allowAnnotationsList["endpointslices"], b.allowLabelsList["endpointslices"]), &discoveryv1.EndpointSlice{}, createEndpointSliceListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildHPAStores() []cache.Store {
	return b.buildStoresFunc(hpaMetricFamilies(b.allowAnnotationsList["horizontalpodautoscalers"], b.allowLabelsList["horizontalpodautoscalers"]), &autoscaling.HorizontalPodAutoscaler{}, createHPAListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildIngressStores() []cache.Store {
	return b.buildStoresFunc(ingressMetricFamilies(b.allowAnnotationsList["ingresses"], b.allowLabelsList["ingresses"]), &networkingv1.Ingress{}, createIngressListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildJobStores() []cache.Store {
	return b.buildStoresFunc(jobMetricFamilies(b.allowAnnotationsList["jobs"], b.allowLabelsList["jobs"]), &batchv1.Job{}, createJobListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildLimitRangeStores() []cache.Store {
	return b.buildStoresFunc(limitRangeMetricFamilies, &v1.LimitRange{}, createLimitRangeListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildMutatingWebhookConfigurationStores() []cache.Store {
	return b.buildClusterScopedStores(mutatingWebhookConfigurationMetricFamilies, &admissionregistrationv1.MutatingWebhookConfiguration{}, createMutatingWebhookConfigurationListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildNamespaceStores() []cache.Store {
	return b.buildClusterScopedStores(namespaceMetricFamilies(b.allowAnnotationsList["namespaces"], b.allowLabelsList["namespaces"]), &v1.Namespace{}, createNamespaceListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildNetworkPolicyStores() []cache.Store {
	return b.buildStoresFunc(networkPolicyMetricFamilies(b.allowAnnotationsList["networkpolicies"], b.allowLabelsList["networkpolicies"]), &networkingv1.NetworkPolicy{}, createNetworkPolicyListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildNodeStores() []cache.Store {
	return b.buildClusterScopedStores(nodeMetricFamilies(b.allowAnnotationsList["nodes"], b.allowLabelsList["nodes"]), &v1.Node{}, createNodeListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildPersistentVolumeClaimStores() []cache.Store {
	return b.buildStoresFunc(persistentVolumeClaimMetricFamilies(b.allowAnnotationsList["persistentvolumeclaims"], b.allowLabelsList["persistentvolumeclaims"]), &v1.PersistentVolumeClaim{}, createPersistentVolumeClaimListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildPersistentVolumeStores() []cache.Store {
	return b.buildClusterScopedStores(persistentVolumeMetricFamilies(b.allowAnnotationsList["persistentvolumes"], b.allowLabelsList["persistentvolumes"]), &v1.PersistentVolume{}, createPersistentVolumeListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildPodDisruptionBudgetStores() []cache.Store {
	return b.buildStoresFunc(podDisruptionBudgetMetricFamilies(b.allowAnnotationsList["poddisruptionbudgets"], b.allowLabelsList["poddisruptionbudgets"]), &policyv1.PodDisruptionBudget{}, createPodDisruptionBudgetListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildReplicaSetStores() []cache.Store {
	return b.buildStoresFunc(replicaSetMetricFamilies(b.allowAnnotationsList["replicasets"], b.allowLabelsList["replicasets"]), &appsv1.ReplicaSet{}, createReplicaSetListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildReplicationControllerStores() []cache.Store {
	return b.buildStoresFunc(replicationControllerMetricFamilies, &v1.ReplicationController{}, createReplicationControllerListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildResourceQuotaStores() []cache.Store {
	return b.buildStoresFunc(resourceQuotaMetricFamilies(b.allowAnnotationsList["resourcequotas"], b.allowLabelsList["resourcequotas"]), &v1.ResourceQuota{}, createResourceQuotaListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildSecretStores() []cache.Store {
	return b.buildStoresFunc(secretMetricFamilies(b.allowAnnotationsList["secrets"], b.allowLabelsList["secrets"]), &v1.Secret{}, createSecretListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildServiceAccountStores() []cache.Store {
	return b.buildStoresFunc(serviceAccountMetricFamilies(b.allowAnnotationsList["serviceaccounts"], b.allowLabelsList["serviceaccounts"]), &v1.ServiceAccount{}, createServiceAccountListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildServiceStores() []cache.Store {
	return b.buildStoresFunc(serviceMetricFamilies(b.allowAnnotationsList["services"], b.allowLabelsList["services"]), &v1.Service{}, createServiceListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildStatefulSetStores() []cache.Store {
	return b.buildStoresFunc(statefulSetMetricFamilies(b.allowAnnotationsList["statefulsets"], b.allowLabelsList["statefulsets"]), &appsv1.StatefulSet{}, createStatefulSetListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildStorageClassStores() []cache.Store {
	return b.buildClusterScopedStores(storageClassMetricFamilies(b.allowAnnotationsList["storageclasses"], b.allowLabelsList["storageclasses"]), &storagev1.StorageClass{}, createStorageClassListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildPodStores() []cache.Store {
	return b.buildStoresFunc(podMetricFamilies(b.allowAnnotationsList["pods"], b.allowLabelsList["pods"]), &v1.Pod{}, createPodListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildCsrStores() []cache.Store {
	return b.buildClusterScopedStores(csrMetricFamilies(b.allowAnnotationsList["certificatesigningrequests"], b.allowLabelsList["certificatesigningrequests"]), &certv1.CertificateSigningRequest{}, createCSRListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildClusterTrustBundleStores() []cache.Store {
	return b.buildClusterScopedStores(clusterTrustBundleMetricFamilies(b.allowAnnotationsList["clustertrustbundles"], b.allowLabelsList["clustertrustbundles"]), &certv1.ClusterTrustBundle{}, createClusterTrustBundleListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildValidatingAdmissionPolicyStores() []cache.Store {
	return b.buildClusterScopedStores(validatingAdmissionPolicyMetricFamilies, &admissionregistrationv1.ValidatingAdmissionPolicy{}, createValidatingAdmissionPolicyListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildValidatingAdmissionPolicyBindingStores() []cache.Store {
	return b.buildClusterScopedStores(validatingAdmissionPolicyBindingMetricFamilies, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}, createValidatingAdmissionPolicyBindingListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildMutatingAdmissionPolicyStores() []cache.Store {
	return b.buildClusterScopedStores(mutatingAdmissionPolicyMetricFamilies, &admissionregistrationv1.MutatingAdmissionPolicy{}, createMutatingAdmissionPolicyListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildMutatingAdmissionPolicyBindingStores() []cache.Store {
	return b.buildClusterScopedStores(mutatingAdmissionPolicyBindingMetricFamilies, &admissionregistrationv1.MutatingAdmissionPolicyBinding{}, createMutatingAdmissionPolicyBindingListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildValidatingWebhookConfigurationStores() []cache.Store {
	return b.buildClusterScopedStores(validatingWebhookConfigurationMetricFamilies, &admissionregistrationv1.ValidatingWebhookConfiguration{}, createValidatingWebhookConfigurationListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildCSINodeStores() []cache.Store {
	return b.buildClusterScopedStores(csiNodeMetricFamilies(b.allowAnnotationsList["csinodes"], b.allowLabelsList["csinodes"]), &storagev1.CSINode{}, createCSINodeListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildVolumeAttachmentStores() []cache.Store {
	return b.buildClusterScopedStores(volumeAttachmentMetricFamilies, &storagev1.VolumeAttachment{}, createVolumeAttachmentListWatch, b.useAPIServerCache, b.objectLimit)
}

// buildVolumeAttributesClassStores returns the cluster-scoped stores for VolumeAttributesClass metrics.
func (b *Builder) buildVolumeAttributesClassStores() []cache.Store {
	return b.buildClusterScopedStores(volumeAttributesClassMetricFamilies(b.allowAnnotationsList["volumeattributesclasses"], b.allowLabelsList["volumeattributesclasses"]), &storagev1.VolumeAttributesClass{}, createVolumeAttributesClassListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildLeasesStores() []cache.Store {
	return b.buildStoresFunc(leaseMetricFamilies, &coordinationv1.Lease{}, createLeaseListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildClusterRoleStores() []cache.Store {
	return b.buildClusterScopedStores(clusterRoleMetricFamilies(b.allowAnnotationsList["clusterroles"], b.allowLabelsList["clusterroles"]), &rbacv1.ClusterRole{}, createClusterRoleListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildRoleStores() []cache.Store {
	return b.buildStoresFunc(roleMetricFamilies(b.allowAnnotationsList["roles"], b.allowLabelsList["roles"]), &rbacv1.Role{}, createRoleListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildClusterRoleBindingStores() []cache.Store {
	return b.buildClusterScopedStores(clusterRoleBindingMetricFamilies(b.allowAnnotationsList["clusterrolebindings"], b.allowLabelsList["clusterrolebindings"]), &rbacv1.ClusterRoleBinding{}, createClusterRoleBindingListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildRoleBindingStores() []cache.Store {
	return b.buildStoresFunc(roleBindingMetricFamilies(b.allowAnnotationsList["rolebindings"], b.allowLabelsList["rolebindings"]), &rbacv1.RoleBinding{}, createRoleBindingListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildIngressClassStores() []cache.Store {
	return b.buildClusterScopedStores(ingressClassMetricFamilies(b.allowAnnotationsList["ingressclasses"], b.allowLabelsList["ingressclasses"]), &networkingv1.IngressClass{}, createIngressClassListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildDeviceClassStores() []cache.Store {
	return b.buildClusterScopedStores(deviceClassMetricFamilies(b.allowAnnotationsList["deviceclasses"], b.allowLabelsList["deviceclasses"]), &resourcev1.DeviceClass{}, createDeviceClassListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildDeviceTaintRuleStores() []cache.Store {
	return b.buildClusterScopedStores(deviceTaintRuleMetricFamilies(b.allowAnnotationsList["devicetaintrules"], b.allowLabelsList["devicetaintrules"]), &resourcev1.DeviceTaintRule{}, createDeviceTaintRuleListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildResourceClaimStores() []cache.Store {
	return b.buildStoresFunc(resourceClaimMetricFamilies(b.allowAnnotationsList["resourceclaims"], b.allowLabelsList["resourceclaims"]), &resourcev1.ResourceClaim{}, createResourceClaimListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildResourceClaimTemplateStores() []cache.Store {
	return b.buildStoresFunc(resourceClaimTemplateMetricFamilies(b.allowAnnotationsList["resourceclaimtemplates"], b.allowLabelsList["resourceclaimtemplates"]), &resourcev1.ResourceClaimTemplate{}, createResourceClaimTemplateListWatch, b.useAPIServerCache, b.objectLimit)
}

func (b *Builder) buildResourceSliceStores() []cache.Store {
	return b.buildClusterScopedStores(resourceSliceMetricFamilies(b.allowAnnotationsList["resourceslices"], b.allowLabelsList["resourceslices"]), &resourcev1.ResourceSlice{}, createResourceSliceListWatch, b.useAPIServerCache, b.objectLimit)
}

// buildClusterScopedStores delegates to the configured buildStoresFunc (honouring
// any custom function injected via WithGenerateStoresFunc) while guaranteeing that
// cluster-scoped resources are watched exactly once across all namespaces.
// It achieves this by (a) wrapping listWatchFunc to always pass v1.NamespaceAll
// and (b) temporarily replacing b.namespaces with a single-entry NamespaceAll
// list so that buildStoresFunc creates only one store regardless of the
// number of namespaces the caller originally configured.
func (b *Builder) buildClusterScopedStores(
	metricFamilies []generator.FamilyGenerator,
	expectedType any,
	listWatchFunc func(kubeClient clientset.Interface, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool, objectLimit int64,
) []cache.Store {
	clusterScopedListWatch := func(kubeClient clientset.Interface, _ string, fieldSelector string) cache.ListerWatcher {
		return listWatchFunc(kubeClient, v1.NamespaceAll, fieldSelector)
	}

	originalNamespaces := b.namespaces
	b.namespaces = options.NamespaceList{v1.NamespaceAll}
	defer func() { b.namespaces = originalNamespaces }()

	return b.buildStoresFunc(metricFamilies, expectedType, clusterScopedListWatch, useAPIServerCache, objectLimit)
}

func (b *Builder) buildStores(
	metricFamilies []generator.FamilyGenerator,
	expectedType any,
	listWatchFunc func(kubeClient clientset.Interface, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool, objectLimit int64,
) []cache.Store {
	metricFamilies = generator.FilterFamilyGenerators(b.familyGeneratorFilter, metricFamilies)
	composedMetricGenFuncs := generator.ComposeMetricGenFuncs(metricFamilies)
	familyHeaders := generator.ExtractMetricFamilyHeaders(metricFamilies)
	labelSelector := b.labelSelectorForExpectedType(expectedType)

	if b.namespaces.IsAllNamespaces() {
		store := metricsstore.NewMetricsStore(
			familyHeaders,
			composedMetricGenFuncs,
			b.storeOptions(expectedType, objectLimit)...,
		)
		if b.fieldSelectorFilter != "" {
			klog.InfoS("FieldSelector is used", "fieldSelector", b.fieldSelectorFilter)
		}
		if labelSelector != "" {
			klog.InfoS("LabelSelector is used", "labelSelector", labelSelector)
		}
		listWatcher := withLabelSelector(listWatchFunc(b.kubeClient, v1.NamespaceAll, b.fieldSelectorFilter), labelSelector)
		b.startReflector(expectedType, store, listWatcher, useAPIServerCache, objectLimit, b.kubeClient)
		return []cache.Store{store}
	}

	stores := make([]cache.Store, 0, len(b.namespaces))
	for _, ns := range b.namespaces {
		store := metricsstore.NewMetricsStore(
			familyHeaders,
			composedMetricGenFuncs,
			b.storeOptions(expectedType, objectLimit)...,
		)
		if b.fieldSelectorFilter != "" {
			klog.InfoS("FieldSelector is used", "fieldSelector", b.fieldSelectorFilter)
		}
		if labelSelector != "" {
			klog.InfoS("LabelSelector is used", "labelSelector", labelSelector)
		}
		listWatcher := withLabelSelector(listWatchFunc(b.kubeClient, ns, b.fieldSelectorFilter), labelSelector)
		b.startReflector(expectedType, store, listWatcher, useAPIServerCache, objectLimit, b.kubeClient)
		stores = append(stores, store)
	}

	return stores
}

// TODO(Garrybest): Merge `buildStores` and `buildCustomResourceStores`
func (b *Builder) buildCustomResourceStores(resourceName string,
	metricFamilies []generator.FamilyGenerator,
	expectedType any,
	listWatchFunc func(customResourceClient any, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool, objectLimit int64,
) []cache.Store {
	metricFamilies = generator.FilterFamilyGenerators(b.familyGeneratorFilter, metricFamilies)
	composedMetricGenFuncs := generator.ComposeMetricGenFuncs(metricFamilies)

	familyHeaders := generator.ExtractMetricFamilyHeaders(metricFamilies)

	gvr, err := util.GVRFromType(resourceName, expectedType)
	if err != nil {
		klog.ErrorS(err, "Failed to get GVR from type", "resourceName", resourceName, "expectedType", expectedType)
	}
	var gvrString string
	if gvr != nil {
		gvrString = gvr.String()
	} else {
		gvrString = resourceName
	}
	customResourceClient, ok := b.customResourceClients[gvrString]
	if !ok {
		klog.InfoS("Custom resource client does not exist", "resourceName", resourceName)
		return []cache.Store{}
	}

	if b.namespaces.IsAllNamespaces() {
		store := metricsstore.NewMetricsStore(
			familyHeaders,
			composedMetricGenFuncs,
			b.storeOptions(expectedType, objectLimit)...,
		)
		if b.fieldSelectorFilter != "" {
			klog.InfoS("FieldSelector is used", "fieldSelector", b.fieldSelectorFilter)
		}
		listWatcher := listWatchFunc(customResourceClient, v1.NamespaceAll, b.fieldSelectorFilter)
		b.startReflector(expectedType, store, listWatcher, useAPIServerCache, objectLimit, customResourceClient)
		return []cache.Store{store}
	}

	stores := make([]cache.Store, 0, len(b.namespaces))
	for _, ns := range b.namespaces {
		store := metricsstore.NewMetricsStore(
			familyHeaders,
			composedMetricGenFuncs,
			b.storeOptions(expectedType, objectLimit)...,
		)
		klog.InfoS("FieldSelector is used", "fieldSelector", b.fieldSelectorFilter)
		listWatcher := listWatchFunc(customResourceClient, ns, b.fieldSelectorFilter)
		b.startReflector(expectedType, store, listWatcher, useAPIServerCache, objectLimit, customResourceClient)
		stores = append(stores, store)
	}

	return stores
}

func newCRReflectorStopCh(ctx context.Context, gvkStopCh chan struct{}) chan struct{} {
	stopCh := make(chan struct{})
	go func() {
		defer close(stopCh)
		select {
		case <-gvkStopCh:
		case <-ctx.Done():
		}
	}()
	return stopCh
}

// storeOptions returns the options of a store the builder creates.
func (b *Builder) storeOptions(expectedType any, objectLimit int64) []metricsstore.Option {
	opts := []metricsstore.Option{b.objectLimitOption(expectedType, objectLimit)}
	if b.memoryReleaser != nil {
		// Bound here rather than read in the hook: a ConfigureStore callback
		// can apply WithReleaseMemoryAfterInitialSync again, replacing the
		// releaser while this store relists.
		schedule := b.memoryReleaser.schedule
		// Only the initial sync: a store whose watch keeps failing relists
		// every few seconds, and would force a GC each time.
		var once sync.Once
		opts = append(opts, metricsstore.WithReplaceHook(func() { once.Do(schedule) }))
	}
	return opts
}

// objectLimitOption limits the number of objects a store keeps and counts the
// add/update events it drops once the limit is reached.
func (b *Builder) objectLimitOption(expectedType any, objectLimit int64) metricsstore.Option {
	if b.listWatchMetrics == nil {
		return metricsstore.WithObjectLimit(objectLimit, nil)
	}
	dropped := b.listWatchMetrics.ObjectsDropped
	resource := reflect.TypeOf(expectedType).String()
	// Look the counter up on the first drop rather than here, so that a store
	// that never drops an object does not export a zero series.
	var counter prometheus.Counter
	var once sync.Once
	return metricsstore.WithObjectLimit(objectLimit, func() {
		once.Do(func() { counter = dropped.WithLabelValues(resource) })
		counter.Inc()
	})
}

// startReflector starts a Kubernetes client-go reflector with the given
// listWatcher and registers it with the given store.
func (b *Builder) startReflector(
	expectedType any,
	store cache.Store,
	listWatcher cache.ListerWatcher,
	useAPIServerCache bool,
	objectLimit int64,
	client any,
) {
	instrumentedListWatch := watch.NewInstrumentedListerWatcher(listWatcher, b.listWatchMetrics, reflect.TypeOf(expectedType).String(), useAPIServerCache, objectLimit, client)
	reflector := cache.NewReflectorWithOptions(sharding.NewShardedListWatch(b.shard, b.totalShards, instrumentedListWatch), expectedType, store, cache.ReflectorOptions{ResyncPeriod: 0})
	if cr, ok := expectedType.(*unstructured.Unstructured); ok {
		gvkStopCh := b.GetGVKStopChan(cr.GroupVersionKind().String())
		go reflector.Run(newCRReflectorStopCh(b.ctx, gvkStopCh))
	} else {
		go reflector.Run(b.ctx.Done())
	}
}

// cacheStoresToMetricStores converts []cache.Store into []*metricsstore.MetricsStore
func cacheStoresToMetricStores(cStores []cache.Store) []*metricsstore.MetricsStore {
	mStores := make([]*metricsstore.MetricsStore, 0, len(cStores))
	for _, store := range cStores {
		mStores = append(mStores, store.(*metricsstore.MetricsStore))
	}

	return mStores
}

func (b *Builder) labelSelectorForExpectedType(expectedType any) string {
	if len(b.labelSelectorFilters) == 0 {
		return ""
	}

	t := reflect.TypeOf(expectedType)
	if t == nil {
		return ""
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	resource, _ := meta.UnsafeGuessKindToResource(schema.GroupVersionKind{Kind: t.Name()})
	return b.labelSelectorFilters[resource.Resource]
}
