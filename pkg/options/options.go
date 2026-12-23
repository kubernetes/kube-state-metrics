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

package options

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/version"
	"github.com/spf13/cobra"
	logsapi "k8s.io/component-base/logs/api/v1"
	_ "k8s.io/component-base/logs/json/register"
	"k8s.io/klog/v2"
	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

var (
	// Align with the default scrape interval from Prometheus: https://prometheus.io/docs/prometheus/latest/configuration/configuration/#scrape_config
	defaultServerReadTimeout  = 60 * time.Second
	defaultServerWriteTimeout = 60 * time.Second
	// ServerIdleTimeout is set to 5 minutes to match the default idle timeout of Prometheus scrape clients
	// https://github.com/prometheus/common/blob/318309999517402ad522877ac7e55fa650a11114/config/http_config.go#L55
	defaultServerIdleTimeout       = 5 * time.Minute
	defaultServerReadHeaderTimeout = 5 * time.Second
)

// Options are the configurable parameters for kube-state-metrics.
type Options struct {
	AnnotationsAllowList LabelsAllowList `yaml:"annotations_allow_list"`
	LabelsAllowList      LabelsAllowList `yaml:"labels_allow_list"`
	MetricAllowlist      MetricSet       `yaml:"metric_allowlist"`
	MetricDenylist       MetricSet       `yaml:"metric_denylist"`
	MetricOptInList      MetricSet       `yaml:"metric_opt_in_list"`
	Resources            ResourceSet     `yaml:"resources"`

	cmd                                     *cobra.Command
	Apiserver                               string   `yaml:"apiserver"`
	CustomResourceConfig                    string   `yaml:"custom_resource_config"`
	CustomResourceConfigFile                string   `yaml:"custom_resource_state_config_file"`
	ContinueWithoutCustomResourceConfigFile bool     `yaml:"continue_without_custom_resource_state_config_file"`
	Host                                    string   `yaml:"host"`
	Kubeconfig                              string   `yaml:"kubeconfig"`
	Namespace                               string   `yaml:"namespace"`
	Node                                    NodeType `yaml:"node"`
	Pod                                     string   `yaml:"pod"`
	TLSConfig                               string   `yaml:"tls_config"`
	TelemetryHost                           string   `yaml:"telemetry_host"`

	Config                string `yaml:"-"`
	LoggingFormat         string `yaml:"-"`
	ContinueWithoutConfig bool   `yaml:"-"`

	Namespaces              NamespaceList `yaml:"namespaces"`
	NamespacesDenylist      NamespaceList `yaml:"namespaces_denylist"`
	AutoGoMemlimitRatio     float64       `yaml:"auto-gomemlimit-ratio"`
	Port                    int           `yaml:"port"`
	TelemetryPort           int           `yaml:"telemetry_port"`
	TotalShards             int           `yaml:"total_shards"`
	ServerReadTimeout       time.Duration `yaml:"server_read_timeout"`
	ServerWriteTimeout      time.Duration `yaml:"server_write_timeout"`
	ServerIdleTimeout       time.Duration `yaml:"server_idle_timeout"`
	ServerReadHeaderTimeout time.Duration `yaml:"server_read_header_timeout"`
	ShutdownDelay           time.Duration `yaml:"shutdown_delay"`

	AutoGoMemlimitRefreshInterval time.Duration `yaml:"auto-gomemlimit-refresh-interval"`

	Shard                int32 `yaml:"shard"`
	AutoGoMemlimit       bool  `yaml:"auto-gomemlimit"`
	CustomResourcesOnly  bool  `yaml:"custom_resources_only"`
	EnableGZIPEncoding   bool  `yaml:"enable_gzip_encoding"`
	Help                 bool  `yaml:"-"`
	TrackUnscheduledPods bool  `yaml:"track_unscheduled_pods"`
	UseAPIServerCache    bool  `yaml:"use_api_server_cache"`
	ObjectLimit          int64 `yaml:"object_limit"`
	AuthFilter           bool  `yaml:"auth_filter"`
}

// GetConfigFile is the getter for --config value.
func GetConfigFile(opt Options) string {
	return opt.Config
}

// UnmarshalConfigFile decodes the options config file onto o. Keys that do not
// match an option are rejected rather than ignored, so a typo or a removed key
// fails loudly instead of silently leaving the option at its previous value.
// Any document after the first must be empty, as its keys would otherwise be
// ignored without being checked. o is only changed if the file is accepted.
func UnmarshalConfigFile(configFile []byte, o *Options) error {
	// Decoded onto a copy, as decoding goes on past a value of the wrong type
	// and would leave o with part of a rejected file.
	next := o.Clone()
	// A set the file gives replaces the one from the command line, as it does
	// for the run, instead of being added to it: decoding into a map that
	// already has keys keeps them. Sets the file leaves out or empty keep their
	// command line value, see keepCommandLineSets.
	next.Resources, next.MetricAllowlist, next.MetricDenylist, next.MetricOptInList = nil, nil, nil, nil
	dec := yaml.NewDecoder(bytes.NewReader(configFile))
	dec.KnownFields(true)
	if err := dec.Decode(next); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return explainRemovedKeys(err)
	}
	for {
		var extra yaml.Node
		if err := dec.Decode(&extra); err != nil {
			if errors.Is(err, io.EOF) {
				keepCommandLineSets(next, o)
				*o = *next
				return nil
			}
			return err
		}
		if !isEmptyDocument(&extra) {
			return errors.New("the options config file must contain a single YAML document")
		}
	}
}

// keepCommandLineSets gives next the sets of cmdline that the options config
// file leaves out or empty, as the run keeps those from the command line.
func keepCommandLineSets(next, cmdline *Options) {
	if len(next.Resources) == 0 {
		next.Resources = maps.Clone(cmdline.Resources)
	}
	if len(next.MetricAllowlist) == 0 {
		next.MetricAllowlist = maps.Clone(cmdline.MetricAllowlist)
	}
	if len(next.MetricDenylist) == 0 {
		next.MetricDenylist = maps.Clone(cmdline.MetricDenylist)
	}
	if len(next.MetricOptInList) == 0 {
		next.MetricOptInList = maps.Clone(cmdline.MetricOptInList)
	}
}

// removedConfigFileKeys maps keys that the options config file no longer
// accepts to the keys that replace them.
var removedConfigFileKeys = map[string]string{
	"custom_resource_config_file": "custom_resource_state_config_file",
}

// explainRemovedKeys adds the replacement of a removed key to the decoding
// error that rejects it, which otherwise reads like a typo.
func explainRemovedKeys(err error) error {
	for removed, replacement := range removedConfigFileKeys {
		if strings.Contains(err.Error(), "field "+removed+" not found") {
			return fmt.Errorf("%w: the %s key has been removed, use %s instead", err, removed, replacement)
		}
	}
	return err
}

// isEmptyDocument reports whether a decoded YAML document holds no value.
func isEmptyDocument(doc *yaml.Node) bool {
	return len(doc.Content) == 0 || (len(doc.Content) == 1 && doc.Content[0].Tag == "!!null")
}

// NewOptions returns a new instance of `Options`.
func NewOptions() *Options {
	return &Options{
		Resources:            ResourceSet{},
		MetricAllowlist:      MetricSet{},
		MetricDenylist:       MetricSet{},
		MetricOptInList:      MetricSet{},
		AnnotationsAllowList: LabelsAllowList{},
		LabelsAllowList:      LabelsAllowList{},
	}
}

// Clone returns a deep copy of the Options, so that a config reload can start
// again from the command line values instead of the previously merged config.
func (o *Options) Clone() *Options {
	c := *o
	c.AnnotationsAllowList = cloneLabelsAllowList(o.AnnotationsAllowList)
	c.LabelsAllowList = cloneLabelsAllowList(o.LabelsAllowList)
	c.MetricAllowlist = maps.Clone(o.MetricAllowlist)
	c.MetricDenylist = maps.Clone(o.MetricDenylist)
	c.MetricOptInList = maps.Clone(o.MetricOptInList)
	c.Resources = maps.Clone(o.Resources)
	c.Namespaces = slices.Clone(o.Namespaces)
	c.NamespacesDenylist = slices.Clone(o.NamespacesDenylist)
	return &c
}

func cloneLabelsAllowList(in LabelsAllowList) LabelsAllowList {
	if in == nil {
		return nil
	}
	out := make(LabelsAllowList, len(in))
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}

// AddFlags populated the Options struct from the command line arguments passed.
func (o *Options) AddFlags(cmd *cobra.Command) {
	o.cmd = cmd

	// Validate from PreRunE rather than from the caller: cmd.Run blocks for the
	// lifetime of the process, so anything the caller does after Execute() is
	// unreachable. Returning here aborts before Run and surfaces the error
	// through Execute().
	o.cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if err := o.ApplyLoggingFormat(); err != nil {
			return err
		}
		return o.Validate()
	}

	completionCommand.SetHelpFunc(func(_ *cobra.Command, _ []string) {
		if shellPath, ok := os.LookupEnv("SHELL"); ok {
			shell := shellPath[strings.LastIndex(shellPath, "/")+1:]
			fmt.Println(FetchLoadInstructions(shell))
		} else {
			fmt.Println("SHELL environment variable not set, falling back to bash")
			fmt.Println(FetchLoadInstructions("bash"))
		}
		klog.FlushAndExit(klog.ExitFlushTimeout, 0)
	})

	versionCommand := &cobra.Command{
		Use:   "version",
		Short: "Print version information.",
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Printf("%s\n", version.Print("kube-state-metrics"))
			klog.FlushAndExit(klog.ExitFlushTimeout, 0)
		},
	}

	cmd.AddCommand(completionCommand, versionCommand)

	o.cmd.Flags().Usage = func() {
		_, _ = fmt.Fprintf(os.Stderr, "Usage of %s:\n", os.Args[0])
		o.cmd.Flags().PrintDefaults()
	}

	klogFlags := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(klogFlags)
	o.cmd.Flags().AddGoFlagSet(klogFlags)
	_ = o.cmd.Flags().Lookup("logtostderr").Value.Set("true")
	o.cmd.Flags().Lookup("logtostderr").DefValue = "true"
	o.cmd.Flags().Lookup("logtostderr").NoOptDefVal = "true"

	// Opt into the new klog behavior where -stderrthreshold is honored even
	// when -logtostderr=true (see kubernetes/klog#212, kubernetes/klog#432).
	_ = klogFlags.Set("legacy_stderr_threshold_behavior", "false") //nolint:errcheck
	_ = klogFlags.Set("stderrthreshold", "INFO")                   //nolint:errcheck

	autoshardingNotice := "When set, it is expected that --pod and --pod-namespace are both set. Most likely this should be passed via the downward API. This is used for auto-detecting sharding. If set, this has preference over statically configured sharding."

	o.cmd.Flags().BoolVar(&o.CustomResourcesOnly, "custom-resource-state-only", false, "Only provide Custom Resource State metrics (experimental)")
	o.cmd.Flags().BoolVar(&o.EnableGZIPEncoding, "enable-gzip-encoding", false, "Gzip responses when requested by clients via 'Accept-Encoding: gzip' header.")
	o.cmd.Flags().BoolVar(&o.TrackUnscheduledPods, "track-unscheduled-pods", false, "This configuration is used in conjunction with node configuration. When this configuration is true, node configuration is empty and the metric of unscheduled pods is fetched from the Kubernetes API Server. This is experimental.")
	o.cmd.Flags().BoolVarP(&o.Help, "help", "h", false, "Print Help text")
	o.cmd.Flags().BoolVarP(&o.UseAPIServerCache, "use-apiserver-cache", "", false, "Sets resourceVersion=0 for ListWatch requests, using cached resources from the apiserver instead of an etcd quorum read.")
	o.cmd.Flags().Int64Var(&o.ObjectLimit, "object-limit", 0, "The maximum number of objects per resource that kube-state-metrics keeps from the API Server. (experimental)")
	o.cmd.Flags().Int32Var(&o.Shard, "shard", int32(0), "The instances shard nominal (zero indexed) within the total number of shards. (default 0)")
	o.cmd.Flags().IntVar(&o.Port, "port", 8080, `Port to expose metrics on.`)
	o.cmd.Flags().IntVar(&o.TelemetryPort, "telemetry-port", 8081, `Port to expose kube-state-metrics self metrics on.`)
	o.cmd.Flags().IntVar(&o.TotalShards, "total-shards", 1, "The total number of shards. Sharding is disabled when total shards is set to 1.")
	o.cmd.Flags().StringVar(&o.Apiserver, "apiserver", "", `The URL of the apiserver to use as a master`)
	o.cmd.Flags().StringVar(&o.LoggingFormat, "logging-format", "text", `Sets the logging format. Supported formats: "text" and "json"`)
	o.cmd.Flags().BoolVar(&o.AuthFilter, "auth-filter", false, "If true, requires authentication and authorization through Kubernetes API to access metrics endpoints")
	o.cmd.Flags().BoolVar(&o.AutoGoMemlimit, "auto-gomemlimit", false, "Automatically set GOMEMLIMIT to match container or system memory limit. (experimental)")
	o.cmd.Flags().Float64Var(&o.AutoGoMemlimitRatio, "auto-gomemlimit-ratio", float64(0.9), "The ratio of reserved GOMEMLIMIT memory to the detected maximum container or system memory. (experimental)")
	o.cmd.Flags().DurationVar(&o.AutoGoMemlimitRefreshInterval, "auto-gomemlimit-refresh-interval", 0, "Interval at which to re-detect the container or system memory limit and update GOMEMLIMIT, for limits that change at runtime such as with in-place pod resize. 0 detects the limit only once at startup. Only used with --auto-gomemlimit. (experimental)")
	o.cmd.Flags().StringVar(&o.CustomResourceConfig, "custom-resource-state-config", "", "Inline Custom Resource State Metrics config YAML (experimental)")
	o.cmd.Flags().StringVar(&o.CustomResourceConfigFile, "custom-resource-state-config-file", "", "Path to a Custom Resource State Metrics config file (experimental)")
	o.cmd.Flags().BoolVar(&o.ContinueWithoutCustomResourceConfigFile, "continue-without-custom-resource-state-config-file", false, "If true, Kube-state-metrics continues to run even if the config file specified by --custom-resource-state-config-file is not present. This is useful for scenarios where config file is not provided at startup but is provided later, for e.g., via configmap. Kube-state-metrics will not exit with an error if the custom-resource-state-config file is not found, instead watches and reloads when it is created.")
	o.cmd.Flags().StringVar(&o.Host, "host", "::", `Host to expose metrics on.`)
	o.cmd.Flags().StringVar(&o.Kubeconfig, "kubeconfig", "", "Absolute path to the kubeconfig file")
	o.cmd.Flags().StringVar(&o.Namespace, "pod-namespace", "", "Name of the namespace of the pod specified by --pod. "+autoshardingNotice)
	o.cmd.Flags().StringVar(&o.Pod, "pod", "", "Name of the pod that contains the kube-state-metrics container. "+autoshardingNotice)
	o.cmd.Flags().StringVar(&o.TLSConfig, "tls-config", "", "Path to the TLS configuration file")
	o.cmd.Flags().StringVar(&o.TelemetryHost, "telemetry-host", "::", `Host to expose kube-state-metrics self metrics on.`)
	o.cmd.Flags().StringVar(&o.Config, "config", "", "Path to the kube-state-metrics options config YAML file. If this flag is set, the flags defined in the file override the command line flags. Keys that do not match an option are rejected.")
	o.cmd.Flags().BoolVar(&o.ContinueWithoutConfig, "continue-without-config", false, "If true, kube-state-metrics continues to run even if the config file specified by --config is not present. This is useful for scenarios where config file is not provided at startup but is provided later, for e.g., via configmap. Kube-state-metrics will not exit with an error if the config file is not found, instead watches and reloads when it is created. If the config file exists but is rejected, kube-state-metrics does not serve metrics until the file is fixed.")
	o.cmd.Flags().StringVar((*string)(&o.Node), "node", "", "Name of the node that contains the kube-state-metrics pod. Most likely it should be passed via the downward API. This is used for daemonset sharding. Only available for resources (pod metrics) that support spec.nodeName fieldSelector. This is experimental.")
	o.cmd.Flags().Var(&o.AnnotationsAllowList, "metric-annotations-allowlist", "Comma-separated list of Kubernetes annotation keys that will be used in the resource' labels metric. By default the annotations metrics are not exposed. To include them, provide a list of resource names in their plural form and Kubernetes annotation keys you would like to allow for them (Example: '=namespaces=[kubernetes.io/team,...],pods=[kubernetes.io/team],...)'. A single '*' can be provided per resource instead to allow any annotations, but that has severe performance implications (Example: '=pods=[*]'). Note that the full wildcard '*' is only effective when it is the first entry in the list; a '*' appearing after any other entry is ignored. Additionally, an asterisk (*) can be provided for resources, which will resolve to all resources, i.e., assuming '--resources=deployments,pods', '=*=[*]' will resolve to '=deployments=[*],pods=[*]'. Wildcards can also be used to match multiple annotations, but only a single '*' is supported per key pattern, i.e., '=pods=[something.example.org/foo-*]' will match annotations such as 'something.example.org/foo-bar' and 'something.example.org/foo-baz'. Wildcards never match 'kubectl.kubernetes.io/last-applied-configuration', which holds a copy of the whole object; list it by its exact key to include it.")
	o.cmd.Flags().Var(&o.LabelsAllowList, "metric-labels-allowlist", "Comma-separated list of additional Kubernetes label keys that will be used in the resource' labels metric. By default the labels metrics are not exposed. To include them, provide a list of resource names in their plural form and Kubernetes label keys you would like to allow for them (Example: '=namespaces=[k8s-label-1,k8s-label-n,...],pods=[app],...)'. A single '*' can be provided per resource instead to allow any labels, but that has severe performance implications (Example: '=pods=[*]'). Note that the full wildcard '*' is only effective when it is the first entry in the list; a '*' appearing after any other entry is ignored. Additionally, an asterisk (*) can be provided as a key, which will resolve to all resources, i.e., assuming '--resources=deployments,pods', '=*=[*]' will resolve to '=deployments=[*],pods=[*]'. Wildcards can also be used to match multiple labels, but only a single '*' is supported per key pattern, i.e., '=pods=[something.example.org/foo-*]' will match labels such as 'something.example.org/foo-bar' and 'something.example.org/foo-baz'. Wildcards never match 'kubectl.kubernetes.io/last-applied-configuration', which holds a copy of the whole object; list it by its exact key to include it.")
	o.cmd.Flags().Var(&o.MetricAllowlist, "metric-allowlist", "Comma-separated list of metrics to be exposed. This list comprises of exact metric names and/or *ECMAScript-based* regex patterns. The allowlist and denylist are mutually exclusive.")
	o.cmd.Flags().Var(&o.MetricDenylist, "metric-denylist", "Comma-separated list of metrics not to be enabled. This list comprises of exact metric names and/or *ECMAScript-based* regex patterns. The allowlist and denylist are mutually exclusive.")
	o.cmd.Flags().Var(&o.MetricOptInList, "metric-opt-in-list", "Comma-separated list of metrics which are opt-in and not enabled by default. This is in addition to the metric allow- and denylists")
	o.cmd.Flags().Var(&o.Namespaces, "namespaces", fmt.Sprintf("Comma-separated list of namespaces to be enabled. Defaults to %q", &DefaultNamespaces))
	o.cmd.Flags().Var(&o.NamespacesDenylist, "namespaces-denylist", "Comma-separated list of namespaces not to be enabled. If namespaces and namespaces-denylist are both set, only namespaces that are excluded in namespaces-denylist will be used.")
	o.cmd.Flags().Var(&o.Resources, "resources", fmt.Sprintf("Comma-separated list of resources to be enabled. Defaults to %q", &DefaultResources))

	o.cmd.Flags().DurationVar(&o.ServerReadTimeout, "server-read-timeout", defaultServerReadTimeout, "The maximum duration for reading the entire request, including the body. Align with the scrape interval or timeout of scraping clients. ")
	o.cmd.Flags().DurationVar(&o.ServerWriteTimeout, "server-write-timeout", defaultServerWriteTimeout, "The maximum duration before timing out writes of the response. Align with the scrape interval or timeout of scraping clients..")
	o.cmd.Flags().DurationVar(&o.ServerIdleTimeout, "server-idle-timeout", defaultServerIdleTimeout, "The maximum amount of time to wait for the next request when keep-alives are enabled. Align with the idletimeout of your scrape clients.")
	o.cmd.Flags().DurationVar(&o.ServerReadHeaderTimeout, "server-read-header-timeout", defaultServerReadHeaderTimeout, "The maximum duration for reading the header of requests.")
	o.cmd.Flags().DurationVar(&o.ShutdownDelay, "shutdown-delay", 0, "How long to keep serving after receiving SIGTERM before shutting down, so that service discovery can stop sending scrapes to this instance first. In-flight requests are then given up to 3s to finish. Keep it below the pod's terminationGracePeriodSeconds minus those 3s.")
}

// Parse parses the flag definitions from the argument list.
func (o *Options) Parse() error {
	err := o.cmd.Execute()
	return err
}

// Usage is the function called when an error occurs while parsing flags.
func (o *Options) Usage() {
	_ = o.cmd.Flags().FlagUsages()
}

// ApplyLoggingFormat switches klog to the format set by --logging-format. The
// default text format is left to klog itself so that the klog flags
// (--log_dir, --logtostderr, ...) keep working.
func (o *Options) ApplyLoggingFormat() error {
	if o.LoggingFormat == logsapi.DefaultLogFormat {
		return nil
	}

	for _, name := range []string{"log_dir", "log_file"} {
		if o.flagValue(name) != "" {
			return fmt.Errorf("--%s is not supported with --logging-format=%s", name, o.LoggingFormat)
		}
	}
	if o.flagValue("logtostderr") == "false" {
		return fmt.Errorf("--logtostderr=false is not supported with --logging-format=%s", o.LoggingFormat)
	}

	c := logsapi.NewLoggingConfiguration()
	c.Format = o.LoggingFormat
	// ValidateAndApply overwrites klog's -v with c.Verbosity, so seed it with
	// the value the user passed.
	if err := logsapi.VerbosityLevelPflag(&c.Verbosity).Set(o.flagValue("v")); err != nil {
		return err
	}
	return logsapi.ValidateAndApply(c, nil)
}

func (o *Options) flagValue(name string) string {
	if o.cmd == nil {
		return ""
	}
	f := o.cmd.Flags().Lookup(name)
	if f == nil {
		return ""
	}
	return f.Value.String()
}

// Validate validates arguments
func (o *Options) Validate() error {
	if o.Node != "" {
		shardableResource := "pods"
		for _, x := range o.Resources.AsSlice() {
			if x != shardableResource {
				return fmt.Errorf("resource %s can't be sharded by field selector spec.nodeName", x)
			}
		}
	}

	// NaN compares false against every bound, so reject it explicitly.
	if math.IsNaN(o.AutoGoMemlimitRatio) || o.AutoGoMemlimitRatio <= 0.0 || o.AutoGoMemlimitRatio > 1.0 {
		return fmt.Errorf("value for --auto-gomemlimit-ratio=%f must be greater than 0 and less than or equal to 1", o.AutoGoMemlimitRatio)
	}

	if o.AutoGoMemlimitRefreshInterval < 0 {
		return fmt.Errorf("value for --auto-gomemlimit-refresh-interval=%s must be equal or greater than 0", o.AutoGoMemlimitRefreshInterval)
	}

	if o.ObjectLimit < 0 {
		return fmt.Errorf("value for --object-limit=%d must be equal or greater than 0", o.ObjectLimit)
	}

	// Out-of-range shard settings match no objects and silently serve an empty /metrics.
	if o.TotalShards < 1 {
		return fmt.Errorf("value for --total-shards=%d must be greater than 0", o.TotalShards)
	}

	if o.Shard < 0 || int(o.Shard) >= o.TotalShards {
		return fmt.Errorf("value for --shard=%d must be between 0 and %d (--total-shards minus 1)", o.Shard, o.TotalShards-1)
	}

	return nil
}
