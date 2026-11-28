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

package metricsstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/tools/cache"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
)

func TestObjectsSameNameDifferentNamespaces(t *testing.T) {
	serviceIDs := []string{"a", "b"}

	genFunc := func(obj any) []metric.FamilyInterface {
		o, err := meta.Accessor(obj)
		if err != nil {
			t.Fatal(err)
		}

		metricFamily := metric.Family{
			Name: "kube_service_info",
			Metrics: []*metric.Metric{
				{
					LabelKeys:   []string{"uid"},
					LabelValues: []string{string(o.GetUID())},
					Value:       float64(1),
				},
			},
		}

		return []metric.FamilyInterface{&metricFamily}
	}

	ms := NewMetricsStore([]string{"Information about service."}, genFunc)

	for _, id := range serviceIDs {
		s := v1.Service{
			Name:      "service",
			Namespace: id,
			UID:       types.UID(id),
		}

		err := ms.Add(&s)
		if err != nil {
			t.Fatal(err)
		}
	}

	w := strings.Builder{}
	mw := NewMetricsWriter("test", ms)
	err := mw.WriteAll(&w)
	if err != nil {
		t.Fatalf("failed to write metrics: %v", err)
	}
	m := w.String()

	for _, id := range serviceIDs {
		if !strings.Contains(m, fmt.Sprintf("uid=\"%v\"", id)) {
			t.Fatalf("expected to find metric with uid %v", id)
		}
	}
}

func TestMetricsStoreResourceVersion(t *testing.T) {
	ms := NewMetricsStore([]string{}, func(_ any) []metric.FamilyInterface { return nil })

	// Test Add
	s1 := &v1.Service{
		UID:             "uid1",
		ResourceVersion: "123",
	}
	if err := ms.Add(s1); err != nil {
		t.Fatal(err)
	}
	if rv := ms.LastStoreSyncResourceVersion(); rv != "123" {
		t.Fatalf("expected resource version 123, got %v", rv)
	}

	// Test Update
	s1.ResourceVersion = "124"
	if err := ms.Update(s1); err != nil {
		t.Fatal(err)
	}
	if rv := ms.LastStoreSyncResourceVersion(); rv != "124" {
		t.Fatalf("expected resource version 124, got %v", rv)
	}

	// Test Delete
	s1.ResourceVersion = "125"
	if err := ms.Delete(s1); err != nil {
		t.Fatal(err)
	}
	if rv := ms.LastStoreSyncResourceVersion(); rv != "125" {
		t.Fatalf("expected resource version 125, got %v", rv)
	}

	// Test Bookmark
	ms.Bookmark("126")
	if rv := ms.LastStoreSyncResourceVersion(); rv != "126" {
		t.Fatalf("expected resource version 126, got %v", rv)
	}

	// Test Replace
	if err := ms.Replace([]any{}, "127"); err != nil {
		t.Fatal(err)
	}
	s2 := &v1.Service{
		UID:             "uid2",
		ResourceVersion: "1",
	}
	if err := ms.Replace([]any{s2}, "127"); err != nil {
		t.Fatal(err)
	}
	if rv := ms.LastStoreSyncResourceVersion(); rv != "127" {
		t.Fatalf("expected resource version 127, got %v", rv)
	}
}

func TestMetricsStoreTransformerDuringWatchList(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, true)

	var calls atomic.Int64
	ms := NewMetricsStore([]string{"Test info."}, func(obj any) []metric.FamilyInterface {
		calls.Add(1)
		o, _ := meta.Accessor(obj)
		return []metric.FamilyInterface{&metric.Family{
			Name: "kube_test_info",
			Metrics: []*metric.Metric{{
				LabelKeys:   []string{"uid"},
				LabelValues: []string{string(o.GetUID())},
				Value:       1,
			}},
		}}
	})

	w := watch.NewFake()
	lw := &cache.ListWatch{
		ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
			return nil, errors.New("unexpected list, the initial sync should use WatchList")
		},
		WatchFuncWithContext: func(context.Context, metav1.ListOptions) (watch.Interface, error) {
			return w, nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	r := cache.NewReflectorWithOptions(lw, &v1.Pod{}, ms, cache.ReflectorOptions{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.RunWithContext(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	w.Add(&v1.Pod{Name: "pod", Namespace: "default", UID: "uid-p", ResourceVersion: "1"})

	// The metrics are generated when the object reaches the temporary store,
	// before the initial events end.
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
		return calls.Load() == 1, nil
	}); err != nil {
		t.Fatalf("expected the metrics to be generated before the initial events end: %v", err)
	}

	w.Action(watch.Bookmark, &v1.Pod{
		ResourceVersion: "2",
		Annotations:     map[string]string{metav1.InitialEventsAnnotationKey: "true"},
	})
	if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, wait.ForeverTestTimeout, true, func(context.Context) (bool, error) {
		return ms.LastStoreSyncResourceVersion() == "2", nil
	}); err != nil {
		t.Fatalf("initial sync did not complete: %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("expected the metrics to be generated once, got %d calls", n)
	}

	out := strings.Builder{}
	if err := NewMetricsWriter("test", ms).WriteAll(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `uid="uid-p"`) {
		t.Errorf("expected the metric of the synced object to be written, got %q", out.String())
	}
}

func TestReplaceRemovesUnlistedObjects(t *testing.T) {
	ms := NewMetricsStore([]string{}, func(_ any) []metric.FamilyInterface { return nil })

	for _, uid := range []types.UID{"keep", "drop"} {
		if err := ms.Add(&v1.Service{UID: uid}); err != nil {
			t.Fatal(err)
		}
	}
	// A WatchList initial sync passes objects already rendered by Transformer.
	list := []any{&v1.Service{UID: "keep"}, &v1.Service{UID: "new"}, &renderedObject{uid: "rendered"}}
	if err := ms.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}

	got := map[types.UID]struct{}{}
	ms.metrics.Range(func(key, _ any) bool {
		got[key.(types.UID)] = struct{}{}
		return true
	})
	want := map[types.UID]struct{}{"keep": {}, "new": {}, "rendered": {}}
	if !maps.Equal(got, want) {
		t.Fatalf("expected store keys %v, got %v", want, got)
	}
}

// The replace hook runs after every full list, and only then.
func TestReplaceHook(t *testing.T) {
	var calls int
	ms := NewMetricsStore([]string{}, func(_ any) []metric.FamilyInterface { return nil }, WithReplaceHook(func() { calls++ }))

	if err := ms.Add(&v1.Service{UID: "a"}); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected no hook call after Add, got %d", calls)
	}
	for i := 1; i <= 2; i++ {
		if err := ms.Replace([]any{&v1.Service{UID: "a"}}, strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
		if calls != i {
			t.Fatalf("expected %d hook calls after %d Replace calls, got %d", i, i, calls)
		}
	}
}

// A relist of unchanged objects must never expose a partially filled store to
// a concurrent scrape. The metrics generator runs inside Replace for every
// object, so counting the store from there checks each intermediate state.
func TestReplaceDoesNotExposePartialStore(t *testing.T) {
	const nObjects = 100

	var ms *MetricsStore
	checking := false
	ms = NewMetricsStore([]string{}, func(_ any) []metric.FamilyInterface {
		if !checking {
			return nil
		}
		n := 0
		ms.metrics.Range(func(_, _ any) bool {
			n++
			return true
		})
		if n != nObjects {
			t.Fatalf("expected %d objects during relist, observed %d", nObjects, n)
		}
		return nil
	})

	list := make([]any, nObjects)
	for i := range list {
		list[i] = &v1.Service{UID: types.UID(fmt.Sprintf("uid-%d", i))}
	}
	if err := ms.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}

	checking = true
	if err := ms.Replace(list, "2"); err != nil {
		t.Fatal(err)
	}
}

// Objects missing from a relist must be gone before the listed objects are
// upserted, so a concurrent scrape never sees a deleted object next to the ones
// created since.
func TestReplaceDeletesUnlistedObjectsFirst(t *testing.T) {
	var ms *MetricsStore
	checking := false
	ms = NewMetricsStore([]string{}, func(_ any) []metric.FamilyInterface {
		if !checking {
			return nil
		}
		if _, ok := ms.metrics.Load(types.UID("drop")); ok {
			t.Fatal("expected the unlisted object to be deleted before the listed ones are upserted")
		}
		return nil
	})

	for _, uid := range []types.UID{"keep", "drop"} {
		if err := ms.Add(&v1.Service{UID: uid}); err != nil {
			t.Fatal(err)
		}
	}

	checking = true
	if err := ms.Replace([]any{&v1.Service{UID: "keep"}, &v1.Service{UID: "new"}}, "1"); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkAdd(b *testing.B) {
	const nFamilies = 50

	headers := make([]string, nFamilies)
	genFunc := func(obj any) []metric.FamilyInterface {
		o, _ := meta.Accessor(obj)
		families := make([]metric.FamilyInterface, nFamilies)
		for j := range nFamilies {
			families[j] = &metric.Family{
				Name: fmt.Sprintf("kube_bench_metric_%d", j),
				Metrics: []*metric.Metric{
					{
						LabelKeys:   []string{"namespace", "service", "uid"},
						LabelValues: []string{o.GetNamespace(), o.GetName(), string(o.GetUID())},
						Value:       float64(j),
					},
				},
			}
		}
		return families
	}

	store := NewMetricsStore(headers, genFunc)
	svc := &v1.Service{
		UID:       types.UID("uid-0"),
		Name:      "svc-0",
		Namespace: "default",
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := store.Add(svc); err != nil {
			b.Fatal(err)
		}
	}
}

// storedUIDs returns the sorted UIDs of the objects in the store.
func storedUIDs(ms *MetricsStore) []string {
	var uids []string
	ms.metrics.Range(func(k, _ any) bool {
		uids = append(uids, string(k.(types.UID)))
		return true
	})
	slices.Sort(uids)
	return uids
}

func TestMetricsStoreObjectLimit(t *testing.T) {
	genFunc := func(obj any) []metric.FamilyInterface {
		o, err := meta.Accessor(obj)
		if err != nil {
			t.Fatal(err)
		}
		return []metric.FamilyInterface{&metric.Family{
			Name: "kube_service_info",
			Metrics: []*metric.Metric{{
				LabelKeys:   []string{"uid", "resource_version"},
				LabelValues: []string{string(o.GetUID()), o.GetResourceVersion()},
				Value:       1,
			}},
		}}
	}
	service := func(id, rv string) *v1.Service {
		return &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: "default", UID: types.UID(id), ResourceVersion: rv}}
	}
	dropped := 0
	ms := NewMetricsStore([]string{"Information about service."}, genFunc, WithObjectLimit(2, func() { dropped++ }))

	// The initial list is capped.
	if err := ms.Replace([]any{service("a", "1"), service("b", "1"), service("c", "1")}, "1"); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("after Replace: got %v, want [a b]", got)
	}

	// New objects from the watch are not stored once the limit is reached, and
	// neither are updates to objects that were dropped.
	for _, obj := range []*v1.Service{service("d", "2"), service("c", "2")} {
		if err := ms.Add(obj); err != nil {
			t.Fatal(err)
		}
	}
	if err := ms.Update(service("c", "3")); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("after watch events: got %v, want [a b]", got)
	}
	if dropped != 4 {
		t.Fatalf("got %d dropped events, want 4", dropped)
	}

	// Updates to stored objects are still applied.
	if err := ms.Update(service("a", "4")); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	if err := NewMetricsWriter("services", ms).WriteAll(&buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `uid="a",resource_version="4"`) {
		t.Fatalf("update to stored object not applied:\n%s", buf.String())
	}

	// Deleting an object frees a slot for a new one.
	if err := ms.Delete(service("b", "5")); err != nil {
		t.Fatal(err)
	}
	if err := ms.Add(service("d", "6")); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "d"}) {
		t.Fatalf("after Delete and Add: got %v, want [a d]", got)
	}

	// Deleting an object that was never stored does not free a slot.
	if err := ms.Delete(service("c", "7")); err != nil {
		t.Fatal(err)
	}
	if err := ms.Add(service("e", "8")); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "d"}) {
		t.Fatalf("after deleting a dropped object: got %v, want [a d]", got)
	}
}

// An object listed twice takes one slot of the limit, although it is only
// stored once it has been rendered.
func TestReplaceObjectLimitDuplicateUID(t *testing.T) {
	var dropped int
	ms := NewMetricsStore([]string{}, func(any) []metric.FamilyInterface { return nil }, WithObjectLimit(2, func() { dropped++ }))

	list := []any{&v1.Service{UID: "a"}, &v1.Service{UID: "a"}, &v1.Service{UID: "b"}}
	if err := ms.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}

	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("expected store keys [a b], got %v", got)
	}
	if n := ms.objectCount; n != 2 {
		t.Fatalf("expected an object count of 2, got %d", n)
	}
	if dropped != 0 {
		t.Fatalf("expected no dropped object, got %d", dropped)
	}
}

// A relist frees the slots of the objects it no longer contains before it
// admits new ones, so the limit holds the listed objects that were kept.
func TestReplaceObjectLimitAfterChurn(t *testing.T) {
	var dropped int
	ms := NewMetricsStore([]string{}, func(any) []metric.FamilyInterface { return nil }, WithObjectLimit(2, func() { dropped++ }))

	for _, uid := range []types.UID{"a", "b"} {
		if err := ms.Add(&v1.Service{UID: uid}); err != nil {
			t.Fatal(err)
		}
	}
	list := []any{&v1.Service{UID: "b"}, &v1.Service{UID: "c"}, &v1.Service{UID: "d"}}
	if err := ms.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}

	if got := storedUIDs(ms); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("expected store keys [b c], got %v", got)
	}
	if n := ms.objectCount; n != 2 {
		t.Fatalf("expected an object count of 2, got %d", n)
	}
	if dropped != 1 {
		t.Fatalf("expected 1 dropped object, got %d", dropped)
	}
}

// barrierGenFunc returns a generate function whose calls each wait until n
// calls are running at the same time, or fail the test after a timeout. It
// only completes if the store renders at least n objects in parallel.
func barrierGenFunc(t *testing.T, n int64) func(any) []metric.FamilyInterface {
	var running atomic.Int64
	return func(obj any) []metric.FamilyInterface {
		running.Add(1)
		if err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
			return running.Load() >= n, nil
		}); err != nil {
			t.Errorf("expected %d objects to be rendered in parallel", n)
		}
		o, _ := meta.Accessor(obj)
		return []metric.FamilyInterface{&metric.Family{
			Name: "kube_test_info",
			Metrics: []*metric.Metric{{
				LabelKeys:   []string{"uid"},
				LabelValues: []string{string(o.GetUID())},
				Value:       1,
			}},
		}}
	}
}

func TestReplaceRendersInParallel(t *testing.T) {
	if cap(renderSlots) < 2 {
		t.Skip("needs GOMAXPROCS >= 2")
	}
	ms := NewMetricsStore([]string{"Test info."}, barrierGenFunc(t, 2))

	list := []any{&v1.Service{UID: "a"}, &v1.Service{UID: "b"}, &v1.Service{UID: "c"}}
	if err := ms.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}
	if got, want := storedUIDs(ms), []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("stored %v, want %v", got, want)
	}
}

// During a WatchList initial sync, Transformer hands objects to the workers
// and returns, so the reflector can decode the next object meanwhile.
func TestTransformerRendersInParallel(t *testing.T) {
	if cap(renderSlots) < 2 {
		t.Skip("needs GOMAXPROCS >= 2")
	}
	ms := NewMetricsStore([]string{"Test info."}, barrierGenFunc(t, 2))
	transform := ms.Transformer()

	var list []any
	for _, uid := range []types.UID{"a", "b"} {
		r, err := transform(&v1.Service{UID: uid})
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, r)
	}
	if err := ms.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}
	if got, want := storedUIDs(ms), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("stored %v, want %v", got, want)
	}

	out := strings.Builder{}
	if err := NewMetricsWriter("test", ms).WriteAll(&out); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{"a", "b"} {
		if !strings.Contains(out.String(), `uid="`+uid+`"`) {
			t.Errorf("expected the metric of %s to be written, got %q", uid, out.String())
		}
	}
}

// Retaining the generated families costs memory for every stored object, so it
// only happens when something actually reads Export.
func TestExportRequiresFamilyRetention(t *testing.T) {
	gen := func(interface{}) []metric.FamilyInterface {
		return []metric.FamilyInterface{
			&metric.Family{Name: "kube_test_info", Type: metric.Gauge,
				Metrics: []*metric.Metric{{Value: 1}}},
		}
	}
	headers := []string{"# HELP kube_test_info Information about the thing.\n# TYPE kube_test_info gauge"}

	obj := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-1", Name: "p", Namespace: "ns"}}

	off := NewMetricsStore(headers, gen)
	if err := off.Add(obj); err != nil {
		t.Fatal(err)
	}
	if got := off.Export(); got != nil {
		t.Errorf("expected Export to return nothing without retention, got %d entries", len(got))
	}

	on := NewMetricsStore(headers, gen, WithFamilyRetention(true))
	if err := on.Add(obj); err != nil {
		t.Fatal(err)
	}
	got := on.Export()
	if len(got) != 1 || len(got[0]) != 1 {
		t.Fatalf("expected one family for one object, got %v", got)
	}

	if help := on.FamilyHelp(); len(help) != 1 || help[0] != "Information about the thing." {
		t.Errorf("FamilyHelp() = %q, want the header's help text", help)
	}
}

// Objects of a WatchList initial sync arrive rendered by Transformer, and
// Export has to see them as it sees objects that were added directly. Deleted
// objects and objects dropped by a relist must leave Export too.
func TestExportFollowsTransformerReplaceAndDelete(t *testing.T) {
	gen := func(any) []metric.FamilyInterface {
		return []metric.FamilyInterface{
			&metric.Family{Name: "kube_test_info", Type: metric.Gauge, Metrics: []*metric.Metric{{Value: 1}}},
		}
	}
	headers := []string{"# HELP kube_test_info Information about the thing.\n# TYPE kube_test_info gauge"}
	pod := func(uid string) *v1.Pod {
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: uid, Namespace: "ns"}}
	}

	s := NewMetricsStore(headers, gen, WithFamilyRetention(true))
	transform := s.Transformer()
	var list []any
	for _, uid := range []string{"a", "b"} {
		r, err := transform(pod(uid))
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, r)
	}
	if err := s.Replace(list, "1"); err != nil {
		t.Fatal(err)
	}
	exported := s.Export()
	if len(exported) != 2 {
		t.Fatalf("Export after a WatchList sync returned %d objects, want 2", len(exported))
	}
	for _, families := range exported {
		if len(families) != 1 {
			t.Fatalf("Export after a WatchList sync returned %d families for an object, want 1", len(families))
		}
	}

	if err := s.Delete(pod("a")); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Export()); got != 1 {
		t.Fatalf("Export after Delete returned %d objects, want 1", got)
	}

	if err := s.Replace([]any{pod("c")}, "2"); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Export()); got != 1 {
		t.Fatalf("Export after a relist returned %d objects, want 1", got)
	}
}
