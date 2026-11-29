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
	"testing"
	"time"

	testingclock "k8s.io/utils/clock/testing"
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
