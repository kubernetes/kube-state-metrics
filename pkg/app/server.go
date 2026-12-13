/*
Copyright 2021 The Kubernetes Authors All rights reserved.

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

package app

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"

	"k8s.io/client-go/kubernetes"
	_ "k8s.io/client-go/plugin/pkg/client/auth" // Initialize common client auth plugins.
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	yaml "sigs.k8s.io/yaml/goyaml.v3"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"github.com/oklog/run"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versionCollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"

	"k8s.io/kube-state-metrics/v2/internal/discovery"
	"k8s.io/kube-state-metrics/v2/internal/store"
	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/customresourcestate"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	"k8s.io/kube-state-metrics/v2/pkg/metricshandler"
	"k8s.io/kube-state-metrics/v2/pkg/optin"
	"k8s.io/kube-state-metrics/v2/pkg/options"
	"k8s.io/kube-state-metrics/v2/pkg/util"
	"k8s.io/kube-state-metrics/v2/pkg/util/proc"
)

// ClientGoVersion is the version for the client-go library used by KSM. This
// value is set at build time using go build flags.
var ClientGoVersion = "unknown"

const (
	metricsPath = "/metrics"
	healthzPath = "/healthz"
	livezPath   = "/livez"
	readyzPath  = "/readyz"
)

// ErrConfigReload is the cause to cancel the run context with, using
// context.WithCancelCause, when the run is stopped to restart it with a
// reloaded configuration. Such a run stops without waiting for the shutdown
// delay, so reloads stay fast.
var ErrConfigReload = errors.New("configuration reload")

// serverShutdownTimeout bounds how long in-flight requests are given to finish
// once the servers shut down.
const serverShutdownTimeout = 3 * time.Second

// RunOption configures a single run of kube-state-metrics.
type RunOption func(*runConfig)

type runConfig struct {
	// configFile holds the contents of the options config file when
	// configFileSet is true, nil meaning that the file does not exist.
	configFile    []byte
	configFileSet bool
	// onConfigStatus is called once the run has set the reload status of the
	// options config file.
	onConfigStatus func(reportRejected func())
}

// WithOptionsConfigFile makes the run use contents as the options config file
// instead of reading the file. nil contents mean that the file does not exist.
// Contents are applied whether or not opts.Config names a file; the reload
// status metrics are only exported for a named file.
func WithOptionsConfigFile(contents []byte) RunOption {
	return func(c *runConfig) {
		c.configFile = contents
		c.configFileSet = true
	}
}

// WithConfigReloadReporter calls onReady once the run has published the reload
// status of the options config file. reportRejected marks a later reload of
// that file as failed in the run's
// kube_state_metrics_last_config_reload_successful metric, for a caller that
// keeps the run going instead of restarting it with the rejected file.
func WithConfigReloadReporter(onReady func(reportRejected func())) RunOption {
	return func(c *runConfig) {
		c.onConfigStatus = onReady
	}
}

// RunKubeStateMetricsWrapper runs KSM with context cancellation. Cancelling
// ctx, for a config reload or on shutdown, stops the run without an error.
func RunKubeStateMetricsWrapper(ctx context.Context, opts *options.Options, runOpts ...RunOption) error {
	err := RunKubeStateMetrics(ctx, opts, runOpts...)
	if ctx.Err() == context.Canceled {
		return nil
	}
	return err
}

// setKubeClients creates the core clientset and, when the
// customresourcedefinitions store is enabled, the apiextensions clientset.
func setKubeClients(ctx context.Context, storeBuilder *store.Builder, opts *options.Options, resources []string) (kubernetes.Interface, error) {
	kubeClient, err := util.CreateKubeClientWithContext(ctx, opts.Apiserver, opts.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}
	storeBuilder.WithKubeClient(kubeClient)

	if !slices.Contains(resources, "customresourcedefinitions") {
		return kubeClient, nil
	}
	apiextensionsClient, err := util.CreateApiextensionsClient(opts.Apiserver, opts.Kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create apiextensions client: %w", err)
	}
	storeBuilder.WithApiextensionsClient(apiextensionsClient)
	return kubeClient, nil
}

// RunKubeStateMetrics will build and run the kube-state-metrics.
// Any out-of-tree custom resource metrics could be registered by newing a registry factory
// which implements customresource.RegistryFactory and pass all factories into this function.
func RunKubeStateMetrics(ctx context.Context, opts *options.Options, runOpts ...RunOption) error {
	var c runConfig
	for _, opt := range runOpts {
		opt(&c)
	}
	if !c.configFileSet {
		var err error
		if c.configFile, err = readOptionsConfigFile(opts); err != nil {
			return err
		}
	}
	return runKubeStateMetrics(ctx, opts, c)
}

// readOptionsConfigFile returns the contents of the options config file, or
// nil if no options config file is set or it cannot be found.
func readOptionsConfigFile(opts *options.Options) ([]byte, error) {
	got := options.GetConfigFile(*opts)
	if got == "" {
		return nil, nil
	}
	file := filepath.Clean(got)
	if _, err := os.Stat(file); err != nil {
		klog.ErrorS(err, "encountered error while processing the file", "file", got)
		return nil, nil
	}
	configFile, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("failed to read opts config file: %w", err)
	}
	return configFile, nil
}

// runKubeStateMetrics runs KSM with c.configFile as the contents of the
// options config file, which is nil if there is none.
func runKubeStateMetrics(ctx context.Context, opts *options.Options, c runConfig) error {
	ksmMetricsRegistry := prometheus.NewRegistry()
	ksmMetricsRegistry.MustRegister(versionCollector.NewCollector("kube_state_metrics", versionCollector.WithExtraConstLabels(
		prometheus.Labels{"client_go_version": ClientGoVersion},
	)))

	durationVec := promauto.With(ksmMetricsRegistry).NewHistogramVec(
		prometheus.HistogramOpts{
			Name:        "http_request_duration_seconds",
			Help:        "A histogram of requests for kube-state-metrics metrics handler.",
			Buckets:     prometheus.DefBuckets,
			ConstLabels: prometheus.Labels{"handler": "metrics"},
		}, []string{"method"},
	)
	configHash := promauto.With(ksmMetricsRegistry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kube_state_metrics_config_hash",
			Help: "Hash of the currently loaded configuration.",
		}, []string{"type", "filename"})
	configSuccess := promauto.With(ksmMetricsRegistry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kube_state_metrics_last_config_reload_successful",
			Help: "Whether the last configuration reload attempt was successful.",
		}, []string{"type", "filename"})
	configSuccessTime := promauto.With(ksmMetricsRegistry).NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "kube_state_metrics_last_config_reload_success_timestamp_seconds",
			Help: "Timestamp of the last successful configuration reload.",
		}, []string{"type", "filename"})

	// Register self-metrics to track the state of the cache.
	crdsAddEventsCounter := promauto.With(ksmMetricsRegistry).NewCounter(prometheus.CounterOpts{
		Name: "kube_state_metrics_custom_resource_state_add_events_total",
		Help: "Number of times that the CRD informer triggered the add event.",
	})
	crdsUpdateEventsCounter := promauto.With(ksmMetricsRegistry).NewCounter(prometheus.CounterOpts{
		Name: "kube_state_metrics_custom_resource_state_update_events_total",
		Help: "Number of times that the CRD informer triggered the update event.",
	})
	crdsDeleteEventsCounter := promauto.With(ksmMetricsRegistry).NewCounter(prometheus.CounterOpts{
		Name: "kube_state_metrics_custom_resource_state_delete_events_total",
		Help: "Number of times that the CRD informer triggered the remove event.",
	})
	crdsCacheCountGauge := promauto.With(ksmMetricsRegistry).NewGauge(prometheus.GaugeOpts{
		Name: "kube_state_metrics_custom_resource_state_cache",
		Help: "Net amount of CRDs affecting the cache currently.",
	})
	storeBuilder := store.NewBuilder()
	storeBuilder.WithMetrics(ksmMetricsRegistry)
	got := options.GetConfigFile(*opts)
	file := filepath.Clean(got)
	if c.configFile != nil {
		// NOTE: Config value will override default values of intersecting options.
		// The wrapper only starts a run with a file it has checked, so a file
		// that is rejected here was passed in by a caller that cannot reload it.
		if err := options.UnmarshalConfigFile(c.configFile, opts); err != nil {
			return fmt.Errorf("failed to decode options config file %s: %w", got, err)
		}

		if got != "" {
			configSuccess.WithLabelValues("config", file).Set(1)
			configSuccessTime.WithLabelValues("config", file).SetToCurrentTime()
			hash := md5HashAsMetricValue(c.configFile)
			configHash.WithLabelValues("config", file).Set(hash)
		}

		opts = configureResourcesAndMetrics(opts, c.configFile)
		klog.InfoS("Using config file", "file", got)
	}
	if c.onConfigStatus != nil {
		c.onConfigStatus(func() {
			if got != "" {
				configSuccess.WithLabelValues("config", file).Set(0)
			}
		})
	}

	sLogger := slog.New(logr.ToSlogHandler(klog.Background()))

	if opts.AutoGoMemlimit {
		// Stops this run's refresh when it returns, including on an error or a config reload.
		refreshCtx, cancelRefresh := context.WithCancel(ctx)
		defer cancelRefresh()
		if _, err := memlimit.Set(
			memlimit.WithRatio(opts.AutoGoMemlimitRatio),
			memlimit.WithProvider(cgroupLimitWithFallback(memlimit.FromCgroup, memlimit.FromSystem)),
			memlimit.WithRefreshInterval(refreshCtx, opts.AutoGoMemlimitRefreshInterval),
			memlimit.WithLogger(sLogger),
		); err != nil {
			return fmt.Errorf("failed to set GOMEMLIMIT automatically: %w", err)
		}
	}

	kubeConfig, err := clientcmd.BuildConfigFromFlags(opts.Apiserver, opts.Kubeconfig)
	if err != nil {
		return fmt.Errorf("failed to build config from flags: %w", err)
	}

	// Loading custom resource state configuration from cli argument or config file
	config, err := resolveCustomResourceConfig(opts)
	if err != nil {
		return err
	}

	if opts.CustomResourceConfigFile != "" {
		if _, err := os.Stat(filepath.Clean(opts.CustomResourceConfigFile)); err != nil {
			klog.ErrorS(err, "encountered error while processing the file", "file", opts.CustomResourceConfigFile)
		} else {
			crcFile, err := os.ReadFile(filepath.Clean(opts.CustomResourceConfigFile))
			if err != nil {
				return fmt.Errorf("failed to read custom resource config file: %w", err)
			}
			configSuccess.WithLabelValues("customresourceconfig", filepath.Clean(opts.CustomResourceConfigFile)).Set(1)
			configSuccessTime.WithLabelValues("customresourceconfig", filepath.Clean(opts.CustomResourceConfigFile)).SetToCurrentTime()
			hash := md5HashAsMetricValue(crcFile)
			configHash.WithLabelValues("customresourceconfig", filepath.Clean(opts.CustomResourceConfigFile)).Set(hash)
		}
	}

	resources := []string{}

	switch {
	case len(opts.Resources) == 0 && !opts.CustomResourcesOnly:
		resources = append(resources, options.DefaultResources.AsSlice()...)
		klog.InfoS("Used default resources")
	case opts.CustomResourcesOnly:
		// enable custom resource only, these resources will be populated later on
		klog.InfoS("Used CRD resources only")
	default:
		resources = append(resources, opts.Resources.AsSlice()...)
		klog.InfoS("Used resources", "resources", resources)
	}

	if err := storeBuilder.WithEnabledResources(resources); err != nil {
		return fmt.Errorf("failed to set up resources: %w", err)
	}

	namespaces := opts.Namespaces.GetNamespaces()
	nsFieldSelector := namespaces.GetExcludeNSFieldSelector(opts.NamespacesDenylist)
	var nodeFieldSelector string
	if opts.TrackUnscheduledPods {
		nodeFieldSelector = "spec.nodeName="
		klog.InfoS("Using spec.nodeName= to select unscheduable pods without node")
	} else {
		nodeFieldSelector = opts.Node.GetNodeFieldSelector()
	}
	merged, err := storeBuilder.MergeFieldSelectors([]string{nsFieldSelector, nodeFieldSelector})
	if err != nil {
		return err
	}
	storeBuilder.WithNamespaces(namespaces)
	storeBuilder.WithFieldSelectorFilter(merged)

	allowDenyList, err := allowdenylist.New(opts.MetricAllowlist, opts.MetricDenylist)
	if err != nil {
		return err
	}

	err = allowDenyList.Parse()
	if err != nil {
		return fmt.Errorf("error initializing the allowdeny list: %w", err)
	}

	klog.InfoS("Metric allow-denylisting", "allowDenyStatus", allowDenyList.Status())

	optInMetricFamilyFilter, err := optin.NewMetricFamilyFilter(opts.MetricOptInList)
	if err != nil {
		return fmt.Errorf("error initializing the opt-in metric list: %w", err)
	}

	if optInMetricFamilyFilter.Count() > 0 {
		klog.InfoS("Metrics which were opted into", "optInMetricsFamilyStatus", optInMetricFamilyFilter.Status())
	}

	storeBuilder.WithFamilyGeneratorFilter(generator.NewCompositeFamilyGeneratorFilter(
		allowDenyList,
		optInMetricFamilyFilter,
	))

	storeBuilder.WithUsingAPIServerCache(opts.UseAPIServerCache)
	storeBuilder.WithObjectLimit(opts.ObjectLimit)
	storeBuilder.WithReleaseMemoryAfterInitialSync()
	storeBuilder.WithGenerateStoresFunc(storeBuilder.DefaultGenerateStoresFunc())
	proc.StartReaper()

	storeBuilder.WithUtilOptions(opts)
	kubeClient, err := setKubeClients(ctx, storeBuilder, opts, resources)
	if err != nil {
		return err
	}

	storeBuilder.WithSharding(opts.Shard, opts.TotalShards)
	if err := storeBuilder.WithAllowAnnotations(opts.AnnotationsAllowList); err != nil {
		return fmt.Errorf("failed to set up annotations allowlist: %w", err)
	}
	klog.InfoS("Using annotations allowlist", "annotationsAllowList", opts.AnnotationsAllowList)

	if err := storeBuilder.WithAllowLabels(opts.LabelsAllowList); err != nil {
		return fmt.Errorf("failed to set up labels allowlist: %w", err)
	}
	klog.InfoS("Using labels allowlist", "labelsAllowList", opts.LabelsAllowList)

	ksmMetricsRegistry.MustRegister(
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewGoCollector(),
	)

	var g run.Group

	m := metricshandler.New(
		opts,
		kubeClient,
		storeBuilder,
		opts.EnableGZIPEncoding,
	)
	// The stores, and the CRD discovery feeding them, are not stopped with
	// ctx but only once the servers have drained, so that scrapes still in
	// flight at shutdown are served from live stores.
	storesCtx, stopStores := context.WithCancel(context.WithoutCancel(ctx))
	defer stopStores()

	tlsConfig := opts.TLSConfig

	// A nil CRS config implies that we need to hold off on all CRS operations.
	if config != nil {
		discovererInstance := &discovery.CRDiscoverer{
			CRDsAddEventsCounter:    crdsAddEventsCounter,
			CRDsUpdateEventsCounter: crdsUpdateEventsCounter,
			CRDsDeleteEventsCounter: crdsDeleteEventsCounter,
			CRDsCacheCountGauge:     crdsCacheCountGauge,
		}
		// storeBuilder starts reflectors for the discovered GVKs, and as such, should close them too.
		storeBuilder.GetGVKStopChan = discovererInstance.GetStopChanForGVK
		// This starts a goroutine that will watch for any new GVKs to extract from CRDs.
		err = discovererInstance.StartDiscovery(storesCtx, kubeConfig)
		if err != nil {
			return err
		}
		// FromConfig will return different behaviours when a G**-based config is supplied (since that is subject to change based on the resources present in the cluster).
		fn, err := customresourcestate.FromConfig(config, discovererInstance)
		if err != nil {
			return err
		}
		// This starts a goroutine that will keep the cache up to date.
		discovererInstance.PollForCacheUpdates(
			storesCtx,
			opts,
			m,
			fn,
		)
	}

	telemetryMux := buildTelemetryServer(ksmMetricsRegistry, opts.AuthFilter, kubeConfig)
	telemetryListenAddress := net.JoinHostPort(opts.TelemetryHost, strconv.Itoa(opts.TelemetryPort))
	telemetryServer := http.Server{
		Handler:           telemetryMux,
		ReadHeaderTimeout: 5 * time.Second}
	telemetryFlags := web.FlagConfig{
		WebListenAddresses: &[]string{telemetryListenAddress},
		WebConfigFile:      &tlsConfig,
	}

	metricsMux := buildMetricsServer(m, durationVec, kubeClient, opts.AuthFilter, kubeConfig)
	metricsServerListenAddress := net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))
	metricsServer := http.Server{
		Handler:           metricsMux,
		ReadHeaderTimeout: opts.ServerReadHeaderTimeout,
		ReadTimeout:       opts.ServerReadTimeout,
		WriteTimeout:      opts.ServerWriteTimeout,
		IdleTimeout:       opts.ServerIdleTimeout,
	}
	metricsFlags := web.FlagConfig{
		WebListenAddresses: &[]string{metricsServerListenAddress},
		WebConfigFile:      &tlsConfig,
	}

	// shutdown is the interrupt of every actor below, so whichever of them
	// ends the group, the servers stop before the stores they serve from.
	shutdown := drainThenStop(stopStores, &telemetryServer, &metricsServer)
	g.Add(shutdownTrigger(ctx, opts.ShutdownDelay))
	// Run MetricsHandler
	g.Add(func() error {
		return m.Run(storesCtx)
	}, func(error) {
		shutdown()
	})
	// Run Telemetry server
	g.Add(func() error {
		klog.InfoS("Started kube-state-metrics self metrics server", "telemetryAddress", telemetryListenAddress)
		return web.ListenAndServe(&telemetryServer, &telemetryFlags, sLogger)
	}, func(error) {
		shutdown()
	})
	// Run Metrics server
	g.Add(func() error {
		klog.InfoS("Started metrics server", "metricsServerAddress", metricsServerListenAddress)
		return web.ListenAndServe(&metricsServer, &metricsFlags, sLogger)
	}, func(error) {
		shutdown()
	})

	if err := g.Run(); err != nil {
		return fmt.Errorf("run server group error: %w", err)
	}

	klog.InfoS("Exited")
	return nil
}

// cgroupLimitWithFallback falls back to system memory when no cgroup limit applies or none has been
// read yet. Later cgroup read errors are returned, so a refresh keeps the previous GOMEMLIMIT.
func cgroupLimitWithFallback(cgroup, system memlimit.Provider) memlimit.Provider {
	var readCgroupLimit atomic.Bool
	return func() (uint64, error) {
		limit, err := cgroup()
		if err == nil {
			readCgroupLimit.Store(true)
			return limit, nil
		}
		if errors.Is(err, memlimit.ErrNoLimit) || !readCgroupLimit.Load() {
			return system()
		}
		return 0, err
	}
}

// shutdownTrigger returns the execute and interrupt functions of a run group
// actor that ends the group once ctx is done, after serving on for delay unless
// the run is stopped for a config reload.
func shutdownTrigger(ctx context.Context, delay time.Duration) (func() error, func(error)) {
	interrupted := make(chan struct{})
	execute := func() error {
		select {
		case <-ctx.Done():
		case <-interrupted:
			return nil
		}
		if delay := shutdownDelay(ctx, delay); delay > 0 {
			klog.InfoS("Delaying shutdown, so service discovery can stop sending scrapes first", "delay", delay)
			select {
			case <-time.After(delay):
			case <-interrupted:
			}
		}
		return nil
	}
	return execute, func(error) { close(interrupted) }
}

// drainThenStop returns a function, safe to call more than once, that shuts
// the servers down concurrently, giving in-flight requests up to
// serverShutdownTimeout to finish, and then calls stopStores.
func drainThenStop(stopStores func(), servers ...*http.Server) func() {
	return sync.OnceFunc(func() {
		// Not derived from the run's ctx: it is already done, so Shutdown
		// would return immediately instead of draining in-flight scrapes.
		ctx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
		defer cancel()
		var wg sync.WaitGroup
		for _, server := range servers {
			wg.Go(func() {
				if err := server.Shutdown(ctx); err != nil {
					klog.ErrorS(err, "Failed to drain in-flight requests before shutting down the server")
				}
			})
		}
		wg.Wait()
		stopStores()
	})
}

// shutdownDelay returns how long a run whose ctx is done keeps serving before
// it shuts down: delay on termination, and none when it was stopped for a
// config reload.
func shutdownDelay(ctx context.Context, delay time.Duration) time.Duration {
	if errors.Is(context.Cause(ctx), ErrConfigReload) {
		return 0
	}
	return delay
}

func configureResourcesAndMetrics(opts *options.Options, configFile []byte) *options.Options {
	// If the config file is set, we will overwrite the opts with the config file.
	// This is only needed for maps because the default behaviour of yaml.Unmarshal is to append keys (and overwrite any conflicting ones).
	config := options.NewOptions()
	err := options.UnmarshalConfigFile(configFile, config)
	if err == nil {
		if len(config.Resources) > 0 {
			opts.Resources = options.ResourceSet{}
			for resource := range config.Resources {
				opts.Resources[resource] = struct{}{}
			}
		}

		if len(config.MetricAllowlist) > 0 {
			opts.MetricAllowlist = options.MetricSet{}
			for metric := range config.MetricAllowlist {
				opts.MetricAllowlist[metric] = struct{}{}
			}
		}

		if len(config.MetricDenylist) > 0 {
			opts.MetricDenylist = options.MetricSet{}
			for metric := range config.MetricDenylist {
				opts.MetricDenylist[metric] = struct{}{}
			}
		}

		if len(config.MetricOptInList) > 0 {
			opts.MetricOptInList = options.MetricSet{}
			for metric := range config.MetricOptInList {
				opts.MetricOptInList[metric] = struct{}{}
			}
		}

		if len(config.LabelsAllowList) > 0 {
			opts.LabelsAllowList = options.LabelsAllowList{}
			maps.Copy(opts.LabelsAllowList, config.LabelsAllowList)
		}

		if len(config.AnnotationsAllowList) > 0 {
			opts.AnnotationsAllowList = options.LabelsAllowList{}
			maps.Copy(opts.AnnotationsAllowList, config.AnnotationsAllowList)
		}
	} else {
		klog.ErrorS(err, "failed to unmarshal configFile")
	}

	return opts
}

func buildTelemetryServer(registry prometheus.Gatherer, authFilter bool, kubeConfig *rest.Config) *http.ServeMux {
	mux := http.NewServeMux()

	loghandler := logr.ToSlogHandler(klog.Background())
	sLogger := slog.NewLogLogger(loghandler, slog.LevelError)

	// Add metricsPath
	metricsHandler := promhttp.HandlerFor(registry, promhttp.HandlerOpts{ErrorLog: sLogger})

	pprofHandlers := map[string]http.Handler{
		"/debug/pprof/":        http.HandlerFunc(pprof.Index),
		"/debug/pprof/cmdline": http.HandlerFunc(pprof.Cmdline),
		"/debug/pprof/profile": http.HandlerFunc(pprof.Profile),
		"/debug/pprof/symbol":  http.HandlerFunc(pprof.Symbol),
		"/debug/pprof/trace":   http.HandlerFunc(pprof.Trace),
	}

	// Add Authentication/Authorization via Kubernetes API
	if authFilter {
		unavailable := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "auth filter unavailable", http.StatusServiceUnavailable)
		})

		client, err := rest.HTTPClientFor(kubeConfig)
		if err != nil {
			klog.ErrorS(err, "failed to create HTTP client from config")
			metricsHandler = unavailable
			pprofHandlers = map[string]http.Handler{}
		} else if metricsFilter, err := filters.WithAuthenticationAndAuthorization(kubeConfig, client); err != nil {
			klog.ErrorS(err, "failed to create auth handler")
			metricsHandler = unavailable
			pprofHandlers = map[string]http.Handler{}
		} else {
			metricsHandler, err = metricsFilter(klog.Background(), metricsHandler)
			if err != nil {
				klog.ErrorS(err, "failed to apply metrics filter")
				metricsHandler = unavailable
				pprofHandlers = map[string]http.Handler{}
			} else {
				for path, h := range pprofHandlers {
					protected, err := metricsFilter(klog.Background(), h)
					if err != nil {
						klog.ErrorS(err, "failed to apply auth filter to pprof handler", "path", path)
						delete(pprofHandlers, path)
						continue
					}
					pprofHandlers[path] = protected
				}
			}
		}
	}
	mux.Handle(metricsPath, metricsHandler)

	for path, h := range pprofHandlers {
		mux.Handle(path, h)
	}

	// Add readyzPath
	mux.Handle(readyzPath, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count, err := util.GatherAndCount(registry)
		if err != nil || count == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(http.StatusText(http.StatusServiceUnavailable)))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(http.StatusText(http.StatusOK)))
	}))

	// Add index
	landingConfig := web.LandingConfig{
		Name:        "kube-state-metrics",
		Description: "Self-metrics for kube-state-metrics",
		Version:     version.Info(),
		Profiling:   "false",
		Links: []web.LandingLinks{
			{
				Address: metricsPath,
				Text:    "Metrics",
			},
		},
	}
	registerLandingPage(mux, landingConfig, web.NewLandingPage)
	return mux
}

// registerLandingPage serves the landing page at "/". If it cannot be built the
// page is skipped rather than registered: web.NewLandingPage returns a nil
// handler alongside its error, and a typed nil stored in an http.Handler is not
// nil, so the mux would accept it and panic on the first request to "/".
func registerLandingPage(mux *http.ServeMux, landingConfig web.LandingConfig, newLandingPage func(web.LandingConfig) (*web.LandingPageHandler, error)) {
	landingPage, err := newLandingPage(landingConfig)
	if err != nil {
		klog.ErrorS(err, "failed to create landing page")
		return
	}
	mux.Handle("/", landingPage)
}

func handleClusterDelegationForProber(client kubernetes.Interface, probeType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Tie the upstream call to the probe request. With context.Background()
		// an API server that accepts the connection but never answers would pin
		// this goroutine until the TCP keepalive gave up, long after the prober
		// stopped waiting.
		got := client.CoreV1().RESTClient().Get().AbsPath(probeType).Do(r.Context())
		if got.Error() != nil {
			var statusCode int
			got.StatusCode(&statusCode)
			klog.Warningf("Failed to contact API server for %s: got %d", probeType, statusCode)
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(http.StatusText(http.StatusServiceUnavailable)))
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(http.StatusText(http.StatusOK)))
	}
}

func buildMetricsServer(m *metricshandler.MetricsHandler, durationObserver prometheus.ObserverVec, client kubernetes.Interface, authFilter bool, kubeConfig *rest.Config) *http.ServeMux {
	mux := http.NewServeMux()

	// Add metricsPath
	var metricsHandler http.Handler = promhttp.InstrumentHandlerDuration(durationObserver, m)

	// Add Authentication/Authorization via Kubernetes API
	if authFilter {
		unavailable := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "auth filter unavailable", http.StatusServiceUnavailable)
		})

		client, err := rest.HTTPClientFor(kubeConfig)
		if err != nil {
			klog.ErrorS(err, "failed to create HTTP client from config")
			metricsHandler = unavailable
		} else if metricsFilter, err := filters.WithAuthenticationAndAuthorization(kubeConfig, client); err != nil {
			klog.ErrorS(err, "failed to create auth handler")
			metricsHandler = unavailable
		} else if handler, err := metricsFilter(klog.Background(), metricsHandler); err != nil {
			klog.ErrorS(err, "failed to apply metrics filter")
			metricsHandler = unavailable
		} else {
			metricsHandler = handler
		}
	}

	mux.Handle(metricsPath, metricsHandler)

	// Add livezPath
	mux.Handle(livezPath, handleClusterDelegationForProber(client, livezPath))

	// Add healthzPath
	mux.HandleFunc(healthzPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(http.StatusText(http.StatusOK)))
	})

	// Add index
	landingConfig := web.LandingConfig{
		Name:        "kube-state-metrics",
		Description: "Metrics for Kubernetes' state",
		Version:     version.Info(),
		Links: []web.LandingLinks{
			{
				Address: metricsPath,
				Text:    "Metrics",
			},
			{
				Address: healthzPath,
				Text:    "Healthz",
			},
			{
				Address: livezPath,
				Text:    "Livez",
			},
		},
	}
	registerLandingPage(mux, landingConfig, web.NewLandingPage)
	return mux
}

// md5HashAsMetricValue creates an md5 hash and returns the most significant bytes that fit into a float64
// Taken from https://github.com/prometheus/alertmanager/blob/6ef6e6868dbeb7984d2d577dd4bf75c65bf1904f/config/coordinator.go#L149
func md5HashAsMetricValue(data []byte) float64 {
	sum := md5.Sum(data) //nolint:gosec
	// We only want 48 bits as a float64 only has a 53 bit mantissa.
	smallSum := sum[0:6]
	buf := make([]byte, 8)
	copy(buf, smallSum)
	return float64(binary.LittleEndian.Uint64(buf))
}

func resolveCustomResourceConfig(opts *options.Options) (customresourcestate.ConfigDecoder, error) {
	if s := opts.CustomResourceConfig; s != "" {
		return yaml.NewDecoder(strings.NewReader(s)), nil
	}
	if file := opts.CustomResourceConfigFile; file != "" {
		data, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			if opts.ContinueWithoutCustomResourceConfigFile && os.IsNotExist(err) {
				klog.Warningf("Failed to open Custom Resource State Metrics file %s: %v, ignoring", file, err)
				return nil, nil
			}
			return nil, fmt.Errorf("unable to open Custom Resource State Metrics file: %w", err)
		}
		return yaml.NewDecoder(bytes.NewReader(data)), nil
	}
	return nil, nil
}
