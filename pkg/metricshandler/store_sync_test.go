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

package metricshandler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"k8s.io/kube-state-metrics/v2/internal/store"
	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/builder"
	ksmtypes "k8s.io/kube-state-metrics/v2/pkg/builder/types"
	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	"k8s.io/kube-state-metrics/v2/pkg/metric"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/optin"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

func TestRealBuilder_StartupServesSyncedStoresWhileForbiddenStoreRecovers(t *testing.T) {
	pod := samplePod("original")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		UID: "secret", Namespace: "default", Name: "recovered",
	}}
	kubeClient := fake.NewSimpleClientset(pod, secret)
	var forbidden atomic.Bool
	forbidden.Store(true)
	var podLists atomic.Int32
	kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		podLists.Add(1)
		return false, nil, nil
	})
	kubeClient.PrependReactor("list", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		if forbidden.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", fmt.Errorf("forbidden"))
		}
		return false, nil, nil
	})

	opts := options.NewOptions()
	opts.StoreSyncTimeout = time.Second
	handler := newRealHandler(t, kubeClient, []string{"pods", "secrets"}, opts)
	handler.BuildWriters(t.Context())

	if !handler.Ready() {
		t.Fatal("expected readiness with a synced pod store")
	}
	body := scrape(t, handler)
	if !strings.Contains(body, "kube_pod_info") || !strings.Contains(body, "original") {
		t.Fatal("expected pod metrics while secret listing is forbidden")
	}
	if strings.Contains(body, "kube_secret_info") {
		t.Fatal("expected the unsynced secret store to be omitted")
	}

	forbidden.Store(false)
	waitUntil(t, 20*time.Second, func() bool {
		body := scrape(t, handler)
		return strings.Contains(body, "kube_secret_info") && strings.Contains(body, "recovered")
	}, "expected the original secret reflector to recover")
	if got := podLists.Load(); got != 1 {
		t.Fatalf("expected one pod LIST while the secret store recovered, got %d", got)
	}
}

func TestRealBuilder_SoleSlowStoreCompletesAfterStartupTimeout(t *testing.T) {
	client := fake.NewSimpleClientset(samplePod("slow"))
	started := make(chan struct{})
	release := make(chan struct{})
	var listCount atomic.Int32
	var releaseOnce sync.Once
	releaseList := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseList()
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if listCount.Add(1) == 1 {
			close(started)
		}
		<-release
		return false, nil, nil
	})

	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	handler := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(handler.Close)
	done := make(chan struct{})
	go func() {
		handler.BuildWriters(t.Context())
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("initial LIST did not start")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("BuildWriters did not return at the end of the sync window")
	}
	if handler.Ready() {
		t.Fatal("handler reported ready before the only store synced")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("metrics before sync: got status %d, want 503", rec.Code)
	}

	releaseList()
	waitUntil(t, 2*time.Second, handler.Ready, "slow store did not become ready")
	if got := scrape(t, handler); !strings.Contains(got, `pod="slow"`) {
		t.Fatal("scrape did not include metrics from the slow store")
	}
	if got := listCount.Load(); got != 1 {
		t.Fatalf("expected a single LIST through startup, got %d", got)
	}
}

func TestRealBuilder_StartupCanPublishNewlyEnabledStore(t *testing.T) {
	for _, tt := range []struct {
		name             string
		initialResources []string
		initiallyReady   bool
	}{
		{name: "unready store", initialResources: []string{"pods"}},
		{name: "empty generation", initiallyReady: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				UID: "service", Namespace: "default", Name: "healthy",
			}}
			client := fake.NewSimpleClientset(service)
			client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("forbidden"))
			})
			var serviceLists atomic.Int32
			client.PrependReactor("list", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
				serviceLists.Add(1)
				return false, nil, nil
			})

			opts := options.NewOptions()
			opts.StoreSyncTimeout = 300 * time.Millisecond
			handler := newRealHandler(t, client, tt.initialResources, opts)
			t.Cleanup(handler.Close)
			handler.BuildWriters(t.Context())
			if got := handler.Ready(); got != tt.initiallyReady {
				t.Fatalf("initial readiness = %t, want %t", got, tt.initiallyReady)
			}

			if err := handler.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
				return b.WithEnabledResources([]string{"pods", "services"})
			}); err != nil {
				t.Fatal(err)
			}
			if serviceLists.Load() == 0 {
				t.Fatal("the newly enabled store did not list")
			}
			if !handler.Ready() {
				t.Fatal("handler stayed unready after the newly enabled store synced")
			}
			if got := scrape(t, handler); !strings.Contains(got, `service="healthy"`) {
				t.Fatal("scrape did not include the newly enabled store")
			}
		})
	}
}

func TestRealBuilder_SlowReplacementKeepsServingUntilList(t *testing.T) {
	kubeClient := fake.NewSimpleClientset(samplePod("original"))
	var block atomic.Bool
	var once sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if !block.Load() {
			return false, nil, nil
		}
		once.Do(func() { close(entered) })
		<-release
		return false, nil, nil
	})

	opts := options.NewOptions()
	opts.StoreSyncTimeout = 30 * time.Second
	handler := newRealHandler(t, kubeClient, []string{"pods"}, opts)
	handler.BuildWriters(t.Context())
	waitUntil(t, 5*time.Second, handler.Ready, "initial generation did not become ready")

	installed := writerIdentity(handler)
	body := scrape(t, handler)
	if !strings.Contains(body, "original") {
		t.Fatalf("expected the installed generation to serve the original pod, got:\n%s", body)
	}

	block.Store(true)
	goBuildWriters(t.Context(), handler)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement list did not block")
	}

	if got := writerIdentity(handler); got != installed {
		t.Fatalf("replacement swapped before its list finished: was %s now %s", installed, got)
	}
	body = scrape(t, handler)
	if !strings.Contains(body, "original") {
		t.Fatalf("expected the installed generation to keep serving during the blocked list, got:\n%s", body)
	}

	releaseOnce.Do(func() { close(release) })
	waitUntil(t, 5*time.Second, func() bool {
		return writerIdentity(handler) != installed
	}, "replacement was not installed after its list finished")
}

func TestRealBuilder_CanceledSyncKeepsServing(t *testing.T) {
	pod := samplePod("original")
	kubeClient := fake.NewSimpleClientset(pod)
	var block atomic.Bool
	var once sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if !block.Load() {
			return false, nil, nil
		}
		once.Do(func() { close(entered) })
		<-release
		return false, nil, nil
	})

	opts := options.NewOptions()
	opts.StoreSyncTimeout = 30 * time.Second
	handler := newRealHandler(t, kubeClient, []string{"pods"}, opts)
	handler.BuildWriters(t.Context())
	waitUntil(t, 5*time.Second, handler.Ready, "initial generation was not installed")
	installed := writerIdentity(handler)

	block.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	goBuildWriters(ctx, handler)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement list did not block")
	}
	cancel()
	waitForRebuildIdle(t, handler)
	if got := writerIdentity(handler); got != installed {
		t.Fatalf("canceled candidate replaced the serving generation: %s", got)
	}
}

func TestRealBuilder_StalledWarmGenerationInstallsBeforePendingRebuild(t *testing.T) {
	pod := samplePod("original")
	kubeClient := fake.NewSimpleClientset(pod)
	var block atomic.Bool
	var once sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if !block.Load() {
			return false, nil, nil
		}
		once.Do(func() { close(entered) })
		<-release
		return false, nil, nil
	})

	opts := options.NewOptions()
	opts.StoreSyncTimeout = 30 * time.Second
	handler := newRealHandler(t, kubeClient, []string{"pods"}, opts)
	handler.BuildWriters(t.Context())
	waitUntil(t, 5*time.Second, handler.Ready, "initial generation was not installed")
	installed := writerIdentity(handler)

	block.Store(true)
	goBuildWriters(t.Context(), handler)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first warm rebuild did not block on list")
	}
	goBuildWriters(t.Context(), handler)
	if got := writerIdentity(handler); got != installed {
		t.Fatalf("stalled warm generation was discarded before sync finished: %s", got)
	}
	releaseOnce.Do(func() { close(release) })
	waitUntil(t, 5*time.Second, func() bool {
		return writerIdentity(handler) != installed
	}, "warm generation was not installed after its list finished")
}

func newRealHandler(t *testing.T, kubeClient *fake.Clientset, resources []string, opts *options.Options) *MetricsHandler {
	t.Helper()
	builder := store.NewBuilder()
	builder.WithMetrics(prometheus.NewRegistry())
	if err := builder.WithEnabledResources(resources); err != nil {
		t.Fatal(err)
	}
	builder.WithKubeClient(kubeClient)
	builder.WithNamespaces(options.DefaultNamespaces)
	builder.WithSharding(0, 1)
	builder.WithGenerateStoresFunc(builder.DefaultGenerateStoresFunc())

	allowDeny, err := allowdenylist.New(map[string]struct{}{}, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	optIn, err := optin.NewMetricFamilyFilter(map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	builder.WithFamilyGeneratorFilter(generator.NewCompositeFamilyGeneratorFilter(allowDeny, optIn))
	if err := builder.WithAllowLabels(map[string][]string{}); err != nil {
		t.Fatal(err)
	}

	return New(opts, kubeClient, builder, false)
}

func samplePod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID("uid-" + name),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Image: "img"}},
		},
	}
}

func writerIdentity(h *MetricsHandler) string {
	h.mtx.RLock()
	defer h.mtx.RUnlock()
	if len(h.metricsWriters) == 0 {
		return ""
	}
	return fmt.Sprintf("%p", h.metricsWriters[0])
}

func scrape(t *testing.T, h *MetricsHandler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 from an installed generation, got %d", rec.Code)
	}
	return rec.Body.String()
}

func waitUntil(t *testing.T, timeout time.Duration, done func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRealBuilder_ReshardWithUnavailableResource(t *testing.T) {
	for _, initiallyDenied := range []bool{true, false} {
		t.Run(fmt.Sprintf("deniedAtStartup=%t", initiallyDenied), func(t *testing.T) {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "default", UID: "config"}}
			client := fake.NewSimpleClientset(cm)
			for i := 0; i < 32; i++ {
				if err := client.Tracker().Add(samplePod(fmt.Sprintf("pod-%d", i))); err != nil {
					t.Fatal(err)
				}
			}
			var denied atomic.Bool
			denied.Store(initiallyDenied)
			var podLists atomic.Int32
			client.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
				if denied.Load() {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", fmt.Errorf("forbidden"))
				}
				return false, nil, nil
			})
			client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				podLists.Add(1)
				return false, nil, nil
			})
			opts := options.NewOptions()
			opts.StoreSyncTimeout = 150 * time.Millisecond
			h := newRealHandler(t, client, []string{"configmaps", "pods"}, opts)
			t.Cleanup(h.Close)
			h.BuildWriters(t.Context())
			if got := strings.Count(scrape(t, h), "kube_pod_info{"); got != 32 {
				t.Fatalf("initial pods = %d", got)
			}
			h.mtx.RLock()
			original := h.metricsWriters[0]
			h.mtx.RUnlock()
			denied.Store(true)
			h.ConfigureShardingAsync(t.Context(), 0, 2)
			waitUntil(t, 3*time.Second, func() bool {
				n := strings.Count(scrape(t, h), "kube_pod_info{")
				return n > 0 && n < 32
			}, "unreadable configmaps blocked pod reshard")
			if !initiallyDenied && !strings.Contains(scrape(t, h), "kube_configmap_info{") {
				t.Fatal("lost previously served configmap")
			}
			denied.Store(false)
			waitUntil(t, 10*time.Second, func() bool {
				h.mtx.RLock()
				defer h.mtx.RUnlock()
				return h.metricsWriters[0] != original && h.metricsWriters[:1].HasSyncedStores()
			}, "configmap never recovered")
			if got := podLists.Load(); got != 2 {
				t.Fatalf("healthy pod LISTs = %d, want startup and reshard only", got)
			}
		})
	}
}

func TestRealBuilder_WarmHandoffRetiresOldWatches(t *testing.T) {
	client := fake.NewSimpleClientset(samplePod("original"))
	watches := make(chan *watch.RaceFreeFakeWatcher, 8)
	client.PrependWatchReactor("*", func(clienttesting.Action) (bool, watch.Interface, error) {
		w := watch.NewRaceFreeFake()
		watches <- w
		return true, w, nil
	})
	h := newRealHandler(t, client, []string{"configmaps", "pods", "services"}, options.NewOptions())
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	next := func() *watch.RaceFreeFakeWatcher {
		select {
		case w := <-watches:
			return w
		case <-time.After(2 * time.Second):
			t.Fatal("watch did not start")
			return nil
		}
	}
	old := []*watch.RaceFreeFakeWatcher{next(), next(), next()}
	h.BuildWriters(t.Context())
	current := []*watch.RaceFreeFakeWatcher{next(), next(), next()}
	for _, w := range old {
		waitUntil(t, time.Second, w.IsStopped, "old watch still running")
	}
	for _, w := range current {
		if w.IsStopped() {
			t.Fatal("replacement watch stopped early")
		}
	}
	h.Close()
	for _, w := range current {
		waitUntil(t, time.Second, w.IsStopped, "replacement watch leaked")
	}
}

func TestRealBuilder_IndependentCancellationPreservesServingWatches(t *testing.T) {
	client := fake.NewSimpleClientset(samplePod("original"))
	watches := make(chan *watch.RaceFreeFakeWatcher, 2)
	client.PrependWatchReactor("pods", func(clienttesting.Action) (bool, watch.Interface, error) {
		w := watch.NewRaceFreeFake()
		watches <- w
		return true, w, nil
	})
	var denied atomic.Bool
	client.PrependReactor("list", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		if denied.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", fmt.Errorf("forbidden"))
		}
		return false, nil, nil
	})
	h := newRealHandler(t, client, []string{"pods", "secrets"}, options.NewOptions())
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	next := func() *watch.RaceFreeFakeWatcher {
		select {
		case w := <-watches:
			return w
		case <-time.After(2 * time.Second):
			t.Fatal("watch did not start")
			return nil
		}
	}
	old := next()
	denied.Store(true)
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.BuildWritersAsync(owner)
	replacement := next()
	cancel()
	waitForRebuildIdle(t, h)
	waitUntil(t, time.Second, replacement.IsStopped, "abandoned watch still running")
	if old.IsStopped() {
		t.Fatal("independent rebuild retired the serving watch")
	}
	old.Add(samplePod("fresh"))
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "fresh") }, "serving metrics froze after caller cancellation")
}

func TestRealBuilder_ReshardWithForbiddenNamespace(t *testing.T) {
	for _, deniedAtStartup := range []bool{true, false} {
		t.Run(fmt.Sprintf("deniedAtStartup=%t", deniedAtStartup), func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, ns := range []string{"healthy", "restricted"} {
				for i := 0; i < 32; i++ {
					pod := samplePod(fmt.Sprintf("%s-%d", ns, i))
					pod.Namespace = ns
					if err := client.Tracker().Add(pod); err != nil {
						t.Fatal(err)
					}
				}
			}
			var denied atomic.Bool
			denied.Store(deniedAtStartup)
			var lists atomic.Int32
			client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() == "healthy" {
					lists.Add(1)
				} else if denied.Load() {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("forbidden"))
				}
				return false, nil, nil
			})
			opts := options.NewOptions()
			opts.StoreSyncTimeout = 150 * time.Millisecond
			h := newRealHandler(t, client, []string{"pods"}, opts)
			h.storeBuilder.WithNamespaces(options.NamespaceList{"restricted", "healthy"})
			t.Cleanup(h.Close)
			h.BuildWriters(t.Context())
			count := func(ns string) int {
				n := 0
				for line := range strings.SplitSeq(scrape(t, h), "\n") {
					if strings.HasPrefix(line, "kube_pod_info{") && strings.Contains(line, "namespace=\""+ns+"\"") {
						n++
					}
				}
				return n
			}
			if count("healthy") != 32 {
				t.Fatal("missing initial pod metrics")
			}
			denied.Store(true)
			h.ConfigureShardingAsync(t.Context(), 0, 2)
			waitUntil(t, 3*time.Second, func() bool { n := count("healthy"); return n > 0 && n < 32 }, "healthy namespace stayed on old shard")
			if !deniedAtStartup && count("restricted") != 32 {
				t.Fatal("lost the previously serving namespace")
			}
			denied.Store(false)
			waitUntil(t, 10*time.Second, func() bool { n := count("restricted"); return n > 0 && n < 32 }, "restricted namespace did not recover")
			if got := lists.Load(); got != 2 {
				t.Fatalf("healthy namespace listed %d times, want startup and reshard only", got)
			}
			if strings.Count(scrape(t, h), "# HELP kube_pod_info ") != 1 {
				t.Fatal("expected one header for both namespaces")
			}
		})
	}
}

type overridingBuilder struct{ *builder.Builder }

func (b *overridingBuilder) Build() metricsstore.MetricsWriterList { return writerList("custom") }

func TestEmbeddedBuilderHonorsBuildOverride(t *testing.T) {
	b := &overridingBuilder{builder.NewBuilder()}
	h := New(options.NewOptions(), nil, b, false)
	t.Cleanup(h.Close)
	for range 2 {
		h.BuildWriters(t.Context())
		if got := installedNames(h); len(got) != 1 || got[0] != "custom" {
			t.Fatalf("custom Build bypassed: %v", got)
		}
	}
}

type removedCRFactory struct{ customresource.RegistryFactory }

var removedGVK = schema.GroupVersionKind{Group: "deleted.example.org", Version: "v1", Kind: "Foo"}

func (removedCRFactory) Name() string { return "foos" }
func (removedCRFactory) ExpectedType() any {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(removedGVK)
	return u
}
func (removedCRFactory) MetricFamilyGenerators() []generator.FamilyGenerator {
	return []generator.FamilyGenerator{{Name: "kube_deleted_cr", Help: "test", Type: metric.Gauge, GenerateFunc: func(any) *metric.Family {
		return &metric.Family{Metrics: []*metric.Metric{{Value: 1}}}
	}}}
}
func (removedCRFactory) ListWatchWithContext(context.Context, any, string, string) cache.ListerWatcher {
	return &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(removedGVK)
		u.SetName("stale")
		u.SetUID("stale")
		rv := &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*u}}
		rv.SetResourceVersion("1")
		return rv, nil
	}, WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		if opts.SendInitialEvents != nil && *opts.SendInitialEvents {
			return nil, apierrors.NewBadRequest("no watchlist")
		}
		return watch.NewRaceFreeFake(), nil
	}}
}

func TestRealBuilder_RemovedCRReusesLivePodWatch(t *testing.T) {
	client := fake.NewSimpleClientset(samplePod("existing"))
	var lists atomic.Int32
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		lists.Add(1)
		return false, nil, nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 1500 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	b := h.storeBuilder.(*store.Builder)
	const resourceName = "deleted.example.org/v1, Resource=foos"
	stopped := make(chan struct{})
	b.GetGVKStopChan = func(string) chan struct{} { return stopped }
	b.WithGenerateCustomResourceStoresFunc(b.DefaultGenerateCustomResourceStoresFunc())
	b.WithCustomResourceStoreFactories(removedCRFactory{})
	b.WithCustomResourceClients(map[string]any{resourceName: struct{}{}})
	if err := b.ReplaceEnabledCustomResources([]string{resourceName}); err != nil {
		t.Fatal(err)
	}
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "kube_deleted_cr") {
		t.Fatal("CR metrics did not start")
	}
	close(stopped)
	if err := h.ConfigureStoreAsync(t.Context(), func(b ksmtypes.BuilderInterface) error {
		return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources(nil)
	}); err != nil {
		t.Fatal(err)
	}
	waitForRebuildIdle(t, h)
	if strings.Contains(scrape(t, h), "kube_deleted_cr") {
		t.Fatal("deleted CR still contributes metrics")
	}
	if _, err := client.CoreV1().Pods("default").Create(t.Context(), samplePod("after"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "after") }, "reused watch stopped updating")
	if lists.Load() != 1 {
		t.Fatalf("unrelated CRD removal triggered another pod LIST: %d", lists.Load())
	}
}

func TestRealBuilder_DeniedAllNamespaceUpdateKeepsServingScopedWriters(t *testing.T) {
	pod := samplePod("existing")
	pod.Namespace = "good"
	extra := samplePod("other-pod")
	extra.Namespace = "other"
	client := fake.NewSimpleClientset(pod, extra)
	var authorized atomic.Bool
	var attempts atomic.Int32
	client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "" && !authorized.Load() {
			attempts.Add(1)
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("cluster scope forbidden"))
		}
		return false, nil, nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"good"})
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "existing") {
		t.Fatal("initial metrics missing")
	}
	if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithNamespaces(options.DefaultNamespaces)
		return onlyPodInfo(b)
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { return attempts.Load() >= 2 }, "denied all-namespace watch was not retried")
	if !h.Ready() || !strings.Contains(scrape(t, h), "existing") {
		t.Fatalf("a forbidden all-namespace replacement removed the healthy scoped watch; ready=%v", h.Ready())
	}
	if strings.Contains(scrape(t, h), "kube_pod_status_phase") {
		t.Fatal("retained scoped watch exposed a removed family")
	}
	authorized.Store(true)
	waitUntil(t, 3*time.Second, func() bool { return strings.Contains(scrape(t, h), "other-pod") }, "new scope did not recover")
}

func TestRealBuilder_NativeBuilderPreservesWholeResourceGeneratorCallback(t *testing.T) {
	c := fake.NewSimpleClientset()
	h := newRealHandler(t, c, []string{"pods"}, options.NewOptions())
	t.Cleanup(h.Close)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"first", "second"})
	var calls int
	h.storeBuilder.WithGenerateStoresFunc(func(_ []generator.FamilyGenerator, _ any, _ func(clientset.Interface, string, string) cache.ListerWatcher, _ bool, _ int64) []cache.Store {
		calls++
		s := metricsstore.NewMetricsStore([]string{"# HELP kube_custom_once sample\n# TYPE kube_custom_once gauge\n"}, func(any) []metric.FamilyInterface {
			return []metric.FamilyInterface{&metric.Family{Name: "kube_custom_once", Type: metric.Gauge, Metrics: []*metric.Metric{{Value: 1}}}}
		})
		if err := s.Replace([]any{samplePod("existing")}, "1"); err != nil {
			t.Error(err)
		}
		return []cache.Store{s}
	})
	h.BuildWriters(t.Context())
	body := scrape(t, h)
	if got := strings.Count(body, "kube_custom_once 1"); got != 1 {
		t.Fatalf("whole-resource generator called %d times and duplicated samples (%d): %s", calls, got, body)
	}
}

func TestRealBuilder_UnreadyScopeAllowsServingNamespace(t *testing.T) {
	client := fake.NewSimpleClientset(samplePod("visible"))
	client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != "default" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("forbidden"))
		}
		return false, nil, nil
	})
	var nodeLists atomic.Int32
	client.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		nodeLists.Add(1)
		return false, nil, nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 150 * time.Millisecond
	h := newRealHandler(t, client, []string{"nodes", "pods"}, opts)
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	if !h.Ready() || strings.Contains(scrape(t, h), "visible") {
		t.Fatal("expected only nodes to have synced")
	}
	if err := h.ConfigureStoreAsync(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithNamespaces(options.NamespaceList{"default", "forbidden"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool { return strings.Contains(scrape(t, h), "visible") }, "old unready scope blocked readable pods")
	if got := nodeLists.Load(); got != 2 {
		t.Fatalf("cluster-scoped node LISTs = %d, want one per build", got)
	}
}

func TestRealBuilder_RejectedConfigurationDoesNotLeak(t *testing.T) {
	for _, rejected := range []bool{true, false} {
		t.Run(fmt.Sprintf("error=%t", rejected), func(t *testing.T) {
			other := samplePod("unrequested")
			other.Namespace = "other"
			c := fake.NewSimpleClientset(samplePod("requested"), other)
			var count atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			c.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
				if count.Add(1) == 2 {
					close(entered)
					<-release
				}
				return false, nil, nil
			})
			h := newRealHandler(t, c, []string{"configmaps", "pods"}, options.NewOptions())
			h.storeBuilder.WithNamespaces(options.NamespaceList{"default"})
			defer h.Close()
			h.BuildWriters(t.Context())
			if strings.Contains(scrape(t, h), "unrequested") {
				t.Fatal("bad initial selection")
			}
			h.BuildWritersAsync(t.Context())
			select {
			case <-entered:
			case <-time.After(time.Second):
				close(release)
				t.Fatal("didn't enter")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := h.ConfigureStoreAsync(ctx, func(b ksmtypes.BuilderInterface) error {
				b.WithNamespaces(options.NamespaceList{"other"})
				if rejected {
					return fmt.Errorf("reject change")
				}
				cancel()
				return nil
			})
			close(release)
			waitForRebuildIdle(t, h)
			if (err != nil) != rejected {
				t.Fatalf("unexpected configuration result: %v", err)
			}
			if strings.Contains(scrape(t, h), "unrequested") {
				t.Errorf("canceled callback leaked into rolling rebuild; rev=%d, err=%v", h.configRevision.Load(), err)
			}
		})
	}
}

func TestRealBuilder_CustomStoreOnTimeout(t *testing.T) {
	c := fake.NewSimpleClientset()
	c.PrependReactor("list", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "", fmt.Errorf("forbidden"))
	})
	resources := []string{"pods", "secrets"}
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 150 * time.Millisecond
	h := newRealHandler(t, c, resources, opts)
	defer h.Close()
	d := h.storeBuilder.DefaultGenerateStoresFunc()
	h.storeBuilder.WithGenerateStoresFunc(func(g []generator.FamilyGenerator, typ any, lw func(clientset.Interface, string, string) cache.ListerWatcher, cacheAPI bool, lim int64) []cache.Store {
		if _, ok := typ.(*corev1.Pod); !ok {
			return d(g, typ, lw, cacheAPI, lim)
		}
		s := metricsstore.NewMetricsStore([]string{"# HELP kube_custom_once test\n# TYPE kube_custom_once gauge\n"}, func(any) []metric.FamilyInterface {
			return []metric.FamilyInterface{&metric.Family{Name: "kube_custom_once", Type: metric.Gauge, Metrics: []*metric.Metric{{Value: 1}}}}
		})
		if err := s.Add(samplePod("known")); err != nil {
			t.Error(err)
		}
		return []cache.Store{s}
	})
	h.BuildWriters(t.Context())
	if !h.Ready() || !strings.Contains(scrape(t, h), "kube_custom_once 1") {
		t.Errorf("custom store missing with resources=%v ready=%v", resources, h.Ready())
	}
}

func TestRealBuilder_NarrowNamespaceScopeDoesNotServeRemovedNamespaces(t *testing.T) {
	testNarrowNamespaceScope(t, false, false)
}

func TestRealBuilder_ExplicitNamespaceAndFamilyChange(t *testing.T) {
	testNarrowNamespaceScope(t, true, false)
}

func TestRealBuilder_IndependentNarrowingWithServingNodes(t *testing.T) {
	testNarrowNamespaceScope(t, false, true)
}

func testNarrowNamespaceScope(t *testing.T, changeFamilies, independent bool) {
	t.Helper()
	allowed := samplePod("allowed-pod")
	allowed.Namespace = "allowed"
	excluded := samplePod("explicitly-excluded-pod")
	excluded.Namespace = "excluded"
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unaffected-node", UID: "node"}}
	client := fake.NewSimpleClientset(allowed, excluded, node)
	resources := []string{"pods"}
	owner := t.Context()
	var cancel context.CancelFunc
	if independent {
		resources = append(resources, "nodes")
		owner, cancel = context.WithCancel(owner)
		defer cancel()
	}
	var allowedLists atomic.Int32
	client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		switch action.GetNamespace() {
		case "forbidden":
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("forbidden"))
		case "allowed":
			allowedLists.Add(1)
		}
		return false, nil, nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, resources, opts)
	t.Cleanup(h.Close)
	if changeFamilies {
		h.storeBuilder.WithNamespaces(options.NamespaceList{"allowed", "excluded"})
	}
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "explicitly-excluded-pod") {
		t.Fatal("excluded pod missing from initial scrape")
	}
	if err := h.ConfigureStoreAsync(owner, func(b ksmtypes.BuilderInterface) error {
		if changeFamilies {
			if err := onlyPodInfo(b); err != nil {
				return err
			}
		}
		b.WithNamespaces(options.NamespaceList{"allowed", "forbidden"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return allowedLists.Load() > 0 && h.Ready() && strings.Contains(scrape(t, h), "allowed-pod")
	}, "allowed namespace never became ready")
	body := scrape(t, h)
	if strings.Contains(body, "explicitly-excluded-pod") {
		t.Fatalf("excluded pod is still exposed after %d healthy LISTs and repeated scope narrowing timeouts", allowedLists.Load())
	}
	if changeFamilies && strings.Contains(body, "kube_pod_status_phase") {
		t.Fatal("old family filter still serving")
	}
	if !strings.Contains(body, "allowed-pod") {
		t.Fatal("healthy desired namespace also lost")
	}
	if independent {
		if !strings.Contains(body, "unaffected-node") {
			t.Fatal("lost serving node")
		}
		cancel()
		waitForRebuildIdle(t, h)
		waitUntil(t, time.Second, func() bool {
			body := scrape(t, h)
			return strings.Contains(body, "unaffected-node") && !strings.Contains(body, "allowed-pod") && !strings.Contains(body, "explicitly-excluded-pod")
		}, "canceled child left stale metrics or stopped nodes")
	}
}

type delayedResource struct {
	removedCRFactory
	builds atomic.Int32
	list   func(context.Context, int32)
}

func (f *delayedResource) MetricFamilyGenerators() []generator.FamilyGenerator {
	return []generator.FamilyGenerator{{Name: "kube_probe", Help: "test", Type: metric.Gauge, GenerateFunc: func(o any) *metric.Family {
		return &metric.Family{Metrics: []*metric.Metric{{LabelKeys: []string{"source"}, LabelValues: []string{o.(*unstructured.Unstructured).GetName()}, Value: 1}}}
	}}}
}

func (f *delayedResource) ListWatchWithContext(ctx context.Context, c any, ns, s string) cache.ListerWatcher {
	n := f.builds.Add(1)
	w := f.removedCRFactory.ListWatchWithContext(ctx, c, ns, s).(*cache.ListWatch)
	orig := w.ListWithContextFunc
	w.ListWithContextFunc = func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
		f.list(ctx, n)
		o, err := orig(ctx, opts)
		o.(*unstructured.UnstructuredList).Items[0].SetName(fmt.Sprintf("gen%d", n))
		return o, err
	}
	return w
}

func newDelayedHandler(t *testing.T, f *delayedResource, withPods bool) *MetricsHandler {
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	var resources []string
	if withPods {
		resources = []string{"pods"}
	}
	h := newRealHandler(t, fake.NewSimpleClientset(samplePod("anchor")), resources, opts)
	t.Cleanup(h.Close)
	b := h.storeBuilder.(*store.Builder)
	const name = "deleted.example.org/v1, Resource=foos"
	b.WithGenerateCustomResourceStoresFunc(b.DefaultGenerateCustomResourceStoresFunc())
	b.WithCustomResourceStoreFactories(f)
	b.WithCustomResourceClients(map[string]any{name: struct{}{}})
	if err := b.ReplaceEnabledCustomResources([]string{name}); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRealBuilder_LateListAfterPublication(t *testing.T) {
	for _, delayed := range []int32{1, 2} {
		t.Run(fmt.Sprint(delayed), func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			owner := make(chan context.Context, 1)
			finished := make(chan struct{}, 1)
			f := &delayedResource{list: func(ctx context.Context, n int32) {
				if n == delayed {
					owner <- ctx
					<-release
					finished <- struct{}{}
				}
			}}
			h := newDelayedHandler(t, f, true)
			for i := int32(1); i <= delayed; i++ {
				h.BuildWriters(t.Context())
			}
			var old context.Context
			select {
			case old = <-owner:
			case <-time.After(time.Second):
				t.Fatal("no late LIST")
			}
			if delayed == 2 && !strings.Contains(scrape(t, h), "gen1") {
				t.Fatal("lost serving data")
			}
			h.BuildWriters(t.Context())
			waitForRebuildIdle(t, h)
			select {
			case <-old.Done():
			case <-time.After(time.Second):
				t.Fatal("old LIST context alive")
			}
			unblock()
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("stuck late response")
			}
			for range 2 {
				body := scrape(t, h)
				if strings.Count(body, "kube_probe{") != 1 || !strings.Contains(body, fmt.Sprintf("gen%d", delayed+1)) {
					t.Fatal("late overwrite or duplicate")
				}
			}
		})
	}
}

func TestRealBuilder_RepeatedTimeoutKeepsOriginalList(t *testing.T) {
	for _, withPods := range []bool{false, true} {
		t.Run(fmt.Sprintf("servingPods=%t", withPods), func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			first := make(chan context.Context, 1)
			f := &delayedResource{list: func(ctx context.Context, n int32) {
				if n == 1 {
					first <- ctx
					select {
					case <-release:
					case <-ctx.Done():
					}
					return
				}
				<-ctx.Done()
			}}
			h := newDelayedHandler(t, f, withPods)
			h.BuildWriters(t.Context())
			var original context.Context
			select {
			case original = <-first:
			case <-time.After(time.Second):
				t.Fatal("initial LIST never started")
			}
			for i := range 3 {
				if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
					b.WithCustomResourceClients(map[string]any{
						"deleted.example.org/v1, Resource=foos": struct{}{},
						"other.example.org/v1, Resource=others": new(int),
					})
					if i == 2 {
						return b.WithEnabledResources([]string{"services"})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				waitForRebuildIdle(t, h)
				if original.Err() != nil {
					t.Fatal("refresh canceled the original pending LIST")
				}
			}
			unblock()
			waitUntil(t, time.Second, func() bool { return h.Ready() && strings.Contains(scrape(t, h), "gen1") }, "first LIST did not join scrapes")
		})
	}
}

func TestRealBuilder_RepeatedTimeoutReplacesChangedClient(t *testing.T) {
	started := make(chan context.Context, 2)
	release := make(chan struct{})
	f := &delayedResource{list: func(ctx context.Context, _ int32) {
		started <- ctx
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(t.Context())
	if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithCustomResourceClients(map[string]any{"deleted.example.org/v1, Resource=foos": new(int)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForRebuildIdle(t, h)
	if len(started) != 2 {
		t.Fatalf("expected two LIST attempts, got %d", len(started))
	}
	first, second := <-started, <-started
	select {
	case <-first.Done():
	case <-time.After(time.Second):
		t.Fatal("changed client kept its obsolete LIST")
	}
	if second.Err() != nil {
		t.Fatal("replacement LIST was canceled")
	}
	close(release)
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "gen2") }, "replacement did not join scrapes")
}

func TestRealBuilder_RecreatedGVKRetiresStoppedStores(t *testing.T) {
	oldStop, newStop := make(chan struct{}), make(chan struct{})
	var recreated atomic.Bool
	first := &delayedResource{list: func(context.Context, int32) {}}
	second := &delayedResource{list: func(ctx context.Context, _ int32) { <-ctx.Done() }}
	h := newDelayedHandler(t, first, true)
	h.storeBuilder.(*store.Builder).GetGVKStopChan = func(string) chan struct{} {
		if recreated.Load() {
			return newStop
		}
		return oldStop
	}
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "kube_probe") {
		t.Fatal("old CR missing in test setup")
	}
	recreated.Store(true)
	close(oldStop)
	if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithCustomResourceStoreFactories(second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForRebuildIdle(t, h)
	if second.builds.Load() != 1 {
		t.Fatal("expected a single pending replacement LIST")
	}
	if strings.Contains(scrape(t, h), "kube_probe") {
		t.Fatal("scrape still serves the deleted CRD after replacement timeout")
	}
}

type namedDelayedResource struct {
	*delayedResource
	name string
}

func (f namedDelayedResource) Name() string { return f.name }

func TestRealBuilder_ChangedResourcesSyncTogether(t *testing.T) {
	const stalled = 10
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 800 * time.Millisecond
	h := newRealHandler(t, fake.NewSimpleClientset(samplePod("healthy")), []string{"pods"}, opts)
	t.Cleanup(h.Close)
	b := h.storeBuilder.(*store.Builder)
	b.WithGenerateCustomResourceStoresFunc(b.DefaultGenerateCustomResourceStoresFunc())
	clients := make(map[string]any)
	var names []string
	started := make(chan context.Context, stalled)
	for i := range stalled {
		name := fmt.Sprintf("slows%d", i)
		gvr := "deleted.example.org/v1, Resource=" + name
		names = append(names, gvr)
		clients[gvr] = struct{}{}
		f := &delayedResource{list: func(ctx context.Context, n int32) {
			if n != 2 {
				return
			}
			started <- ctx
			<-ctx.Done()
		}}
		b.WithCustomResourceStoreFactories(namedDelayedResource{f, name})
	}
	b.WithCustomResourceClients(clients)
	if err := b.ReplaceEnabledCustomResources(names); err != nil {
		t.Fatal(err)
	}
	h.BuildWriters(t.Context())
	h.mtx.RLock()
	oldPod := h.resourceStores["pods"].namespaceStores[0].Done
	h.mtx.RUnlock()
	h.BuildWritersAsync(t.Context())
	deadline := time.After(2 * time.Second)
	var lists []context.Context
	for range stalled {
		select {
		case ctx := <-started:
			lists = append(lists, ctx)
		case <-deadline:
			t.Fatal("blocked resources prevented other LISTs from starting")
		}
	}
	select {
	case <-oldPod:
	case <-deadline:
		t.Fatal("healthy pod replacement did not publish")
	}
	for _, ctx := range lists {
		if ctx.Err() != nil {
			t.Fatal("a LIST timed out before all replacements could run together")
		}
	}
	body := scrape(t, h)
	if !strings.Contains(body, "healthy") || strings.Count(body, "kube_probe{") != stalled {
		t.Fatal("lost or duplicated samples while LISTs were blocked")
	}
	for _, ctx := range lists {
		select {
		case <-ctx.Done():
		case <-deadline:
			t.Fatal("blocked LISTs did not time out in one observation window")
		}
	}
	if strings.Count(scrape(t, h), "kube_probe{") != stalled {
		t.Fatal("lost serving stores after replacement timeout")
	}
	waitForRebuildIdle(t, h)
}

func TestRealBuilder_RapidReshardConverges(t *testing.T) {
	const objects = 100
	var shards [4]*MetricsHandler
	for i := range shards {
		c := fake.NewSimpleClientset()
		for j := range objects {
			if err := c.Tracker().Add(samplePod(fmt.Sprintf("item-%d", j))); err != nil {
				t.Fatal(err)
			}
		}
		h := newRealHandler(t, c, []string{"pods", "services"}, options.NewOptions())
		t.Cleanup(h.Close)
		shards[i] = h
	}
	check := func(total int) {
		t.Helper()
		seen := make(map[string]int)
		for _, h := range shards[:total] {
			waitForRebuildIdle(t, h)
			for line := range strings.SplitSeq(scrape(t, h), "\n") {
				if strings.HasPrefix(line, "kube_pod_info{") {
					seen[line]++
					if seen[line] > 1 {
						t.Fatalf("duplicate after convergence to %d shards: %s", total, line)
					}
				}
			}
		}
		if len(seen) != objects {
			t.Fatalf("got %d pods across %d shards, want %d", len(seen), total, objects)
		}
	}
	for total := 2; total <= 4; total++ {
		for i, h := range shards[:total] {
			h.ConfigureShardingAsync(t.Context(), int32(i), total)
		}
		if total != 3 {
			check(total)
		}
	}
}

func TestRealBuilder_RemovedClientRetiresWatch(t *testing.T) {
	testRemovedClient(t, true)
}

func TestRealBuilder_SoleEnabledResourceLosesClient(t *testing.T) {
	testRemovedClient(t, false)
}

func testRemovedClient(t *testing.T, withPods bool) {
	t.Helper()
	f := &delayedResource{list: func(context.Context, int32) {}}
	h := newDelayedHandler(t, f, withPods)
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "kube_probe{") {
		t.Fatal("missing initial custom metrics")
	}
	h.mtx.RLock()
	done := h.resourceStores["deleted.example.org/v1, Resource=foos"].namespaceStores[0].Done
	h.mtx.RUnlock()
	if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithCustomResourceClients(nil)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForRebuildIdle(t, h)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("removed client's watch is still running")
	}
	if !withPods {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if h.Ready() || rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("ready=%v status=%d without any serving stores", h.Ready(), rec.Code)
		}
		return
	}
	if strings.Contains(scrape(t, h), "kube_probe{") {
		t.Fatal("removed client still contributes metrics")
	}
}

// Hold the worker idle while two requests are queued to force coalescing.
func TestRealBuilder_CoalescedRefresh(t *testing.T) {
	f := &delayedResource{list: func(context.Context, int32) {}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(t.Context())
	waitForRebuildIdle(t, h)
	waitUntil(t, time.Second, func() bool {
		h.rebuildMu.Lock()
		defer h.rebuildMu.Unlock()
		if h.workerRunning {
			return false
		}
		h.workerRunning = true
		return true
	}, "worker did not exit")
	h.BuildWritersAsync(t.Context())
	err := h.ConfigureStoreAsync(t.Context(), func(ksmtypes.BuilderInterface) error { return nil })
	h.workerWG.Add(1)
	go h.rebuildWorker()
	if err != nil {
		t.Fatal(err)
	}
	waitForRebuildIdle(t, h)
	if f.builds.Load() != 2 {
		t.Fatalf("explicit rebuild was swallowed; LIST builds=%d", f.builds.Load())
	}
}

type blockingConstructionFactory struct {
	*delayedResource
	entered chan struct{}
	release chan struct{}
}

func (f blockingConstructionFactory) MetricFamilyGenerators() []generator.FamilyGenerator {
	select {
	case <-f.entered:
	default:
		close(f.entered)
	}
	<-f.release
	return f.delayedResource.MetricFamilyGenerators()
}

func TestRealBuilder_SlowConstructorReleasesCallerAtDeadline(t *testing.T) {
	f := &delayedResource{list: func(context.Context, int32) {}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(t.Context())
	release := make(chan struct{})
	entered := make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		done <- h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
			b.WithCustomResourceStoreFactories(blockingConstructionFactory{f, entered, release})
			// Let an earlier resource try to publish while the factory blocks.
			return b.WithEnabledResources([]string{"configmaps"})
		})
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("candidate never entered factory")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * h.storeSyncTimeout):
		t.Fatal("synchronous ConfigureStore still waiting after unified observation deadline")
	}
}

type siblingFactory struct{ removedCRFactory }

func (siblingFactory) Name() string { return "siblings" }

func setSibling(t *testing.T, h *MetricsHandler, client any, enabled bool) {
	t.Helper()
	const target = "deleted.example.org/v1, Resource=foos"
	const sibling = "deleted.example.org/v1, Resource=siblings"
	if err := h.ConfigureStoreAsync(t.Context(), func(b ksmtypes.BuilderInterface) error {
		clients := map[string]any{target: client}
		names := []string{target}
		if enabled {
			clients[sibling] = struct{}{}
			names = append(names, sibling)
			b.WithCustomResourceStoreFactories(siblingFactory{})
		}
		b.WithCustomResourceClients(clients)
		return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources(names)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRealBuilder_DiscoveryPreservesInflightList(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attempt int32
	}{{"startup", 1}, {"replacement", 2}, {"retry", 3}} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			f := &delayedResource{list: func(ctx context.Context, n int32) {
				switch {
				case tc.attempt == 3 && n == 2:
					<-ctx.Done()
				case n == tc.attempt:
					started <- ctx
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			}}
			h := newDelayedHandler(t, f, true)
			var client any = struct{}{}
			if tc.attempt == 1 {
				h.BuildWritersAsync(t.Context())
			} else {
				h.BuildWriters(t.Context())
				client = new(int)
				setSibling(t, h, client, true)
			}
			var original context.Context
			select {
			case original = <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("target LIST did not start")
			}
			setSibling(t, h, client, tc.attempt == 1)
			close(release)
			waitForRebuildIdle(t, h)
			if original.Err() != nil || f.builds.Load() != tc.attempt {
				t.Fatalf("unrelated discovery change restarted LIST %d, builds=%d", tc.attempt, f.builds.Load())
			}
			body := scrape(t, h)
			if !strings.Contains(body, fmt.Sprintf("gen%d", tc.attempt)) || strings.Count(body, "kube_probe{") != 1 || strings.Contains(body, "kube_deleted_cr 1") != (tc.attempt == 1) {
				t.Fatalf("unexpected metrics after discovery change: %s", body[:min(len(body), 450)])
			}
		})
	}
}

func TestRealBuilder_DiscoveryPreservesStartupDeadline(t *testing.T) {
	f := &delayedResource{list: func(ctx context.Context, _ int32) { <-ctx.Done() }}
	h := newDelayedHandler(t, f, true)
	h.BuildWritersAsync(t.Context())
	// Keep changing the selection faster than the sync timeout. The
	// healthy pod must become visible while the other LIST is pending.
	ticker := time.NewTicker(h.storeSyncTimeout / 4)
	defer ticker.Stop()
	deadline := time.After(4 * h.storeSyncTimeout)
	for i := 0; !h.Ready(); i++ {
		select {
		case <-deadline:
			t.Fatal("discovery kept moving the startup deadline")
		case <-ticker.C:
			setSibling(t, h, struct{}{}, i%2 == 0)
		}
	}
	if !strings.Contains(scrape(t, h), "anchor") || f.builds.Load() != 1 {
		t.Fatalf("healthy pod=%t, LISTs=%d", strings.Contains(scrape(t, h), "anchor"), f.builds.Load())
	}
}

func TestRealBuilder_StoppedOnlyListCannotMakeReady(t *testing.T) {
	started := make(chan struct{}, 1)
	stop := make(chan struct{})
	f := &delayedResource{list: func(ctx context.Context, _ int32) {
		started <- struct{}{}
		<-ctx.Done()
	}}
	h := newDelayedHandler(t, f, false)
	h.storeBuilder.(*store.Builder).GetGVKStopChan = func(string) chan struct{} { return stop }
	h.BuildWritersAsync(t.Context())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("initial LIST did not start")
	}
	close(stop)
	waitForRebuildIdle(t, h)
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/metrics", nil))
	if h.Ready() || r.Code != 503 {
		t.Fatalf("stopped LIST made handler ready: status %d", r.Code)
	}
	if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources(nil)
	}); err != nil {
		t.Fatal(err)
	}
	if !h.Ready() {
		t.Fatal("intentionally empty selection should be ready")
	}
}

func TestRealBuilder_ExplicitRefreshReplacesInflightList(t *testing.T) {
	for _, warm := range []bool{false, true} {
		name := "startup"
		var blocked int32 = 1
		if warm {
			name, blocked = "warm", 2
		}
		t.Run(name, func(t *testing.T) {
			started := make(chan context.Context, 1)
			f := &delayedResource{list: func(ctx context.Context, n int32) {
				if n == blocked {
					started <- ctx
					<-ctx.Done()
				}
			}}
			h := newDelayedHandler(t, f, true)
			if warm {
				h.BuildWriters(t.Context())
			}
			h.BuildWritersAsync(t.Context())
			var original context.Context
			select {
			case original = <-started:
			case <-time.After(time.Second):
				t.Fatal("first explicit request did not start its LIST")
			}
			// An explicit request should force fresh LISTs. This differs
			// from inheriting a LIST across an unrelated discovery update.
			h.BuildWriters(t.Context())
			select {
			case <-original.Done():
			default:
				t.Error("explicit refresh reused an unpublished earlier LIST")
			}
			if !strings.Contains(scrape(t, h), fmt.Sprintf("gen%d", blocked+1)) {
				t.Error("fresh generation was not installed")
			}
		})
	}
}

func TestRealBuilder_StoppedAfterListBeforeInstall(t *testing.T) {
	ctxs := make(chan context.Context, 1)
	f := &delayedResource{list: func(ctx context.Context, _ int32) { ctxs <- ctx }}
	h := newDelayedHandler(t, f, false)
	stop := make(chan struct{})
	h.storeBuilder.(*store.Builder).GetGVKStopChan = func(string) chan struct{} { return stop }
	h.beforeSwap = func() {
		var ctx context.Context
		select {
		case ctx = <-ctxs:
		case <-time.After(time.Second):
			t.Error("initial LIST never started")
			return
		}
		close(stop)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Error("watch did not stop")
		}
	}
	h.BuildWriters(t.Context())
	if h.Ready() {
		t.Fatal("watch stopped before publication still makes handler ready")
	}
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if r.Code != http.StatusServiceUnavailable || strings.Contains(r.Body.String(), "kube_probe{") {
		t.Fatal("stopped candidate published data")
	}
}

type listOwnerKey struct{}

func TestRealBuilder_ChangedCallerValuesRestartList(t *testing.T) {
	first := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	f := &delayedResource{list: func(ctx context.Context, n int32) {
		if n == 1 {
			if ctx.Value(listOwnerKey{}) != "old" {
				t.Error("first LIST received wrong owner value")
			}
			first <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		} else if ctx.Value(listOwnerKey{}) != "new" {
			t.Error("replacement LIST received wrong owner value")
		}
	}}
	h := newDelayedHandler(t, f, false)
	oldOwner := context.WithValue(t.Context(), listOwnerKey{}, "old")
	newOwner := context.WithValue(t.Context(), listOwnerKey{}, "new")
	h.BuildWritersAsync(oldOwner)
	select {
	case <-first:
	case <-time.After(time.Second):
		t.Fatal("old LIST never began")
	}
	if err := h.ConfigureStoreAsync(newOwner, func(ksmtypes.BuilderInterface) error { return nil }); err != nil {
		t.Fatal(err)
	}
	unblock()
	waitForRebuildIdle(t, h)
	if f.builds.Load() != 2 || !strings.Contains(scrape(t, h), "gen2") {
		t.Fatal("superseding startup request adopted a LIST made with a different caller context")
	}
}

func TestRealBuilder_ChangedCallerAfterStartupTimeout(t *testing.T) {
	release := make(chan struct{})
	f := &delayedResource{list: func(ctx context.Context, _ int32) {
		if ctx.Value(listOwnerKey{}) == "old" {
			<-ctx.Done()
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(context.WithValue(t.Context(), listOwnerKey{}, "old"))
	waitForRebuildIdle(t, h)
	// Both LISTs time out. Only the one with the new values may join later.
	owner := context.WithValue(t.Context(), listOwnerKey{}, "new")
	if err := h.ConfigureStore(owner, func(ksmtypes.BuilderInterface) error { return nil }); err != nil {
		t.Fatal(err)
	}
	waitForRebuildIdle(t, h)
	if f.builds.Load() != 2 {
		t.Fatalf("caller change did not restart the pending LIST, builds=%d", f.builds.Load())
	}
	close(release)
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "gen2") }, "new caller's LIST did not join scrapes")
}

func TestRealBuilder_DiscoveryDuringCooldown(t *testing.T) {
	// The first replacement must time out. During its cooldown, an
	// unrelated discovery change must preserve the longer retry window.
	canceled := make(chan struct{})
	f := &delayedResource{list: func(ctx context.Context, n int32) {
		switch n {
		case 2:
			<-ctx.Done()
			close(canceled)
		case 3:
			select {
			case <-ctx.Done():
			case <-time.After(150 * time.Millisecond):
			}
		}
	}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(t.Context())
	client := new(int)
	setSibling(t, h, client, true)
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("first replacement did not time out")
	}
	setSibling(t, h, client, false)
	waitForRebuildIdle(t, h)
	if f.builds.Load() != 3 || !strings.Contains(scrape(t, h), "gen3") {
		t.Fatalf("discovery reset the retry window, builds=%d", f.builds.Load())
	}
}

func TestRealBuilder_RetainedNamespaceTimeout(t *testing.T) {
	keep, remove, add := samplePod("kept-pod"), samplePod("removed-pod"), samplePod("added-pod")
	keep.Namespace, remove.Namespace, add.Namespace = "keep", "remove", "add"
	client := fake.NewSimpleClientset(keep, remove, add)
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	filter, err := allowdenylist.New(map[string]struct{}{"^kube_pod_info$": {}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = filter.Parse(); err != nil {
		t.Fatal(err)
	}
	h.storeBuilder.WithFamilyGeneratorFilter(filter)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"keep", "remove"})
	h.BuildWriters(t.Context())
	body := scrape(t, h)
	if !strings.Contains(body, "kept-pod") || !strings.Contains(body, "removed-pod") {
		t.Fatal("bad initial scrape")
	}
	client.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "keep" {
			return true, nil, apierrors.NewServiceUnavailable("transient LIST outage")
		}
		return false, nil, nil
	})
	err = h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		f, err := allowdenylist.New(nil, nil)
		if err != nil {
			return err
		}
		b.WithFamilyGeneratorFilter(f)
		b.WithNamespaces(options.NamespaceList{"keep", "add"})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "added-pod") }, "new namespace never served")
	body = scrape(t, h)
	if strings.Contains(body, "removed-pod") {
		t.Fatal("removed namespace still served")
	}
	if !strings.Contains(body, "kept-pod") {
		t.Fatalf("retained kube_pod_info disappeared with HTTP 200, new namespace present=%v", strings.Contains(body, "added-pod"))
	}
}

func TestRealBuilder_WarmDiscoveryPreservesDeadline(t *testing.T) {
	client := fake.NewSimpleClientset()
	for _, ns := range []string{"healthy", "restricted"} {
		for i := 0; i < 32; i++ {
			pod := samplePod(fmt.Sprintf("%s-%d", ns, i))
			pod.Namespace = ns
			if err := client.Tracker().Add(pod); err != nil {
				t.Fatal(err)
			}
		}
	}
	var denied atomic.Bool
	var lists atomic.Int32
	client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "healthy" {
			lists.Add(1)
		} else if denied.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("forbidden"))
		}
		return false, nil, nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 150 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	h.storeBuilder.WithGenerateCustomResourceStoresFunc(h.storeBuilder.DefaultGenerateCustomResourceStoresFunc())
	h.storeBuilder.WithNamespaces(options.NamespaceList{"restricted", "healthy"})
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	count := func(ns string) int {
		n := 0
		for line := range strings.SplitSeq(scrape(t, h), "\n") {
			if strings.HasPrefix(line, "kube_pod_info{") && strings.Contains(line, "namespace=\""+ns+"\"") {
				n++
			}
		}
		return n
	}
	if count("healthy") != 32 {
		t.Fatal("missing initial pod metrics")
	}
	denied.Store(true)
	h.ConfigureShardingAsync(t.Context(), 0, 2)

	waitUntil(t, time.Second, func() bool { return lists.Load() >= 2 }, "second LIST not started")
	for i := 0; i < 20; i++ {
		time.Sleep(30 * time.Millisecond)
		if err := h.ConfigureStoreAsync(t.Context(), func(b ksmtypes.BuilderInterface) error {
			const sibling = "deleted.example.org/v1, Resource=siblings"
			if i%2 == 0 {
				b.WithCustomResourceStoreFactories(siblingFactory{})
				b.WithCustomResourceClients(map[string]any{sibling: struct{}{}})
				return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources([]string{sibling})
			}
			b.WithCustomResourceClients(nil)
			return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources(nil)
		}); err != nil {
			t.Fatal(err)
		}
	}
	during := count("healthy")
	waitUntil(t, time.Second, func() bool { return count("healthy") < 32 }, "did not converge when quiet")
	if during == 32 {
		t.Fatalf("still old shard after 4 windows, healthy LIST count=%d, pods after quiet=%d", lists.Load(), count("healthy"))
	}
}

func TestRealBuilder_FamilyChangeWithForbiddenExpansion(t *testing.T) {
	pod := samplePod("healthy")
	pod.Namespace = "keep"
	client := fake.NewSimpleClientset(pod)
	client.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "forbidden" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("denied"))
		}
		return false, nil, nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"keep"})
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "kube_pod_status_phase") {
		t.Fatal("missing initial phase")
	}
	err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithNamespaces(options.NamespaceList{"keep", "forbidden"})
		return onlyPodInfo(b)
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool {
		body := scrape(t, h)
		return strings.Contains(body, "healthy") && !strings.Contains(body, "kube_pod_status_phase")
	}, "forbidden namespace blocked new filter on healthy namespace")
}

func onlyPodInfo(b ksmtypes.BuilderInterface) error {
	filter, err := allowdenylist.New(map[string]struct{}{"^kube_pod_info$": {}}, nil)
	if err != nil {
		return err
	}
	if err := filter.Parse(); err != nil {
		return err
	}
	b.WithFamilyGeneratorFilter(filter)
	return nil
}

func TestRealBuilder_RestrictMetadataDuringOutage(t *testing.T) {
	pod := samplePod("retained")
	pod.Labels = map[string]string{"tenant": "old-label", "zone": "allowed-zone"}
	pod.Annotations = map[string]string{"tenant": "old-annotation"}
	client := fake.NewSimpleClientset(pod)
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	labels := map[string][]string{"pods": {"tenant", "zone"}}
	if err := h.storeBuilder.WithAllowLabels(labels); err != nil {
		t.Fatal(err)
	}
	if err := h.storeBuilder.WithAllowAnnotations(map[string][]string{"*": {"*"}}); err != nil {
		t.Fatal(err)
	}
	h.BuildWriters(t.Context())
	restrict := func(b ksmtypes.BuilderInterface) error {
		if err := b.WithAllowLabels(labels); err != nil {
			return err
		}
		return b.WithAllowAnnotations(nil)
	}
	labels["pods"] = []string{"zone"}
	if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
		if err := restrict(b); err != nil {
			return err
		}
		b.WithFieldSelectorFilter("spec.nodeName=other")
		return fmt.Errorf("reject update")
	}); err == nil {
		t.Fatal("expected configuration rejection")
	}
	if body := scrape(t, h); !strings.Contains(body, "old-label") || !strings.Contains(body, "old-annotation") {
		t.Fatal("rejected callback changed the serving configuration")
	}
	var attempts atomic.Int32
	var recovered atomic.Bool
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		attempts.Add(1)
		if recovered.Load() {
			return false, nil, nil
		}
		return true, nil, apierrors.NewServiceUnavailable("LIST outage")
	})
	if err := h.ConfigureStoreAsync(t.Context(), restrict); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		body := scrape(t, h)
		if strings.Contains(body, "old-label") || strings.Contains(body, "old-annotation") || !strings.Contains(body, "retained") {
			t.Fatal("metadata restriction leaked a revoked value or lost unrelated metrics")
		}
	}
	check()
	waitUntil(t, 2*time.Second, func() bool { return attempts.Load() >= 2 }, "replacement was not retried")
	check()
	recovered.Store(true)
	waitUntil(t, 4*time.Second, func() bool { return strings.Contains(scrape(t, h), "allowed-zone") }, "allowed label did not recover")
	check()
}

func TestRealBuilder_FieldSelectorInvalidatesFallback(t *testing.T) {
	pod := samplePod("wrong-node-pod")
	pod.Spec.NodeName = "node-b"
	client := fake.NewSimpleClientset(pod)
	// The tracker does not enforce spec.nodeName on its watch stream.
	client.PrependWatchReactor("pods", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, watch.NewRaceFreeFake(), nil
	})
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "wrong-node-pod") {
		t.Fatal("missing initial pod")
	}
	var seen atomic.Int32
	var recovered atomic.Bool
	client.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.ListAction).GetListRestrictions().Fields.String() == "spec.nodeName=node-a" {
			seen.Add(1)
			if recovered.Load() {
				match := samplePod("right-node-pod")
				match.Spec.NodeName = "node-a"
				return true, &corev1.PodList{Items: []corev1.Pod{*match}}, nil
			}
		}
		return true, nil, apierrors.NewServiceUnavailable("LIST outage")
	})
	err := h.ConfigureStoreAsync(t.Context(), func(b ksmtypes.BuilderInterface) error {
		b.WithFieldSelectorFilter("spec.nodeName=node-a")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready() {
		t.Fatal("old selector remained ready after configuration commit")
	}
	waitUntil(t, 4*time.Second, func() bool { return seen.Load() >= 2 }, "no constrained retry")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "wrong-node-pod") {
		t.Fatal("served old data during constrained LIST outage")
	}
	recovered.Store(true)
	waitUntil(t, 8*time.Second, h.Ready, "selector did not recover")
	if body := scrape(t, h); !strings.Contains(body, "right-node-pod") || strings.Contains(body, "wrong-node-pod") {
		t.Fatalf("incorrect selector after recovery: %s", body[:min(len(body), 600)])
	}
}

func TestRealBuilder_RefreshDuringRetries(t *testing.T) {
	f := &delayedResource{list: func(ctx context.Context, n int32) {
		if n > 1 {
			<-ctx.Done()
		}
	}}
	h := newDelayedHandler(t, f, true)
	client := fake.NewSimpleClientset(samplePod("anchor"))
	var lists atomic.Int32
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { lists.Add(1); return false, nil, nil })
	h.storeBuilder.WithKubeClient(client)
	h.BuildWriters(t.Context())
	waitForRebuildIdle(t, h)
	h.BuildWriters(t.Context())
	if lists.Load() != 2 {
		t.Fatalf("initial count %d", lists.Load())
	}
	setSibling(t, h, struct{}{}, true)
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "kube_deleted_cr 1") }, "no sibling")
	waitUntil(t, 2*time.Second, func() bool { return f.builds.Load() >= 3 }, "failed resource did not retry")
	if lists.Load() != 2 {
		t.Fatalf("healthy pod LISTs=%d, want 2", lists.Load())
	}
	h.BuildWriters(t.Context())
	if lists.Load() != 3 {
		t.Fatalf("explicit refresh lost, healthy pod LISTs=%d, want 3", lists.Load())
	}
}

func TestRealBuilder_SelectorRetainsUnaffectedWatches(t *testing.T) {
	pod := samplePod("matching-pod")
	pod.Spec.NodeName = "node-a"
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "unaffected-node", UID: "unaffected"}}
	client := fake.NewSimpleClientset(pod, node)
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods", "nodes"}, opts)
	t.Cleanup(h.Close)
	h.storeBuilder.WithFieldSelectorFilter("spec.nodeName=node-a,metadata.namespace=default")
	h.BuildWriters(t.Context())
	client.PrependReactor("list", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("LIST outage")
	})
	for _, selector := range []string{"spec.nodeName=node-a", "spec.nodeName=node-b"} {
		if err := h.ConfigureStore(t.Context(), func(b ksmtypes.BuilderInterface) error {
			b.WithFieldSelectorFilter(selector)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		body := scrape(t, h)
		if !strings.Contains(body, "unaffected-node") || strings.Contains(body, "matching-pod") != (selector == "spec.nodeName=node-a") {
			t.Fatalf("unexpected retained scope for %s", selector)
		}
	}
}

func TestRealBuilder_IndependentTimeoutRestrictsFallback(t *testing.T) {
	for _, kind := range []string{"namespace", "family", "both"} {
		t.Run(kind, func(t *testing.T) {
			keep, remove := samplePod("kept-pod"), samplePod("removed-pod")
			keep.Namespace, remove.Namespace = "keep", "remove"
			client := fake.NewSimpleClientset(keep, remove)
			opts := options.NewOptions()
			opts.StoreSyncTimeout = 100 * time.Millisecond
			h := newRealHandler(t, client, []string{"pods"}, opts)
			t.Cleanup(h.Close)
			h.storeBuilder.WithNamespaces(options.NamespaceList{"keep", "remove"})
			h.BuildWriters(t.Context())
			match := "removed-pod"
			if kind == "family" {
				match = "kube_pod_status_phase"
			}
			if !strings.Contains(scrape(t, h), match) {
				t.Fatal("bad initial scrape")
			}
			var attempts atomic.Int32
			client.PrependReactor("list", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetNamespace() == "forbidden" {
					attempts.Add(1)
					return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "", fmt.Errorf("denied"))
				}
				return false, nil, nil
			})
			owner, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := h.ConfigureStore(owner, func(b ksmtypes.BuilderInterface) error {
				switch kind {
				case "namespace", "both":
					b.WithNamespaces(options.NamespaceList{"keep", "forbidden"})
					if kind == "both" {
						return onlyPodInfo(b)
					}
				case "family":
					b.WithNamespaces(options.NamespaceList{"keep", "remove", "forbidden"})
					return onlyPodInfo(b)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			checkFallback := func() {
				t.Helper()
				body := scrape(t, h)
				if !strings.Contains(body, "kube_pod_info{") || !strings.Contains(body, "kept-pod") {
					t.Fatal("lost permitted pod metrics")
				}
				if strings.Contains(body, "removed-pod") != (kind == "family") || strings.Contains(body, "kube_pod_status_phase") != (kind == "namespace") {
					t.Fatalf("incorrect scope after %d failed LISTs", attempts.Load())
				}
			}
			checkFallback()
			waitUntil(t, 3*time.Second, func() bool { return attempts.Load() >= 2 }, "expected retry")
			checkFallback()
			cancel()
			waitForRebuildIdle(t, h)
			checkFallback()
		})
	}
}

func TestRealBuilder_IndependentAddedNamespace(t *testing.T) {
	more := samplePod("more-pod")
	more.Namespace = "more"
	keep, remove, add := samplePod("kept-pod"), samplePod("removed-pod"), samplePod("added-pod")
	keep.Namespace, remove.Namespace, add.Namespace = "keep", "remove", "add"
	client := fake.NewSimpleClientset(keep, remove, add, more)
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"keep", "remove"})
	h.BuildWriters(t.Context())
	var broad atomic.Int32
	client.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			broad.Add(1)
			return true, nil, apierrors.NewServiceUnavailable("cluster LIST denied")
		}
		if a.GetNamespace() == "forbidden" {
			return true, nil, apierrors.NewServiceUnavailable("LIST denied")
		}
		return false, nil, nil
	})
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := h.ConfigureStore(owner, func(b ksmtypes.BuilderInterface) error {
		b.WithNamespaces(options.NamespaceList{"keep", "add", "forbidden"})
		return onlyPodInfo(b)
	}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "added-pod") }, "healthy added namespace never served")
	body := scrape(t, h)
	if strings.Count(body, `pod="kept-pod"`) != 1 || strings.Contains(body, "removed-pod") || strings.Contains(body, "kube_pod_status_phase") || strings.Count(body, "# HELP kube_pod_info ") != 1 {
		t.Fatalf("invalid combined namespace snapshot: %s", body)
	}
	for range 3 {
		if err := h.ConfigureStoreAsync(owner, func(b ksmtypes.BuilderInterface) error { return b.WithEnabledResources([]string{"services"}) }); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(scrape(t, h), "added-pod") {
			t.Fatal("unrelated update dropped the added namespace")
		}
	}
	update := func(names ...string) {
		t.Helper()
		if err := h.ConfigureStoreAsync(owner, func(b ksmtypes.BuilderInterface) error {
			b.WithNamespaces(options.NamespaceList(names))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	update("keep", "add", "more", "forbidden")
	if !strings.Contains(scrape(t, h), "added-pod") {
		t.Fatal("expansion dropped an already synced namespace")
	}
	waitUntil(t, 300*time.Millisecond, func() bool { return strings.Contains(scrape(t, h), "more-pod") }, "additional namespace did not join")
	update("keep", "add", "forbidden")
	body = scrape(t, h)
	if strings.Contains(body, "more-pod") || strings.Count(body, `pod="added-pod"`) != 1 {
		t.Fatal("narrowing did not retain exactly the allowed namespace")
	}
	update("")
	waitUntil(t, time.Second, func() bool { return broad.Load() > 0 }, "cluster watch not attempted")
	if !strings.Contains(scrape(t, h), "added-pod") {
		t.Fatal("denied cluster LIST dropped a scoped watch")
	}
	cancel()
	waitForRebuildIdle(t, h)
	body = scrape(t, h)
	if !strings.Contains(body, "kept-pod") || strings.Contains(body, "added-pod") || strings.Contains(body, "removed-pod") {
		t.Fatal("incorrect fallback after cancellation")
	}
}

func TestRealBuilder_IndependentSuccessfulRetry(t *testing.T) {
	keep, add := samplePod("kept-pod"), samplePod("added-pod")
	keep.Namespace, add.Namespace = "keep", "add"
	client := fake.NewSimpleClientset(keep, add)
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"keep"})
	h.BuildWriters(t.Context())
	var attempts atomic.Int32
	client.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "forbidden" || (a.GetNamespace() == "add" && attempts.Add(1) == 1) {
			return true, nil, apierrors.NewServiceUnavailable("LIST outage")
		}
		return false, nil, nil
	})
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := h.ConfigureStore(owner, func(b ksmtypes.BuilderInterface) error {
		b.WithNamespaces(options.NamespaceList{"keep", "add", "forbidden"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.mtx.RLock()
	var pending <-chan struct{}
	for _, part := range h.temporary["pods"] {
		if part.Namespace == "add" {
			pending = part.Done
		}
	}
	h.mtx.RUnlock()
	if pending == nil {
		t.Fatal("missing initial pending watch")
	}
	waitUntil(t, 2*time.Second, func() bool { return strings.Contains(scrape(t, h), "added-pod") }, "successful retry was discarded")
	select {
	case <-pending:
	case <-time.After(time.Second):
		t.Fatal("superseded pending watch was not stopped")
	}
	if !strings.Contains(scrape(t, h), "kept-pod") {
		t.Fatal("lost healthy fallback")
	}
}

func TestRealBuilder_IndependentSlowReplacement(t *testing.T) {
	t.Run("uninterrupted", func(t *testing.T) { testIndependentSlowReplacement(t, false) })
	t.Run("discovery during cooldown", func(t *testing.T) { testIndependentSlowReplacement(t, true) })
}

func testIndependentSlowReplacement(t *testing.T, discovery bool) {
	t.Helper()
	f := &delayedResource{list: func(ctx context.Context, n int32) {
		if n > 1 {
			select {
			case <-ctx.Done():
			case <-time.After(150 * time.Millisecond):
			}
		}
	}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(t.Context())
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.BuildWriters(owner)
	if !strings.Contains(scrape(t, h), "gen1") {
		t.Fatal("lost fallback during slow LIST")
	}
	if discovery {
		// Interrupt the cooldown before a normal retry starts. The next
		// attempt must get the longer window even with a new revision.
		if err := h.ConfigureStoreAsync(owner, func(b ksmtypes.BuilderInterface) error { return b.WithEnabledResources([]string{"services"}) }); err != nil {
			t.Fatal(err)
		}
	}
	waitUntil(t, 2*time.Second, func() bool {
		return !strings.Contains(scrape(t, h), "gen1") && strings.Contains(scrape(t, h), "kube_probe{")
	}, "slow replacement never published")
	if got := f.builds.Load(); got != 3 {
		t.Fatalf("expected first retry to succeed, got %d total builds", got)
	}
}

func TestRealBuilder_IndependentRemovedCR(t *testing.T) {
	t.Run("client removed with name still enabled", func(t *testing.T) { testIndependentRemovedCR(t, false, true) })
	t.Run("timeout", func(t *testing.T) { testIndependentRemovedCR(t, false, false) })
	t.Run("canceled before build", func(t *testing.T) { testIndependentRemovedCR(t, true, false) })
}

func testIndependentRemovedCR(t *testing.T, cancelBeforeBuild, clientOnly bool) {
	t.Helper()
	client := fake.NewSimpleClientset(samplePod("existing"))
	opts := options.NewOptions()
	opts.StoreSyncTimeout = 100 * time.Millisecond
	h := newRealHandler(t, client, []string{"pods"}, opts)
	t.Cleanup(h.Close)
	b := h.storeBuilder.(*store.Builder)
	const resourceName = "deleted.example.org/v1, Resource=foos"
	stopped := make(chan struct{})
	b.GetGVKStopChan = func(string) chan struct{} { return stopped }
	b.WithGenerateCustomResourceStoresFunc(b.DefaultGenerateCustomResourceStoresFunc())
	b.WithCustomResourceStoreFactories(removedCRFactory{})
	b.WithCustomResourceClients(map[string]any{resourceName: struct{}{}})
	if err := b.ReplaceEnabledCustomResources([]string{resourceName}); err != nil {
		t.Fatal(err)
	}
	h.BuildWriters(t.Context())
	if !strings.Contains(scrape(t, h), "kube_deleted_cr") {
		t.Fatal("CR metrics did not start")
	}
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("LIST outage")
	})
	if !clientOnly {
		close(stopped)
	}
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	remove := func(b ksmtypes.BuilderInterface) error {
		if clientOnly {
			b.WithCustomResourceClients(nil)
			return nil
		}
		return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources(nil)
	}
	if cancelBeforeBuild {
		// Pause the worker until the committed request has been canceled.
		waitUntil(t, time.Second, func() bool {
			h.rebuildMu.Lock()
			defer h.rebuildMu.Unlock()
			if h.workerRunning {
				return false
			}
			h.workerRunning = true
			return true
		}, "initial worker still running")
		err := h.ConfigureStoreAsync(owner, remove)
		cancel()
		h.workerWG.Add(1)
		go h.rebuildWorker()
		if err != nil {
			t.Fatal(err)
		}
		waitForRebuildIdle(t, h)
	} else if err := h.ConfigureStore(owner, remove); err != nil {
		t.Fatal(err)
	}
	body := scrape(t, h)
	if strings.Contains(body, "kube_deleted_cr") || !strings.Contains(body, "existing") {
		t.Fatal("removed CR still serving or live pod lost")
	}
}

func TestRealBuilder_IndependentAdditionOutlivesRemovedCR(t *testing.T) {
	h := newDelayedHandler(t, &delayedResource{list: func(context.Context, int32) {}}, false)
	h.BuildWriters(t.Context())
	h.kubeClient.(*fake.Clientset).PrependReactor("list", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("LIST outage")
	})
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := h.ConfigureStore(owner, func(b ksmtypes.BuilderInterface) error { return b.WithEnabledResources([]string{"pods", "secrets"}) }); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "anchor") }, "pod did not join scrapes")
	if err := h.ConfigureStoreAsync(owner, func(b ksmtypes.BuilderInterface) error {
		return b.(ksmtypes.CustomResourceReplacer).ReplaceEnabledCustomResources(nil)
	}); err != nil {
		t.Fatal(err)
	}
	if !h.Ready() {
		t.Fatal("removing last original writer hid a synced pod")
	}
	body := scrape(t, h)
	if !strings.Contains(body, "anchor") || strings.Contains(body, "kube_probe{") {
		t.Fatal("unexpected snapshot after retiring original CR")
	}
	cancel()
	waitForRebuildIdle(t, h)
	if h.Ready() {
		t.Fatal("no serving watches remain after cancellation")
	}
}

func TestRealBuilder_IndependentCanceledOwnerBeforeWaitCancellation(t *testing.T) {
	h := newRealHandler(t, fake.NewSimpleClientset(samplePod("original")), []string{"pods"}, options.NewOptions())
	t.Cleanup(h.Close)
	h.BuildWriters(t.Context())
	waitForRebuildIdle(t, h)
	// Model the interval after cancellation reaches the owner but before
	// the sibling context used to wait for all LISTs has been canceled.
	owner, cancel := context.WithCancel(t.Context())
	cancel()
	h.requestOwner = owner
	if h.installWriters(t.Context(), h.configRevision.Load(), nil, func() {}, false, nil) {
		t.Fatal("a canceled caller displaced live writers")
	}
	if !strings.Contains(scrape(t, h), "original") {
		t.Fatal("lost original pod")
	}
}

func TestRealBuilder_IndependentCallerDeadline(t *testing.T) {
	started := make(chan struct{})
	f := &delayedResource{list: func(ctx context.Context, n int32) {
		if n == 4 {
			close(started)
		}
		if n > 1 {
			<-ctx.Done()
		}
	}}
	h := newDelayedHandler(t, f, true)
	h.BuildWriters(t.Context())
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.BuildWriters(first)
	// The third replacement attempt has a 400ms retry budget. A new
	// caller should wait only its own initial 100ms observation window.
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("extended retry never started")
	}
	second, stop := context.WithCancel(t.Context())
	defer stop()
	start := time.Now()
	if err := h.ConfigureStore(second, func(ksmtypes.BuilderInterface) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("second caller inherited the previous retry deadline: %v", elapsed)
	}
	if !strings.Contains(scrape(t, h), "gen1") {
		t.Fatal("lost serving generation on caller change")
	}
}

func TestRealBuilder_IndependentSameResourceDeadline(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	f := &delayedResource{list: func(ctx context.Context, n int32) {
		switch n {
		case 2:
			<-ctx.Done()
		case 3:
			started <- struct{}{}
			select {
			case <-ctx.Done():
			case <-release:
			}
		}
	}}
	h := newDelayedHandler(t, f, false)
	h.storeBuilder.WithNamespaces(options.NamespaceList{"keep"})
	h.BuildWriters(t.Context())
	owner, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.BuildWriters(owner)
	if err := h.ConfigureStoreAsync(owner, func(b ksmtypes.BuilderInterface) error {
		b.WithNamespaces(options.NamespaceList{"keep", "add"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("replacement never started")
	}
	// New coverage joins while the slower sibling still owns its retry window.
	waitUntil(t, time.Second, func() bool { return strings.Contains(scrape(t, h), "gen4") }, "new namespace did not join")
	if !strings.Contains(scrape(t, h), "gen1") {
		t.Fatal("serving fallback retired before the slow LIST finished")
	}
	close(release)
	waitForRebuildIdle(t, h)
	body := scrape(t, h)
	if f.builds.Load() != 4 || !strings.Contains(body, "gen3") || !strings.Contains(body, "gen4") || strings.Contains(body, "gen1") {
		t.Fatalf("expected both replacements without restarting either LIST, builds=%d", f.builds.Load())
	}
	h.mtx.RLock()
	defer h.mtx.RUnlock()
	for _, resource := range h.resourceStores {
		if resource.stopped() {
			t.Fatal("temporary handoff stopped an installed watch")
		}
	}
}
