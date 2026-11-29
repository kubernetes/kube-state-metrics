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
	"k8s.io/utils/clock"
)

// releaseMemoryDelay is how long no store may finish its initial sync before
// memory is returned, so that the stores of one build share a single release.
const releaseMemoryDelay = 5 * time.Second

// memoryReleaser returns memory to the operating system after the stores'
// initial syncs. A list holds every object of the resource at once; without a
// release, the runtime keeps that peak mapped after the store dropped the
// objects, even below GOMEMLIMIT.
type memoryReleaser struct {
	delay time.Duration
	mu    sync.Mutex
	timer clock.Timer
}

func newMemoryReleaser() *memoryReleaser {
	return newMemoryReleaserWith(clock.RealClock{}, releaseMemoryDelay, releaseMemory)
}

func newMemoryReleaserWith(c clock.WithDelayedExecution, delay time.Duration, release func()) *memoryReleaser {
	timer := c.AfterFunc(delay, release)
	timer.Stop()
	return &memoryReleaser{delay: delay, timer: timer}
}

// schedule releases memory once delay has passed without another call.
func (r *memoryReleaser) schedule() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timer.Reset(r.delay)
}

func releaseMemory() {
	start := time.Now()
	debug.FreeOSMemory()
	klog.V(2).InfoS("Returned free memory to the operating system after the initial sync", "duration", time.Since(start))
}
