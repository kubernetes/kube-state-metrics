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
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	"k8s.io/kube-state-metrics/v2/pkg/metric"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// contextAwareBlockingTransport blocks until the request context is canceled.
type contextAwareBlockingTransport struct {
	onStart chan struct{}
	onDone  chan struct{}
}

func (t *contextAwareBlockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.onStart != nil {
		t.onStart <- struct{}{}
	}
	<-req.Context().Done()
	if t.onDone != nil {
		t.onDone <- struct{}{}
	}
	return nil, req.Context().Err()
}

func newCoreClientWithTransport(t *testing.T, rt http.RoundTripper) kubernetes.Interface {
	t.Helper()
	cfg := &rest.Config{
		Host: "https://test.invalid",
		ContentConfig: rest.ContentConfig{
			GroupVersion:         &schema.GroupVersion{Version: "v1"},
			NegotiatedSerializer: scheme.Codecs,
		},
		Transport: rt,
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func newDynamicClientWithTransport(t *testing.T, rt http.RoundTripper) dynamic.Interface {
	t.Helper()
	cfg := &rest.Config{
		Host: "https://test.invalid",
		ContentConfig: rest.ContentConfig{
			GroupVersion:         &schema.GroupVersion{Group: "example.com", Version: "v1"},
			NegotiatedSerializer: scheme.Codecs,
		},
		Transport: rt,
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func newIntegrationBuilder(ctx context.Context, t *testing.T, client kubernetes.Interface) *Builder {
	t.Helper()
	l, err := allowdenylist.New(map[string]struct{}{}, map[string]struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	b := NewBuilder()
	b.WithMetrics(prometheus.NewRegistry())
	b.WithKubeClient(client)
	b.WithContext(ctx)
	b.WithNamespaces(options.DefaultNamespaces)
	b.WithFamilyGeneratorFilter(l)
	b.WithGenerateStoresFunc(b.DefaultGenerateStoresFunc())
	b.WithGenerateCustomResourceStoresFunc(b.DefaultGenerateCustomResourceStoresFunc())
	return b
}

func waitInFlightCancel(t *testing.T, started, done <-chan struct{}, cancel func()) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("list request did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RoundTripper did not observe request context cancellation")
	}
}

func TestBuilderBuildConfigMapsInFlightListObservesGenerationCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	client := newCoreClientWithTransport(t, &contextAwareBlockingTransport{onStart: started, onDone: done})

	genCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	b := newIntegrationBuilder(genCtx, t, client)
	if err := b.WithEnabledResources([]string{"configmaps"}); err != nil {
		t.Fatal(err)
	}
	b.Build()

	waitInFlightCancel(t, started, done, cancel)
}

const integrationCRResource = "example.com/v1, Resource=foos"

var (
	integrationCRGVK = schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Foo"}
	integrationCRGVR = schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "foos"}
)

type integrationCRFactory struct {
	client dynamic.NamespaceableResourceInterface
}

var (
	_ customresource.RegistryFactory         = integrationCRFactory{}
	_ customresource.ContextListWatchFactory = integrationCRFactory{}
)

func (integrationCRFactory) Name() string { return "foos" }

func (f integrationCRFactory) CreateClient(*rest.Config) (any, error) {
	return f.client, nil
}

func (integrationCRFactory) MetricFamilyGenerators() []generator.FamilyGenerator {
	return []generator.FamilyGenerator{{
		Name: "kube_cr_integration_test",
		Type: metric.Gauge,
		Help: "integration test",
		GenerateFunc: func(any) *metric.Family {
			return &metric.Family{}
		},
	}}
}

func (integrationCRFactory) ExpectedType() any {
	u := unstructured.Unstructured{}
	u.SetGroupVersionKind(integrationCRGVK)
	return &u
}

func (f integrationCRFactory) ListWatchWithContext(ctx context.Context, customResourceClient any, ns string, fieldSelector string) cache.ListerWatcher {
	return DynamicNamespacedListWatch(ctx, customResourceClient.(dynamic.NamespaceableResourceInterface), ns, fieldSelector)
}

func (f integrationCRFactory) ListWatch(customResourceClient any, ns string, fieldSelector string) cache.ListerWatcher {
	return f.ListWatchWithContext(context.Background(), customResourceClient, ns, fieldSelector)
}

func TestBuilderBuildCustomResourceInFlightListObservesGenerationCancel(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	dynClient := newDynamicClientWithTransport(t, &contextAwareBlockingTransport{onStart: started, onDone: done})

	genCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	b := newIntegrationBuilder(genCtx, t, fake.NewSimpleClientset())
	factory := integrationCRFactory{client: dynClient.Resource(integrationCRGVR)}
	b.WithCustomResourceStoreFactories(factory)
	b.WithCustomResourceClients(map[string]any{
		integrationCRGVR.String(): dynClient.Resource(integrationCRGVR),
	})
	b.GetGVKStopChan = func(string) chan struct{} { return make(chan struct{}) }
	if err := b.WithEnabledResources([]string{integrationCRResource}); err != nil {
		t.Fatal(err)
	}
	b.Build()

	waitInFlightCancel(t, started, done, cancel)
}

func TestBuilderBuildCustomResourceInFlightListObservesGVKStop(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	dynClient := newDynamicClientWithTransport(t, &contextAwareBlockingTransport{onStart: started, onDone: done})

	gvkStop := make(chan struct{})
	genCtx, genCancel := context.WithCancel(context.Background())
	defer genCancel()

	b := newIntegrationBuilder(genCtx, t, fake.NewSimpleClientset())
	factory := integrationCRFactory{client: dynClient.Resource(integrationCRGVR)}
	b.WithCustomResourceStoreFactories(factory)
	b.WithCustomResourceClients(map[string]any{
		integrationCRGVR.String(): dynClient.Resource(integrationCRGVR),
	})
	b.GetGVKStopChan = func(string) chan struct{} { return gvkStop }
	if err := b.WithEnabledResources([]string{integrationCRResource}); err != nil {
		t.Fatal(err)
	}
	b.Build()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("CRS list request did not start")
	}
	close(gvkStop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RoundTripper did not observe request context cancellation after GVK stop")
	}
}

func TestBuildCustomResourceUsesSameGVKLifetimeForListAndSync(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	dynClient := newDynamicClientWithTransport(t, &contextAwareBlockingTransport{onStart: started, onDone: done})
	oldGVK := make(chan struct{})
	currentGVK := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := newIntegrationBuilder(ctx, t, fake.NewSimpleClientset())
	b.WithCustomResourceStoreFactories(integrationCRFactory{client: dynClient.Resource(integrationCRGVR)})
	b.WithCustomResourceClients(map[string]any{integrationCRGVR.String(): dynClient.Resource(integrationCRGVR)})
	lookups := 0
	b.GetGVKStopChan = func(string) chan struct{} {
		lookups++
		if lookups == 1 {
			return oldGVK
		}
		return currentGVK
	}
	if err := b.WithEnabledResources([]string{integrationCRResource}); err != nil {
		t.Fatal(err)
	}
	b.Build()
	waitInFlightCancel(t, started, done, func() { close(oldGVK) })
	if err := b.WaitForStoresSync(ctx, 250*time.Millisecond); err != nil {
		t.Fatalf("the reflector remained eligible for sync after its LIST context was canceled: %v", err)
	}
	if lookups != 1 {
		t.Fatalf("GVK lifetime was looked up %d times for one build, want 1", lookups)
	}
}

func TestCustomListWatchFromBuildContextSupportsConcurrentNamespaces(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newDynamicClientWithTransport(t, &contextAwareBlockingTransport{})
	resource := client.Resource(integrationCRGVR)
	buildListWatch := customResourceListWatchFromBuildContext(ctx, integrationCRFactory{client: resource})
	var builders sync.WaitGroup
	for _, namespace := range []string{"default", "kube-system"} {
		builders.Go(func() {
			for range 20 {
				lw := buildListWatch(resource, namespace, "").(customResourceListWatcher)
				if lw.ctx != ctx {
					t.Errorf("namespace %s received another build context", namespace)
				}
			}
		})
	}
	builders.Wait()
}

type contextOnlyListWatchFactory struct {
	integrationCRFactory
	listStarted  chan struct{}
	listCanceled chan struct{}
	release      chan struct{}
}

func (f contextOnlyListWatchFactory) ListWatchWithContext(context.Context, any, string, string) cache.ListerWatcher {
	return &cache.ListWatch{
		WatchFuncWithContext: func(context.Context, metav1.ListOptions) (watch.Interface, error) {
			return nil, fmt.Errorf("no watch-list")
		},
		ListWithContextFunc: func(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
			select {
			case f.listStarted <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				select {
				case f.listCanceled <- struct{}{}:
				default:
				}
				return nil, ctx.Err()
			case <-f.release:
				return nil, fmt.Errorf("finished")
			}
		},
	}
}

func TestContextOnlyCustomListWatchCancelsWithGeneration(t *testing.T) {
	started, canceled, release := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b := newIntegrationBuilder(ctx, t, fake.NewSimpleClientset())
	b.WithCustomResourceStoreFactories(contextOnlyListWatchFactory{listStarted: started, listCanceled: canceled, release: release})
	b.WithCustomResourceClients(map[string]any{integrationCRGVR.String(): struct{}{}})
	if err := b.WithEnabledResources([]string{integrationCRResource}); err != nil {
		t.Fatal(err)
	}
	b.Build()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("LIST did not start")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("the factory's ListWithContext was still blocked after generation cancellation")
	}
}
