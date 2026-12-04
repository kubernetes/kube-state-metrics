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
	"strconv"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	testingclock "k8s.io/utils/clock/testing"

	"k8s.io/kube-state-metrics/v2/pkg/metric"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
)

func TestMemoryReleaserDebounces(t *testing.T) {
	const delay = time.Second
	fakeClock := testingclock.NewFakeClock(time.Now())
	var released int
	r := newMemoryReleaserWith(fakeClock, delay, func() { released++ })

	// The fake clock runs the release synchronously in Step. It also sends on
	// the timer's channel, which holds one value and must be drained before
	// the timer can fire again.
	step := func(d time.Duration, want int) {
		t.Helper()
		fakeClock.Step(d)
		select {
		case <-r.timer.C():
		default:
		}
		if released != want {
			t.Fatalf("expected %d releases, got %d", want, released)
		}
	}

	// Stores finishing their syncs within the delay of each other share one
	// release.
	for range 5 {
		r.schedule()
		step(delay/2, 0)
	}
	step(delay/2, 1)
	step(10*delay, 1)

	// A later sync, such as of a store built on a config change, releases again.
	r.schedule()
	step(delay, 2)
}

// A store schedules a release on its first successful list only: a store whose
// watch keeps failing relists every few seconds and must not force a GC each
// time. A store built later, such as on a config change, schedules its own.
func TestStoreOptionsReleaseMemoryOncePerStore(t *testing.T) {
	const delay = time.Second
	fakeClock := testingclock.NewFakeClock(time.Now())
	var released int
	b := NewBuilder()
	b.memoryReleaser = newMemoryReleaserWith(fakeClock, delay, func() { released++ })

	step := func(want int) {
		t.Helper()
		fakeClock.Step(delay)
		select {
		case <-b.memoryReleaser.timer.C():
		default:
		}
		if released != want {
			t.Fatalf("expected %d releases, got %d", want, released)
		}
	}
	newStore := func() *metricsstore.MetricsStore {
		return metricsstore.NewMetricsStore([]string{}, func(any) []metric.FamilyInterface { return nil }, b.storeOptions(&v1.Pod{}, 0)...)
	}
	list := func(s *metricsstore.MetricsStore, resourceVersion int) {
		t.Helper()
		if err := s.Replace([]any{&v1.Pod{}}, strconv.Itoa(resourceVersion)); err != nil {
			t.Fatal(err)
		}
	}

	first := newStore()
	list(first, 1)
	step(1)
	for rv := 2; rv <= 4; rv++ {
		list(first, rv)
		step(1)
	}

	second := newStore()
	list(second, 1)
	step(2)
	list(first, 5)
	list(second, 2)
	step(2)
}

// A store's replace hook must not read the builder's releaser, which
// WithReleaseMemoryAfterInitialSync replaces if a ConfigureStore callback
// applies it again while the store relists. Run with -race.
func TestStoreOptionsDoNotReadTheBuilderAfterwards(t *testing.T) {
	b := NewBuilder()
	b.memoryReleaser = newMemoryReleaserWith(testingclock.NewFakeClock(time.Now()), time.Second, func() {})
	s := metricsstore.NewMetricsStore([]string{}, func(any) []metric.FamilyInterface { return nil }, b.storeOptions(&v1.Pod{}, 0)...)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for rv := range 100 {
			if err := s.Replace([]any{&v1.Pod{}}, strconv.Itoa(rv)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 100 {
		b.WithReleaseMemoryAfterInitialSync()
	}
	<-done
}
