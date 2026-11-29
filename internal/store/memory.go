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
	"runtime/debug"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

// releaseMemoryDelay is how long no store may finish a list before the memory
// freed by the lists is returned to the operating system. The stores of one
// build finish their initial lists within this window of each other, so their
// memory is returned once rather than once per store.
const releaseMemoryDelay = 5 * time.Second

// memoryReleaser returns memory to the operating system after the stores
// finish listing their resources.
//
// A full list holds every listed object at once, and the heap grows to fit
// them. Once the store keeps only the generated metrics, most of that heap is
// free, but the Go runtime keeps it mapped: the GC does not run again until
// the heap reaches twice the live heap, and a GOMEMLIMIT above the current
// usage does not make the scavenger return it. The process would keep its
// peak resident memory until the next large allocation.
type memoryReleaser struct {
	delay   time.Duration
	release func()

	mu    sync.Mutex
	timer *time.Timer
}

func newMemoryReleaser() *memoryReleaser {
	return &memoryReleaser{delay: releaseMemoryDelay, release: releaseMemory}
}

// schedule returns memory to the operating system once delay has passed
// without another call. A nil memoryReleaser does nothing.
func (r *memoryReleaser) schedule() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.timer == nil {
		r.timer = time.AfterFunc(r.delay, r.release)
		return
	}
	r.timer.Reset(r.delay)
}

func releaseMemory() {
	start := time.Now()
	debug.FreeOSMemory()
	klog.V(2).InfoS("Returned free memory to the operating system after listing resources", "duration", time.Since(start))
}
