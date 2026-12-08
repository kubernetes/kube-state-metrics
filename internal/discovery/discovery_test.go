/*
	Copyright 2023 The Kubernetes Authors All rights reserved.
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

package discovery

import (
	"cmp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

func TestGVKMapsResolveGVK(t *testing.T) {
	type testcase struct {
		desc    string
		gvkmaps *CRDiscoverer
		gvk     schema.GroupVersionKind
		want    []groupVersionKindPlural
	}
	testcases := []testcase{
		{
			desc: "variable version and kind",
			gvkmaps: &CRDiscoverer{
				Map: map[string]map[string][]kindPlural{
					"apps": {
						"v1": {
							kindPlural{
								Kind:   "Deployment",
								Plural: "deployments",
							},
							kindPlural{
								Kind:   "StatefulSet",
								Plural: "statefulsets",
							},
						},
					},
				},
			},
			gvk: schema.GroupVersionKind{Group: "apps", Version: "*", Kind: "*"},
			want: []groupVersionKindPlural{
				{
					Group: "apps", Version: "v1", Kind: "Deployment",
					Plural: "deployments",
				},
				{
					Group: "apps", Version: "v1", Kind: "StatefulSet",
					Plural: "statefulsets",
				},
			},
		},
		{
			desc: "variable version",
			gvkmaps: &CRDiscoverer{
				Map: map[string]map[string][]kindPlural{
					"testgroup": {
						"v1": {
							kindPlural{
								Kind:   "TestObject1",
								Plural: "testobjects1",
							},
							kindPlural{
								Kind:   "TestObject2",
								Plural: "testobjects2",
							},
						},
						"v1alpha1": {
							kindPlural{
								Kind:   "TestObject1",
								Plural: "testobjects1",
							},
						},
					},
				},
			},
			gvk: schema.GroupVersionKind{Group: "testgroup", Version: "*", Kind: "TestObject1"},
			want: []groupVersionKindPlural{
				{
					Group: "testgroup", Version: "v1", Kind: "TestObject1",
					Plural: "testobjects1",
				},
				{
					Group: "testgroup", Version: "v1alpha1", Kind: "TestObject1",
					Plural: "testobjects1",
				},
			},
		},
		{
			desc: "variable kind",
			gvkmaps: &CRDiscoverer{
				Map: map[string]map[string][]kindPlural{
					"testgroup": {
						"v1": {
							kindPlural{
								Kind:   "TestObject1",
								Plural: "testobjects1",
							},
							kindPlural{
								Kind:   "TestObject2",
								Plural: "testobjects2",
							},
						},
						"v1alpha1": {
							kindPlural{
								Kind:   "TestObject1",
								Plural: "testobjects1",
							},
						},
					},
				},
			},
			gvk: schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "*"},
			want: []groupVersionKindPlural{
				{
					Group: "testgroup", Version: "v1", Kind: "TestObject1",
					Plural: "testobjects1",
				},
				{
					Group: "testgroup", Version: "v1", Kind: "TestObject2",
					Plural: "testobjects2",
				},
			},
		},
		{
			desc: "fixed version and kind",
			gvkmaps: &CRDiscoverer{
				Map: map[string]map[string][]kindPlural{
					"testgroup": {
						"v1": {
							kindPlural{
								Kind:   "TestObject1",
								Plural: "testobjects1",
							},
							kindPlural{
								Kind:   "TestObject2",
								Plural: "testobjects2",
							},
						},
						"v1alpha1": {
							kindPlural{
								Kind:   "TestObject1",
								Plural: "testobjects1",
							},
						},
					},
				},
			},
			gvk: schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "TestObject1"},
			want: []groupVersionKindPlural{
				{
					Group: "testgroup", Version: "v1", Kind: "TestObject1",
					Plural: "testobjects1",
				},
			},
		},
		{
			desc: "fixed version and kind, no matching cache entry",
			gvkmaps: &CRDiscoverer{
				Map: map[string]map[string][]kindPlural{
					"testgroup": {
						"v1": {
							kindPlural{
								Kind:   "TestObject2",
								Plural: "testobjects2",
							},
						},
					},
				},
			},
			gvk:  schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "TestObject1"},
			want: nil,
		},
	}
	for _, tc := range testcases {
		got, err := tc.gvkmaps.ResolveGVKToGVKPs(tc.gvk)
		if err != nil {
			t.Errorf("testcase: %s: got error %v", tc.desc, err)
		}
		// Sort got and tc.want to ensure the order of the elements.
		slices.SortFunc(got, func(a, b groupVersionKindPlural) int {
			return cmp.Compare(a.String(), b.String())
		})
		slices.SortFunc(tc.want, func(a, b groupVersionKindPlural) int {
			return cmp.Compare(a.String(), b.String())
		})
		if !slices.Equal(got, tc.want) {
			t.Errorf("testcase: %s: got %v, want %v", tc.desc, got, tc.want)
		}
	}
}

func TestResolveGVKToGVKPsMissingWarnDedup(t *testing.T) {
	missing := schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "TestObject1"}
	r := &CRDiscoverer{
		Map: map[string]map[string][]kindPlural{
			"testgroup": {"v1": {kindPlural{Kind: "TestObject2", Plural: "testobjects2"}}},
		},
	}

	// First miss records the warning; the key is tracked.
	if !r.markMissingGVKWarned(missing) {
		t.Fatalf("expected first markMissingGVKWarned to report true")
	}
	// Subsequent misses must not re-warn until the GVK is resolved.
	if r.markMissingGVKWarned(missing) {
		t.Errorf("expected repeated markMissingGVKWarned to report false")
	}

	// Once the CRD appears, resolving it clears the warning state.
	r.SafeWrite(func() {
		r.Map["testgroup"]["v1"] = append(r.Map["testgroup"]["v1"], kindPlural{Kind: "TestObject1", Plural: "testobjects1"})
	})
	if _, err := r.ResolveGVKToGVKPs(missing); err != nil {
		t.Fatalf("unexpected error resolving present GVK: %v", err)
	}
	r.SafeRead(func() {
		if _, ok := r.warnedMissingGVKs[missing.String()]; ok {
			t.Errorf("expected warning to be cleared after successful resolution")
		}
	})

	// After the CRD disappears again, a fresh warning is emitted.
	r.SafeWrite(func() {
		r.Map["testgroup"]["v1"] = []kindPlural{{Kind: "TestObject2", Plural: "testobjects2"}}
	})
	if !r.markMissingGVKWarned(missing) {
		t.Errorf("expected warning to fire again after the GVK disappeared")
	}
}

func TestExtractGVKPs(t *testing.T) {
	// crd builds a minimal CRD object, one entry per version. A nil `served`
	// leaves the field out entirely, mimicking an object that predates it.
	crd := func(versions ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{
				"group": "testgroup",
				"names": map[string]any{
					"kind":   "TestObject",
					"plural": "testobjects",
				},
				"versions": versions,
			},
		}}
	}
	version := func(name string, served any) any {
		v := map[string]any{"name": name}
		if served != nil {
			v["served"] = served
		}
		return v
	}
	gvkp := func(v string) groupVersionKindPlural {
		return groupVersionKindPlural{
			Group: "testgroup", Version: v, Kind: "TestObject",
			Plural: "testobjects",
		}
	}

	testcases := []struct {
		desc string
		obj  any
		want []groupVersionKindPlural
	}{
		{
			desc: "all versions served",
			obj:  crd(version("v1", true), version("v1beta1", true)),
			want: []groupVersionKindPlural{gvkp("v1"), gvkp("v1beta1")},
		},
		{
			desc: "non-served versions are skipped",
			obj:  crd(version("v1", true), version("v1beta1", false)),
			want: []groupVersionKindPlural{gvkp("v1")},
		},
		{
			desc: "no served versions",
			obj:  crd(version("v1alpha1", false), version("v1beta1", false)),
			want: []groupVersionKindPlural{},
		},
		{
			desc: "missing served field defaults to served",
			obj:  crd(version("v1", nil)),
			want: []groupVersionKindPlural{gvkp("v1")},
		},
		{
			// served is present but unreadable, so whether the API server would
			// serve this version is unknown. Skip it rather than start a
			// reflector that may never succeed.
			desc: "non-boolean served field is skipped",
			obj:  crd(version("v1", "false"), version("v2", true)),
			want: []groupVersionKindPlural{gvkp("v2")},
		},
		{
			desc: "tombstoned object is unwrapped",
			obj:  cache.DeletedFinalStateUnknown{Key: "testobjects.testgroup", Obj: crd(version("v1", true), version("v1beta1", false))},
			want: []groupVersionKindPlural{gvkp("v1")},
		},
		{
			desc: "unexpected type yields no GVKPs",
			obj:  "not-a-crd",
			want: nil,
		},
		// Every field below is required on apiextensions.k8s.io/v1, so the API
		// server would reject these. They are covered because extractGVKPs runs
		// on the informer goroutine, where a failed type assertion is an
		// unrecovered panic rather than a skipped object.
		{
			desc: "no spec",
			obj:  &unstructured.Unstructured{Object: map[string]any{}},
			want: nil,
		},
		{
			desc: "spec is not an object",
			obj:  &unstructured.Unstructured{Object: map[string]any{"spec": "nope"}},
			want: nil,
		},
		{
			desc: "no group",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"names": map[string]any{"kind": "K", "plural": "ks"}},
			}},
			want: nil,
		},
		{
			desc: "no names",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{"group": "g"},
			}},
			want: nil,
		},
		{
			desc: "no versions",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{
					"group": "g",
					"names": map[string]any{"kind": "K", "plural": "ks"},
				},
			}},
			want: nil,
		},
		{
			desc: "a malformed version is skipped, the rest are kept",
			obj: &unstructured.Unstructured{Object: map[string]any{
				"spec": map[string]any{
					"group": "testgroup",
					"names": map[string]any{"kind": "TestObject", "plural": "testobjects"},
					"versions": []any{
						"not-an-object",
						map[string]any{"served": true},
						map[string]any{"name": "v1", "served": true},
					},
				},
			}},
			want: []groupVersionKindPlural{gvkp("v1")},
		},
	}
	for _, tc := range testcases {
		got := extractGVKPs(tc.obj)
		if !slices.Equal(got, tc.want) {
			t.Errorf("testcase: %s: got %v, want %v", tc.desc, got, tc.want)
		}
	}
}

// The CRD informer's handlers write the cache while the discovery poll resolves
// configured GVKs against it. Both must go through the lock: a concurrent map
// read and write is a fatal runtime throw, not a recoverable panic. Run under
// -race, which CI already does for unit tests.
func TestResolveGVKToGVKPsIsRaceFree(t *testing.T) {
	r := &CRDiscoverer{}
	gvk := schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "TestObject"}
	gvkp := groupVersionKindPlural{GroupVersionKind: gvk, Plural: "testobjects"}

	const iterations = 200
	var wg sync.WaitGroup

	// Stand in for the informer's event handlers.
	wg.Go(func() {
		for range iterations {
			r.SafeWrite(func() { r.AppendToMap(gvkp) })
			r.SafeWrite(func() { r.RemoveFromMap(gvkp) })
		}
	})

	// Stand in for the discovery poll resolving configured resources, covering
	// the fixed lookup and all three wildcard paths.
	for _, q := range []schema.GroupVersionKind{
		{Group: "testgroup", Version: "v1", Kind: "TestObject"},
		{Group: "testgroup", Version: "v1", Kind: "*"},
		{Group: "testgroup", Version: "*", Kind: "TestObject"},
		{Group: "testgroup", Version: "*", Kind: "*"},
	} {
		wg.Add(1)
		go func(q schema.GroupVersionKind) {
			defer wg.Done()
			for range iterations {
				if _, err := r.ResolveGVKToGVKPs(q); err != nil {
					t.Errorf("resolving %v: %v", q, err)
					return
				}
			}
		}(q)
	}

	wg.Wait()
}

func testCRD(versions ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"group": "example.com",
			"names": map[string]any{
				"kind":   "Foo",
				"plural": "foos",
			},
			"versions": versions,
		},
	}}
}

func testCRDVersion(name string, served any) any {
	v := map[string]any{"name": name}
	if served != nil {
		v["served"] = served
	}
	return v
}

func TestCRDUpdateAllUnservedVersionsTearsDown(t *testing.T) {
	gvkp := groupVersionKindPlural{Group: "example.com", Version: "v1", Kind: "Foo", Plural: "foos"}
	r := &CRDiscoverer{}
	if !r.AppendToMap(gvkp) {
		t.Fatal("expected AppendToMap to register GVKP")
	}
	ch := r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()]
	revision := r.cacheRevision

	newGVKPs := extractGVKPs(testCRD(testCRDVersion("v1", false)))
	if newGVKPs == nil {
		t.Fatal("all-unserved extract must return a non-nil empty slice")
	}
	if len(newGVKPs) != 0 {
		t.Fatalf("all-unserved extract must be empty, got %#v", newGVKPs)
	}

	if !r.applyCRDUpdate([]groupVersionKindPlural{gvkp}, newGVKPs) {
		t.Fatal("expected all-unserved update to tear down cached GVKs")
	}
	if _, ok := r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()]; ok {
		t.Fatal("expected stop channel to be removed")
	}
	select {
	case <-ch:
	default:
		t.Fatal("expected stop channel to be closed")
	}
	if r.cacheRevision <= revision {
		t.Fatalf("expected revision to advance: before=%d after=%d", revision, r.cacheRevision)
	}
	if !r.WasUpdated {
		t.Fatal("expected WasUpdated after all-unserved teardown")
	}
}

func TestCRDUpdateUnservedPlusMalformedSkipsTeardown(t *testing.T) {
	gvkp := groupVersionKindPlural{Group: "example.com", Version: "v1", Kind: "Foo", Plural: "foos"}
	r := &CRDiscoverer{}
	if !r.AppendToMap(gvkp) {
		t.Fatal("expected AppendToMap to register GVKP")
	}
	ch := r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()]
	revision := r.cacheRevision

	newGVKPs := extractGVKPs(testCRD(testCRDVersion("v1", false), "not-an-object"))
	if newGVKPs != nil {
		t.Fatalf("mixed unserved+malformed extract must be nil, got %#v", newGVKPs)
	}

	if r.applyCRDUpdate([]groupVersionKindPlural{gvkp}, newGVKPs) {
		t.Fatal("expected mixed unserved+malformed update to be ignored")
	}
	if r.GVKToReflectorStopChanMap[gvkp.GroupVersionKind.String()] != ch {
		t.Fatal("stop channel changed on mixed unserved+malformed update")
	}
	select {
	case <-ch:
		t.Fatal("stop channel was closed on mixed unserved+malformed update")
	default:
	}
	if r.cacheRevision != revision {
		t.Fatalf("cache revision changed: got %d, want %d", r.cacheRevision, revision)
	}
	if r.WasUpdated {
		t.Fatal("WasUpdated set on mixed unserved+malformed update")
	}
}

func TestApplyCRDUpdateSkipsUnchangedServedSet(t *testing.T) {
	version := func(name string, served bool) any {
		return map[string]any{"name": name, "served": served}
	}
	crd := func(versions ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"spec": map[string]any{
				"group": "testgroup",
				"names": map[string]any{
					"kind":   "TestObject",
					"plural": "testobjects",
				},
				"versions": versions,
			},
		}}
	}

	original := crd(version("v1", true), version("v1beta1", false))
	r := &CRDiscoverer{
		CRDsUpdateEventsCounter: prometheus.NewCounter(prometheus.CounterOpts{Name: "crd_updates_total"}),
	}
	r.AppendToMap(extractGVKPs(original)...)
	ch := r.GVKToReflectorStopChanMap[schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "TestObject"}.String()]

	applyUpdate := func(oldObj, newObj *unstructured.Unstructured) {
		r.SafeWrite(func() {
			r.applyCRDUpdate(extractGVKPs(oldObj), extractGVKPs(newObj))
			r.CRDsUpdateEventsCounter.Inc()
		})
	}

	bumped := original.DeepCopy()
	bumped.Object["metadata"] = map[string]any{"resourceVersion": "9"}
	bumped.Object["status"] = map[string]any{"acceptedNames": map[string]any{"kind": "TestObject"}}
	applyUpdate(original, bumped)
	if r.WasUpdated {
		t.Fatal("status-only CRD update marked the cache dirty")
	}
	if r.GVKToReflectorStopChanMap[schema.GroupVersionKind{Group: "testgroup", Version: "v1", Kind: "TestObject"}.String()] != ch {
		t.Fatal("status-only update replaced the stop channel")
	}

	// Same served versions, listed in the other order.
	applyUpdate(bumped, crd(version("v1beta1", false), version("v1", true)))
	if r.WasUpdated {
		t.Fatal("reordered versions with the same served set marked the cache dirty")
	}
	if got := testutil.ToFloat64(r.CRDsUpdateEventsCounter); got != 2 {
		t.Fatalf("update counter = %v, want 2", got)
	}

	applyUpdate(original, crd(version("v1", true), version("v1beta1", true)))
	if !r.WasUpdated {
		t.Fatal("serving an additional version did not mark the cache dirty")
	}
	got, err := r.ResolveGVKToGVKPs(schema.GroupVersionKind{Group: "testgroup", Version: "*", Kind: "TestObject"})
	if err != nil {
		t.Fatalf("resolving updated GVK: %v", err)
	}
	want := []string{"v1", "v1beta1"}
	var gotVersions []string
	for _, gvkp := range got {
		gotVersions = append(gotVersions, gvkp.Version)
	}
	slices.Sort(gotVersions)
	if !slices.Equal(gotVersions, want) {
		t.Fatalf("served versions = %v, want %v", gotVersions, want)
	}
}

func TestRetryBackoff(t *testing.T) {
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{failures: 1, want: Interval},
		{failures: 2, want: 2 * Interval},
		{failures: 3, want: 4 * Interval},
		{failures: 7, want: 64 * Interval},
		{failures: 8, want: maxRetryBackoff},
		{failures: 1000, want: maxRetryBackoff},
	}
	for _, tc := range tests {
		if got := retryBackoff(tc.failures); got != tc.want {
			t.Errorf("retryBackoff(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}
}

func TestExtractGVKPsScope(t *testing.T) {
	crd := func(scope any) *unstructured.Unstructured {
		spec := map[string]any{
			"group":    "testgroup",
			"names":    map[string]any{"kind": "TestObject", "plural": "testobjects"},
			"versions": []any{map[string]any{"name": "v1", "served": true}},
		}
		if scope != nil {
			spec["scope"] = scope
		}
		return &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	}

	testcases := []struct {
		desc  string
		scope any
		want  bool
	}{
		{desc: "cluster-scoped", scope: "Cluster", want: true},
		{desc: "namespaced", scope: "Namespaced", want: false},
		{desc: "missing scope stays namespaced", scope: nil, want: false},
		{desc: "non-string scope stays namespaced", scope: 1, want: false},
	}
	for _, tc := range testcases {
		got := extractGVKPs(crd(tc.scope))
		if len(got) != 1 {
			t.Fatalf("testcase: %s: got %d GVKPs, want 1", tc.desc, len(got))
		}
		if got[0].ClusterScoped != tc.want {
			t.Errorf("testcase: %s: got ClusterScoped=%t, want %t", tc.desc, got[0].ClusterScoped, tc.want)
		}
	}
}

func TestResolveGVKToGVKPsKeepsScope(t *testing.T) {
	r := &CRDiscoverer{
		Map: map[string]map[string][]kindPlural{
			"karpenter.sh": {
				"v1": {
					{Kind: "NodeClaim", Plural: "nodeclaims", ClusterScoped: true},
				},
			},
		},
	}
	for _, gvk := range []schema.GroupVersionKind{
		{Group: "karpenter.sh", Version: "v1", Kind: "NodeClaim"},
		{Group: "karpenter.sh", Version: "v1", Kind: "*"},
		{Group: "karpenter.sh", Version: "*", Kind: "NodeClaim"},
		{Group: "karpenter.sh", Version: "*", Kind: "*"},
	} {
		got, err := r.ResolveGVKToGVKPs(gvk)
		if err != nil {
			t.Fatalf("%v: unexpected error: %v", gvk, err)
		}
		if len(got) != 1 || !got[0].ClusterScoped {
			t.Errorf("%v: got %+v, want one cluster-scoped GVKP", gvk, got)
		}
	}
}
