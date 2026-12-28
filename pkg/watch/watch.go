/*
Copyright 2019 The Kubernetes Authors All rights reserved.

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

package watch

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/watchlist"
)

// ListWatchMetrics stores the pointers of kube_state_metrics_[list|watch]_total metrics.
type ListWatchMetrics struct {
	WatchRequestsTotal *prometheus.CounterVec
	ListRequestsTotal  *prometheus.CounterVec
	ListObjectsLimit   *prometheus.GaugeVec
	ListObjectsCurrent *prometheus.GaugeVec
	ObjectsDropped     *prometheus.CounterVec
}

// NewListWatchMetrics takes in a prometheus registry and initializes
// and registers the kube_state_metrics_list_total and
// kube_state_metrics_watch_total metrics. It returns those registered metrics.
func NewListWatchMetrics(r prometheus.Registerer) *ListWatchMetrics {
	return &ListWatchMetrics{
		WatchRequestsTotal: promauto.With(r).NewCounterVec(
			prometheus.CounterOpts{
				Name: "kube_state_metrics_watch_total",
				Help: "Number of total resource watch calls in kube-state-metrics",
			},
			[]string{"result", "resource"},
		),
		ListRequestsTotal: promauto.With(r).NewCounterVec(
			prometheus.CounterOpts{
				Name: "kube_state_metrics_list_total",
				Help: "Number of total resource list calls in kube-state-metrics",
			},
			[]string{"result", "resource"},
		),
		ListObjectsCurrent: promauto.With(r).NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kube_state_metrics_list_objects",
				Help: "Number of resources listed in kube-state-metrics",
			},
			[]string{"resource"},
		),
		ListObjectsLimit: promauto.With(r).NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "kube_state_metrics_list_objects_limit",
				Help: "Number of resource list limit in kube-state-metrics",
			},
			[]string{"resource"},
		),
		ObjectsDropped: promauto.With(r).NewCounterVec(
			prometheus.CounterOpts{
				Name: "kube_state_metrics_object_limit_dropped_total",
				Help: "Number of add/update events for objects not stored because the object limit was reached",
			},
			[]string{"resource"},
		),
	}
}

// InstrumentedListerWatcher provides the kube_state_metrics_watch_total metric
// with a cache.ListerWatcher obj and the related resource.
type InstrumentedListerWatcher struct {
	lw                cache.ListerWatcher
	metrics           *ListWatchMetrics
	resource          string
	useAPIServerCache bool
	limit             int64
	client            any
	listObjectsMu     sync.Mutex
	listObjectsCount  int
	fullListFallback  bool
}

// NewInstrumentedListerWatcher returns a new InstrumentedListerWatcher.
func NewInstrumentedListerWatcher(lw cache.ListerWatcher, metrics *ListWatchMetrics, resource string, useAPIServerCache bool, limit int64, client any) cache.ListerWatcher {
	return &InstrumentedListerWatcher{
		lw:                lw,
		metrics:           metrics,
		resource:          resource,
		useAPIServerCache: useAPIServerCache,
		limit:             limit,
		client:            client,
	}
}

// IsWatchListSemanticsUnSupported returns true when an object limit is configured,
// so the initial sync does not hold rendered metrics for every object in a
// temporary WatchList store. When no limit is set, the check is delegated to the
// underlying client so fake clients in tests can signal their capabilities.
func (i *InstrumentedListerWatcher) IsWatchListSemanticsUnSupported() bool {
	if i.limit > 0 {
		return true
	}
	return watchlist.DoesClientNotSupportWatchListSemantics(i.client)
}

// List is a wrapper func around the cache.ListerWatcher.List func. It increases the success/error
// counters based on the outcome of the List operation it instruments. Object limits are enforced
// by MetricsStore.Replace so that objects admitted through the watch are retained across relists.
func (i *InstrumentedListerWatcher) List(options metav1.ListOptions) (runtime.Object, error) {

	if i.useAPIServerCache {
		options.ResourceVersion = "0"
	}

	i.listObjectsMu.Lock()
	fullListFallback := i.fullListFallback && options.Limit == 0
	if fullListFallback {
		i.fullListFallback = false
	}
	i.listObjectsMu.Unlock()

	if i.limit > 0 {
		// Limit is a page size, not a total. client-go follows Continue tokens
		// and passes the accumulated list to MetricsStore.Replace, which applies
		// the total object limit while retaining objects admitted by the watch.
		// Preserve a zero limit only for client-go's explicit full-list fallback
		// after a continuation token expires. An ordinary initial request may
		// also have a zero limit and still needs the configured page size.
		if !fullListFallback {
			options.Limit = i.limit
		}
		i.metrics.ListObjectsLimit.WithLabelValues(i.resource).Set(float64(i.limit))
	}

	res, err := i.lw.List(options)

	if err != nil {
		if options.Continue != "" && apierrors.IsResourceExpired(err) {
			i.listObjectsMu.Lock()
			i.fullListFallback = true
			i.listObjectsMu.Unlock()
		}
		i.metrics.ListRequestsTotal.WithLabelValues("error", i.resource).Inc()
		return nil, err
	}

	i.metrics.ListRequestsTotal.WithLabelValues("success", i.resource).Inc()

	if i.limit == 0 {
		return res, nil
	}

	list, err := meta.ExtractList(res)
	if err != nil {
		return nil, err
	}

	listMeta, err := meta.ListAccessor(res)
	if err != nil {
		return nil, err
	}
	i.listObjectsMu.Lock()
	if options.Continue == "" {
		// A new list, including a full-list fallback after token expiry, starts a
		// fresh count.
		i.listObjectsCount = 0
	}
	i.listObjectsCount += len(list)
	if listMeta.GetContinue() == "" {
		i.metrics.ListObjectsCurrent.WithLabelValues(i.resource).Set(float64(i.listObjectsCount))
		i.listObjectsCount = 0
	}
	i.listObjectsMu.Unlock()

	return res, nil

}

// Watch is a wrapper func around the cache.ListerWatcher.Watch func. It increases the success/error
// counters based on the outcome of the Watch operation it instruments.
func (i *InstrumentedListerWatcher) Watch(options metav1.ListOptions) (watch.Interface, error) {
	res, err := i.lw.Watch(options)
	if err != nil {
		i.metrics.WatchRequestsTotal.WithLabelValues("error", i.resource).Inc()
		return nil, err
	}

	i.metrics.WatchRequestsTotal.WithLabelValues("success", i.resource).Inc()
	return res, nil
}
