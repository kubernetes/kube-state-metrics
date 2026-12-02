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
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"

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

type customFamily struct {
	raw []byte
}

func (c customFamily) Inspect(func(metric.Family)) {}
func (c customFamily) ByteSlice() []byte           { return c.raw }

func TestPrefixFactoredBlobEdgeCases(t *testing.T) {
	renderExpected := func(headers []string, families []metric.FamilyInterface) string {
		var sb strings.Builder
		for i, h := range headers {
			if h != "" {
				sb.WriteString(h)
				if h[len(h)-1] != '\n' {
					sb.WriteByte('\n')
				}
			}
			if i < len(families) {
				sb.Write(families[i].ByteSlice())
			}
		}
		return sb.String()
	}

	t.Run("common prefix with escaping and varied tails", func(t *testing.T) {
		headers := []string{
			"# HELP fam_info info\n# TYPE fam_info gauge",
			"# HELP fam_empty empty\n# TYPE fam_empty gauge",
			"# HELP fam_container container\n# TYPE fam_container gauge",
		}
		families := []metric.FamilyInterface{
			&metric.Family{
				Name: "fam_info",
				Metrics: []*metric.Metric{
					{
						LabelKeys:   []string{"namespace", "pod"},
						LabelValues: []string{`ns\"quote`, "pod\nline\\1"},
						Value:       1,
					},
				},
			},
			&metric.Family{Name: "fam_empty"},
			metric.Family{ // value type mixed with pointer type
				Name: "fam_container",
				Metrics: []*metric.Metric{
					{
						LabelKeys:   []string{"namespace", "pod", "container"},
						LabelValues: []string{`ns\"quote`, "pod\nline\\1", `c"1\n` + "\n"},
						Value:       42.5,
					},
					{
						LabelKeys:   []string{"namespace", "pod", "container"},
						LabelValues: []string{`ns\"quote`, "pod\nline\\1", "c2"},
						Value:       0,
					},
				},
			},
		}
		ms := NewMetricsStore(headers, func(any) []metric.FamilyInterface { return families })
		if err := ms.Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "p1", ResourceVersion: "1"}}); err != nil {
			t.Fatal(err)
		}
		blob, ok := ms.metrics.Load("p1")
		if !ok || len(blob) == 0 || blob[0] == 0 {
			t.Fatalf("expected non-empty prefix-factored blob (prefixLen > 0), got %q", blob)
		}
		var out strings.Builder
		if err := NewMetricsWriter("pods", ms).WriteAll(&out); err != nil {
			t.Fatal(err)
		}
		if got, want := out.String(), renderExpected(headers, families); got != want {
			t.Fatalf("WriteAll mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("non-matching prefixes and empty labels fall back to raw blob", func(t *testing.T) {
		headers := []string{"# HELP fam_a a\n# TYPE fam_a gauge", "# HELP fam_b b\n# TYPE fam_b gauge"}
		families := []metric.FamilyInterface{
			&metric.Family{
				Name: "fam_a",
				Metrics: []*metric.Metric{
					{LabelKeys: []string{"namespace"}, LabelValues: []string{"ns1"}, Value: 1},
					{Value: 2},
				},
			},
			&metric.Family{
				Name: "fam_b",
				Metrics: []*metric.Metric{
					{LabelKeys: []string{"other"}, LabelValues: []string{"x"}, Value: 3},
				},
			},
		}
		ms := NewMetricsStore(headers, func(any) []metric.FamilyInterface { return families })
		if err := ms.Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "p1"}}); err != nil {
			t.Fatal(err)
		}
		blob, ok := ms.metrics.Load("p1")
		if !ok || len(blob) == 0 || blob[0] != 0 {
			t.Fatalf("expected raw fallback blob (prefixLen == 0), got %x", blob)
		}
		var out strings.Builder
		if err := NewMetricsWriter("pods", ms).WriteAll(&out); err != nil {
			t.Fatal(err)
		}
		if got, want := out.String(), renderExpected(headers, families); got != want {
			t.Fatalf("WriteAll mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("mixed Family and custom FamilyInterface falls back cleanly", func(t *testing.T) {
		headers := []string{"# HELP fam_std std\n# TYPE fam_std gauge", "# HELP fam_custom custom\n# TYPE fam_custom gauge"}
		families := []metric.FamilyInterface{
			&metric.Family{
				Name: "fam_std",
				Metrics: []*metric.Metric{
					{LabelKeys: []string{"namespace", "pod"}, LabelValues: []string{"ns", "p"}, Value: 1},
				},
			},
			customFamily{raw: []byte("fam_custom{namespace=\"ns\",pod=\"p\"} 7\n")},
		}
		ms := NewMetricsStore(headers, func(any) []metric.FamilyInterface { return families })
		if err := ms.Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "p1"}}); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := NewMetricsWriter("pods", ms).WriteAll(&out); err != nil {
			t.Fatal(err)
		}
		if got, want := out.String(), renderExpected(headers, families); got != want {
			t.Fatalf("WriteAll mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("multi-byte varint family indices and long prefix", func(t *testing.T) {
		const nFamilies = 140
		headers := make([]string, nFamilies)
		families := make([]metric.FamilyInterface, nFamilies)
		longVal := strings.Repeat("v", 150)
		for i := range nFamilies {
			headers[i] = fmt.Sprintf("# HELP m_%d h\n# TYPE m_%d gauge", i, i)
			if i == 0 || i == nFamilies-1 {
				families[i] = &metric.Family{
					Name: fmt.Sprintf("m_%d", i),
					Metrics: []*metric.Metric{
						{
							LabelKeys:   []string{"namespace", "long_label"},
							LabelValues: []string{"default", longVal},
							Value:       float64(i),
						},
					},
				}
			} else {
				families[i] = &metric.Family{Name: fmt.Sprintf("m_%d", i)}
			}
		}
		ms := NewMetricsStore(headers, func(any) []metric.FamilyInterface { return families })
		if err := ms.Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "p1", ResourceVersion: "1"}}); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := NewMetricsWriter("pods", ms).WriteAll(&out); err != nil {
			t.Fatal(err)
		}
		if got, want := out.String(), renderExpected(headers, families); got != want {
			t.Fatalf("WriteAll mismatch for multi-byte varint blob:\ngot len=%d want len=%d", len(got), len(want))
		}
	})
}

func TestMetricsStoreDeduplicatesUnchangedNumericRV(t *testing.T) {
	var calls atomic.Int64
	ms := NewMetricsStore([]string{"# HELP kube_test_info info\n# TYPE kube_test_info gauge"}, func(obj any) []metric.FamilyInterface {
		calls.Add(1)
		o, _ := meta.Accessor(obj)
		return []metric.FamilyInterface{&metric.Family{
			Name: "kube_test_info",
			Metrics: []*metric.Metric{{
				LabelKeys:   []string{"uid", "rv"},
				LabelValues: []string{string(o.GetUID()), o.GetResourceVersion()},
				Value:       1,
			}},
		}}
	})

	svc := func(uid types.UID, rv string) *v1.Service {
		return &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: "default", UID: uid, ResourceVersion: rv}}
	}

	if err := ms.Add(svc("a", "10")); err != nil {
		t.Fatal(err)
	}
	if err := ms.Add(svc("b", "20")); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("initial Add calls = %d, want 2", got)
	}

	// Unchanged numeric RV on Update skips generateMetricsFunc and still updates LastStoreSyncResourceVersion.
	if err := ms.Update(svc("a", "10")); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("unchanged Update calls = %d, want 2", got)
	}
	if got := ms.LastStoreSyncResourceVersion(); got != "10" {
		t.Fatalf("LastStoreSyncResourceVersion = %q, want %q", got, "10")
	}

	// WatchList Transformer reuses existing blob for unchanged RV and renders asynchronously for changed/new RVs.
	tf := ms.Transformer()
	rA, err := tf(svc("a", "10"))
	if err != nil {
		t.Fatal(err)
	}
	rC, err := tf(svc("c", "30"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.Replace([]any{rA, rC}, "30"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("after WatchList Replace calls = %d, want 3", got)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("storedUIDs = %v, want [a c]", got)
	}

	// Plain List Replace skips unchanged "a" (rv=10), updates changed "c" (rv=31), adds "e" (rv=32).
	if err := ms.Replace([]any{svc("a", "10"), svc("c", "31"), svc("e", "32")}, "32"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("after plain List Replace calls = %d, want 5", got)
	}

	// Duplicate UIDs in the same Replace list with changing RVs apply strictly in list order
	// (including reverting back to the pre-Replace RV while an earlier change is still in flight).
	if err := ms.Replace([]any{svc("a", "9"), svc("a", "10"), svc("c", "31")}, "33"); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := NewMetricsWriter("services", ms).WriteAll(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `uid="a",rv="10"`) || strings.Contains(out.String(), `uid="a",rv="9"`) {
		t.Fatalf("expected duplicate UID in Replace to finish at rv=10, got:\n%s", out.String())
	}

	// Empty, leading-zero, non-numeric, and uint64-overflow RVs never deduplicate.
	beforeNonNumeric := calls.Load()
	for _, rv := range []string{"", "01", "v1", "99999999999999999999999"} {
		uid := types.UID("nonnum-" + rv)
		if err := ms.Add(svc(uid, rv)); err != nil {
			t.Fatal(err)
		}
		if err := ms.Add(svc(uid, rv)); err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load() - beforeNonNumeric; got != 8 {
		t.Fatalf("non-canonical RVs generated %d times, want 8 (no deduplication)", got)
	}

	// Generation wraparound resets shard generations safely without losing objects.
	ms.replaceGen = math.MaxUint32 - 1
	if err := ms.Replace([]any{svc("a", "10")}, "34"); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("after gen wraparound Replace storedUIDs = %v, want [a]", got)
	}
}

func TestReplaceObjectLimitWithRVAndRenderedObjects(t *testing.T) {
	genFunc := func(obj any) []metric.FamilyInterface {
		o, _ := meta.Accessor(obj)
		return []metric.FamilyInterface{&metric.Family{
			Name: "kube_service_info",
			Metrics: []*metric.Metric{{
				LabelKeys:   []string{"uid", "rv"},
				LabelValues: []string{string(o.GetUID()), o.GetResourceVersion()},
				Value:       1,
			}},
		}}
	}
	svc := func(id, rv string) *v1.Service {
		return &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: "default", UID: types.UID(id), ResourceVersion: rv}}
	}

	var dropped int
	ms := NewMetricsStore([]string{"# HELP kube_service_info info\n# TYPE kube_service_info gauge"}, genFunc, WithObjectLimit(2, func() { dropped++ }))

	// Initial Replace with duplicates and overflow.
	if err := ms.Replace([]any{svc("a", "1"), svc("a", "1"), svc("b", "1"), svc("c", "1"), svc("c", "1")}, "1"); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("initial Replace storedUIDs = %v, want [a b]", got)
	}
	if ms.objectCount != 2 || dropped != 2 {
		t.Fatalf("objectCount=%d dropped=%d, want 2 and 2", ms.objectCount, dropped)
	}

	// Relist via Transformer reusing unchanged "b", evicting "a", admitting "c", dropping "d".
	tf := ms.Transformer()
	rB, _ := tf(svc("b", "1"))
	rC, _ := tf(svc("c", "2"))
	rD, _ := tf(svc("d", "2"))
	if err := ms.Replace([]any{rB, rC, rD}, "2"); err != nil {
		t.Fatal(err)
	}
	if got := storedUIDs(ms); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("after Transformer Replace storedUIDs = %v, want [b c]", got)
	}
	if ms.objectCount != 2 || dropped != 3 {
		t.Fatalf("after Transformer Replace objectCount=%d dropped=%d, want 2 and 3", ms.objectCount, dropped)
	}
}

func TestShardedStoreConcurrentAccess(t *testing.T) {
	headers := []string{
		"# HELP kube_pod_info info\n# TYPE kube_pod_info info",
		"# HELP kube_pod_status_ready ready\n# TYPE kube_pod_status_ready gauge",
	}
	genFunc := func(obj any) []metric.FamilyInterface {
		o, _ := meta.Accessor(obj)
		uid := string(o.GetUID())
		return []metric.FamilyInterface{
			&metric.Family{
				Name: "kube_pod_info",
				Metrics: []*metric.Metric{{
					LabelKeys:   []string{"namespace", "pod", "uid"},
					LabelValues: []string{o.GetNamespace(), o.GetName(), uid},
					Value:       1,
				}},
			},
			&metric.Family{
				Name: "kube_pod_status_ready",
				Metrics: []*metric.Metric{{
					LabelKeys:   []string{"namespace", "pod", "uid", "rv"},
					LabelValues: []string{o.GetNamespace(), o.GetName(), uid, o.GetResourceVersion()},
					Value:       1,
				}},
			},
		}
	}

	ms := NewMetricsStore(headers, genFunc)
	baseWriter := NewMetricsWriter("pods", ms)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Start concurrent scrapers using cloned writers from SanitizeHeaders in both formats.
	for scraper := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			fmtType := expfmt.NewFormat(expfmt.TypeTextPlain)
			if id%2 == 1 {
				fmtType = expfmt.NewFormat(expfmt.TypeOpenMetrics)
			}
			for ctx.Err() == nil {
				sanitized := SanitizeHeaders(fmtType, MetricsWriterList{baseWriter})
				var buf strings.Builder
				if err := sanitized[0].WriteAll(&buf); err != nil {
					errCh <- err
					return
				}
			}
		}(scraper)
	}

	// Simulate reflector mutations on a single writer goroutine: Add, Update, Delete, and Replace.
	for round := range 20 {
		list := make([]any, 0, 40)
		for i := range 40 {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            fmt.Sprintf("pod-%d", i),
					Namespace:       "default",
					UID:             types.UID(fmt.Sprintf("uid-%d", i)),
					ResourceVersion: fmt.Sprintf("%d", round*100+i%5),
				},
			}
			if round%2 == 0 {
				if err := ms.Add(pod); err != nil {
					t.Fatal(err)
				}
			}
			list = append(list, pod)
		}
		if round%3 == 0 {
			tf := ms.Transformer()
			for i, o := range list {
				r, err := tf(o)
				if err != nil {
					t.Fatal(err)
				}
				list[i] = r
			}
		}
		if err := ms.Replace(list, fmt.Sprintf("%d", (round+1)*100)); err != nil {
			t.Fatal(err)
		}
		if err := ms.Delete(&v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-0", ResourceVersion: fmt.Sprintf("%d", (round+1)*100+1)}}); err != nil {
			t.Fatal(err)
		}
	}

	cancel()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent scraper error: %v", err)
	}
}

func TestRelistParityAndZeroDisappearance(t *testing.T) {
	headers := []string{
		"# HELP kube_pod_info info\n# TYPE kube_pod_info gauge",
		"# HELP kube_pod_rv rv\n# TYPE kube_pod_rv gauge",
	}
	genFunc := func(obj any) []metric.FamilyInterface {
		o, _ := meta.Accessor(obj)
		return []metric.FamilyInterface{
			&metric.Family{
				Name: "kube_pod_info",
				Metrics: []*metric.Metric{{
					LabelKeys:   []string{"namespace", "pod"},
					LabelValues: []string{o.GetNamespace(), o.GetName()},
					Value:       1,
				}},
			},
			&metric.Family{
				Name: "kube_pod_rv",
				Metrics: []*metric.Metric{{
					LabelKeys:   []string{"namespace", "pod", "rv"},
					LabelValues: []string{o.GetNamespace(), o.GetName(), o.GetResourceVersion()},
					Value:       1,
				}},
			},
		}
	}

	runMode := func(t *testing.T, watchList bool) string {
		t.Helper()
		clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, watchList)

		ms := NewMetricsStore(headers, genFunc)
		mw := NewMetricsWriter("pods", ms)

		pod := func(name, rv string) *v1.Pod {
			return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID("uid-" + name), ResourceVersion: rv}}
		}

		var syncNum atomic.Int32
		watchClosed := make(chan struct{})
		lw := &cache.ListWatch{
			ListWithContextFunc: func(_ context.Context, _ metav1.ListOptions) (runtime.Object, error) {
				n := syncNum.Add(1)
				if n == 1 {
					return &v1.PodList{
						ListMeta: metav1.ListMeta{ResourceVersion: "10"},
						Items:    []v1.Pod{*pod("survivor", "1"), *pod("ephemeral", "2")},
					}, nil
				}
				return &v1.PodList{
					ListMeta: metav1.ListMeta{ResourceVersion: "20"},
					Items:    []v1.Pod{*pod("survivor", "1"), *pod("added", "15")},
				}, nil
			},
			WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
				fw := watch.NewFake()
				if opts.SendInitialEvents != nil && *opts.SendInitialEvents {
					n := syncNum.Add(1)
					go func() {
						if n == 1 {
							fw.Add(pod("survivor", "1"))
							fw.Add(pod("ephemeral", "2"))
							fw.Action(watch.Bookmark, &v1.Pod{
								ObjectMeta: metav1.ObjectMeta{
									ResourceVersion: "10",
									Annotations:     map[string]string{metav1.InitialEventsAnnotationKey: "true"},
								},
							})
							<-watchClosed
							fw.Stop()
							return
						}
						fw.Add(pod("survivor", "1"))
						fw.Add(pod("added", "15"))
						fw.Action(watch.Bookmark, &v1.Pod{
							ObjectMeta: metav1.ObjectMeta{
								ResourceVersion: "20",
								Annotations:     map[string]string{metav1.InitialEventsAnnotationKey: "true"},
							},
						})
					}()
					return fw, nil
				}
				// Plain List watch stream: stop first watch when signalled to trigger relist.
				if syncNum.Load() == 1 {
					go func() {
						<-watchClosed
						fw.Stop()
					}()
				}
				return fw, nil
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

		if err := wait.PollUntilContextTimeout(ctx, 5*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
			return ms.LastStoreSyncResourceVersion() == "10", nil
		}); err != nil {
			t.Fatalf("initial sync did not reach rv 10: %v", err)
		}

		// Continuously scrape during relist and verify survivor never disappears.
		scrapeCtx, stopScrape := context.WithCancel(ctx)
		disappeared := make(chan string, 1)
		var scrapeWG sync.WaitGroup
		scrapeWG.Add(1)
		go func() {
			defer scrapeWG.Done()
			for scrapeCtx.Err() == nil {
				var sb strings.Builder
				if err := mw.WriteAll(&sb); err != nil {
					disappeared <- err.Error()
					return
				}
				if !strings.Contains(sb.String(), `kube_pod_info{namespace="default",pod="survivor"} 1`) {
					disappeared <- sb.String()
					return
				}
			}
		}()

		// Trigger relist by closing the first watch stream.
		close(watchClosed)
		if err := wait.PollUntilContextTimeout(ctx, 5*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
			return ms.LastStoreSyncResourceVersion() == "20", nil
		}); err != nil {
			stopScrape()
			scrapeWG.Wait()
			t.Fatalf("relist did not reach rv 20: %v", err)
		}

		stopScrape()
		scrapeWG.Wait()
		select {
		case msg := <-disappeared:
			t.Fatalf("surviving pod disappeared during relist:\n%s", msg)
		default:
		}

		var out strings.Builder
		if err := mw.WriteAll(&out); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	}

	watchListOut := runMode(t, true)
	plainListOut := runMode(t, false)
	if watchListOut != plainListOut {
		t.Fatalf("WatchList vs plain List output mismatch:\nWatchList:\n%s\nPlainList:\n%s", watchListOut, plainListOut)
	}
	if !strings.Contains(watchListOut, `pod="survivor"`) || !strings.Contains(watchListOut, `pod="added"`) || strings.Contains(watchListOut, `pod="ephemeral"`) {
		t.Fatalf("unexpected final relist output:\n%s", watchListOut)
	}
}

type failAfterNWriter struct {
	limit  int
	writes int
	err    error
}

func (f *failAfterNWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > f.limit {
		return 0, f.err
	}
	return len(p), nil
}

func TestWriteAllReturnsImmediatelyOnWriteError(t *testing.T) {
	headers := []string{"# HELP kube_test_metric test\n# TYPE kube_test_metric gauge"}
	genFunc := func(obj any) []metric.FamilyInterface {
		o, _ := meta.Accessor(obj)
		return []metric.FamilyInterface{&metric.Family{
			Name: "kube_test_metric",
			Metrics: []*metric.Metric{{
				LabelKeys:   []string{"namespace", "pod", "pad"},
				LabelValues: []string{"default", string(o.GetUID()), strings.Repeat("x", 128)},
				Value:       1,
			}},
		}}
	}
	ms := NewMetricsStore(headers, genFunc)
	for i := range 2000 {
		if err := ms.Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(fmt.Sprintf("p-%d", i)), ResourceVersion: "1"}}); err != nil {
			t.Fatal(err)
		}
	}

	sentinel := errors.New("client disconnected")
	fw := &failAfterNWriter{limit: 1, err: sentinel}
	err := NewMetricsWriter("pods", ms).WriteAll(fw)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected error wrapping %v, got %v", sentinel, err)
	}
	if fw.writes != 2 {
		t.Fatalf("expected WriteAll to stop on first write error (2 Write calls), got %d", fw.writes)
	}
}
