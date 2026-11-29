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
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryReleaserDebounces(t *testing.T) {
	var released atomic.Int32
	r := &memoryReleaser{delay: 50 * time.Millisecond, release: func() { released.Add(1) }}

	waitFor := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for released.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("expected %d releases, got %d", want, released.Load())
			}
			time.Sleep(5 * time.Millisecond)
		}
		// No further release may follow the ones expected.
		time.Sleep(4 * r.delay)
		if got := released.Load(); got != want {
			t.Fatalf("expected %d releases, got %d", want, got)
		}
	}

	// Stores finishing their lists within the delay share one release.
	for range 5 {
		r.schedule()
	}
	waitFor(1)

	// A later list, such as a relist, releases again.
	r.schedule()
	waitFor(2)
}

func TestMemoryReleaserNil(_ *testing.T) {
	var r *memoryReleaser
	r.schedule()
}
