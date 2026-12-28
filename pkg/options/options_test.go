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
	"io"
	"maps"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	logsapi "k8s.io/component-base/logs/api/v1"
	"k8s.io/klog/v2"
)

func TestOptionsParse(t *testing.T) {
	tests := []struct {
		Desc         string
		Args         []string
		ExpectsError bool
	}{
		{
			Desc:         "resources command line argument",
			Args:         []string{"./kube-state-metrics", "--resources=configmaps,pods"},
			ExpectsError: false,
		},
		{
			Desc:         "namespaces command line argument",
			Args:         []string{"./kube-state-metrics", "--namespaces=default,kube-system"},
			ExpectsError: false,
		},
		{
			Desc:         "foo command line argument",
			Args:         []string{"./kube-state-metrics", "--foo=bar,baz"},
			ExpectsError: true,
		},
	}

	opts := NewOptions()
	opts.AddFlags(InitCommand)

	for _, test := range tests {
		t.Run(test.Desc, func(t *testing.T) {
			os.Args = test.Args

			err := opts.Parse()

			if !test.ExpectsError && err != nil {
				t.Errorf("Error for test with description: %s: %v", test.Desc, err.Error())
			}

			if test.ExpectsError && err == nil {
				t.Errorf("Expected error for test with description: %s", test.Desc)
			}
		})
	}
}

// A rejected option must abort Execute before Run starts anything.
func TestValidateRunsBeforeRun(t *testing.T) {
	tests := []struct {
		Desc         string
		Args         []string
		ExpectsError bool
	}{
		{
			Desc:         "node sharding rejects a resource without a spec.nodeName field selector",
			Args:         []string{"--node=node-1", "--resources=deployments"},
			ExpectsError: true,
		},
		{
			Desc:         "node sharding accepts pods",
			Args:         []string{"--node=node-1", "--resources=pods"},
			ExpectsError: false,
		},
	}

	for _, test := range tests {
		t.Run(test.Desc, func(t *testing.T) {
			ran := false
			cmd := &cobra.Command{
				Use:  "kube-state-metrics",
				Args: cobra.NoArgs,
				Run:  func(_ *cobra.Command, _ []string) { ran = true },
			}

			opts := NewOptions()
			opts.AddFlags(cmd)
			cmd.SetArgs(test.Args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)

			err := opts.Parse()
			if (err != nil) != test.ExpectsError {
				t.Fatalf("Parse() error = %v, expectsError %v", err, test.ExpectsError)
			}
			if ran == test.ExpectsError {
				t.Errorf("Run called = %v, expectsError %v", ran, test.ExpectsError)
			}
		})
	}
}

func TestUnmarshalConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  string
		wantErr bool
	}{
		{name: "known keys", config: "custom_resource_state_config_file: /etc/ksm/crs.yaml\nport: 9090\n"},
		{name: "empty file", config: ""},
		{name: "removed key", config: "custom_resource_config_file: /etc/ksm/crs.yaml\n", wantErr: true},
		{name: "misspelled key", config: "prot: 9090\n", wantErr: true},
		{name: "command line only key", config: "config: /etc/ksm/other.yaml\n", wantErr: true},
		{name: "help key", config: "help: true\n", wantErr: true},
		{name: "continue without config key", config: "continue_without_config: true\n", wantErr: true},
		{name: "invalid yaml", config: "port: [\n", wantErr: true},
		{name: "leading document marker", config: "---\nport: 9090\n"},
		{name: "trailing empty document", config: "port: 9090\n---\n"},
		{name: "removed key in a second document", config: "port: 9090\n---\ncustom_resource_config_file: /etc/ksm/crs.yaml\n", wantErr: true},
		{name: "invalid yaml in a second document", config: "port: 9090\n---\nport: [\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := NewOptions()
			if err := UnmarshalConfigFile([]byte(tc.config), opts); (err != nil) != tc.wantErr {
				t.Fatalf("UnmarshalConfigFile() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}

	opts := NewOptions()
	if err := UnmarshalConfigFile([]byte("custom_resource_state_config_file: /etc/ksm/crs.yaml\nport: 9090\n"), opts); err != nil {
		t.Fatal(err)
	}
	if opts.CustomResourceConfigFile != "/etc/ksm/crs.yaml" || opts.Port != 9090 {
		t.Fatalf("expected the config values to be applied, got crs=%q port=%d", opts.CustomResourceConfigFile, opts.Port)
	}

	// A set in the file replaces the command line one; sets it leaves out
	// keep theirs.
	opts = NewOptions()
	opts.Resources = ResourceSet{"configmaps": {}}
	opts.MetricDenylist = MetricSet{"kube_pod_info": {}}
	if err := UnmarshalConfigFile([]byte("resources: {pods: {}}\nmetric_allowlist: {kube_pod_labels: {}}\n"), opts); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(opts.Resources, ResourceSet{"pods": {}}) {
		t.Errorf("expected the file's resources to replace the command line ones, got %v", opts.Resources)
	}
	if !maps.Equal(opts.MetricAllowlist, MetricSet{"kube_pod_labels": {}}) {
		t.Errorf("expected the file's metric allowlist, got %v", opts.MetricAllowlist)
	}
	if !maps.Equal(opts.MetricDenylist, MetricSet{"kube_pod_info": {}}) {
		t.Errorf("expected the command line metric denylist to be kept, got %v", opts.MetricDenylist)
	}

	// A rejected file leaves the options as they were, although the decoder
	// goes on past the value of the wrong type.
	opts = NewOptions()
	if err := UnmarshalConfigFile([]byte("port: abc\nnamespaces: [x]\n"), opts); err == nil {
		t.Fatal("expected a value of the wrong type to be rejected")
	}
	if len(opts.Namespaces) != 0 || opts.Port != NewOptions().Port {
		t.Fatalf("expected a rejected file to leave the options unchanged, got namespaces=%v port=%d", opts.Namespaces, opts.Port)
	}

	// The removed key's error names its replacement.
	err := UnmarshalConfigFile([]byte("custom_resource_config_file: /etc/ksm/crs.yaml\n"), NewOptions())
	if err == nil || !strings.Contains(err.Error(), "use custom_resource_state_config_file instead") {
		t.Fatalf("expected the error for the removed key to name its replacement, got %v", err)
	}
}

// TestConfigFileKeysDocumented checks that the options config file keys listed
// in the CLI arguments docs are exactly the keys UnmarshalConfigFile accepts,
// so the list stays complete as options are added or removed.
func TestConfigFileKeysDocumented(t *testing.T) {
	var accepted []string
	typ := reflect.TypeFor[Options]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		tag, ok := field.Tag.Lookup("yaml")
		if !ok {
			// The decoder accepts an exported field without a tag under its
			// lowercased name, which the docs would then miss.
			if field.IsExported() {
				t.Errorf("exported field %s has no yaml tag, so the options config file accepts it as %q", field.Name, strings.ToLower(field.Name))
			}
			continue
		}
		if tag == "-" {
			continue
		}
		accepted = append(accepted, strings.Split(tag, ",")[0])
	}

	doc, err := os.ReadFile("../../docs/developer/cli-arguments.md.tpl")
	if err != nil {
		t.Fatal(err)
	}
	var documented []string
	for _, m := range regexp.MustCompile("(?m)^\\| `([^`]+)` \\| `--").FindAllStringSubmatch(string(doc), -1) {
		documented = append(documented, m[1])
	}

	slices.Sort(accepted)
	slices.Sort(documented)
	if !slices.Equal(accepted, documented) {
		t.Errorf("documented options config file keys do not match the accepted keys:\naccepted:   %v\ndocumented: %v", accepted, documented)
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Options)
		wantErr bool
	}{
		{
			name:   "defaults are valid",
			mutate: func(_ *Options) {},
		},
		{
			name:    "gomemlimit ratio above 1 without node",
			mutate:  func(o *Options) { o.AutoGoMemlimitRatio = 5.0 },
			wantErr: true,
		},
		{
			name:    "gomemlimit ratio of 0 without node",
			mutate:  func(o *Options) { o.AutoGoMemlimitRatio = 0 },
			wantErr: true,
		},
		{
			name:    "gomemlimit ratio of NaN",
			mutate:  func(o *Options) { o.AutoGoMemlimitRatio = math.NaN() },
			wantErr: true,
		},
		{
			name:   "gomemlimit refresh interval",
			mutate: func(o *Options) { o.AutoGoMemlimitRefreshInterval = time.Minute },
		},
		{
			name:    "negative gomemlimit refresh interval",
			mutate:  func(o *Options) { o.AutoGoMemlimitRefreshInterval = -time.Second },
			wantErr: true,
		},
		{
			name:    "negative object limit without node",
			mutate:  func(o *Options) { o.ObjectLimit = -1 },
			wantErr: true,
		},
		{
			name:    "gomemlimit ratio above 1 with node",
			mutate:  func(o *Options) { o.Node = "node-1"; o.AutoGoMemlimitRatio = 5.0 },
			wantErr: true,
		},
		{
			name:    "node scoped run with an unshardable resource",
			mutate:  func(o *Options) { o.Node = "node-1"; o.Resources = ResourceSet{"deployments": struct{}{}} },
			wantErr: true,
		},
		{
			name:   "node scoped run with pods",
			mutate: func(o *Options) { o.Node = "node-1"; o.Resources = ResourceSet{"pods": struct{}{}} },
		},
		{
			// The resource restriction exists because --node filters by
			// spec.nodeName, so it must stay scoped to node-mode runs.
			name:   "non-node run with an unshardable resource",
			mutate: func(o *Options) { o.Resources = ResourceSet{"deployments": struct{}{}} },
		},
		{
			name:    "zero total shards",
			mutate:  func(o *Options) { o.TotalShards = 0 },
			wantErr: true,
		},
		{
			name:    "negative total shards",
			mutate:  func(o *Options) { o.TotalShards = -1 },
			wantErr: true,
		},
		{
			name:    "shard index beyond total shards",
			mutate:  func(o *Options) { o.Shard = 3; o.TotalShards = 3 },
			wantErr: true,
		},
		{
			name:    "negative shard index",
			mutate:  func(o *Options) { o.Shard = -1 },
			wantErr: true,
		},
		{
			name:   "last shard of a sharded set",
			mutate: func(o *Options) { o.Shard = 2; o.TotalShards = 3 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := NewOptions()
			// AddFlags applies the defaults; it panics if called twice on one command.
			opts.AddFlags(&cobra.Command{})
			tc.mutate(opts)

			if err := opts.Validate(); (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestOptionsClone(t *testing.T) {
	opts := NewOptions()
	opts.AnnotationsAllowList = LabelsAllowList{"pods": {"team"}}
	opts.LabelsAllowList = LabelsAllowList{"pods": {"app"}}
	opts.MetricAllowlist = MetricSet{"kube_pod_info": {}}
	opts.MetricDenylist = MetricSet{"kube_pod_labels": {}}
	opts.MetricOptInList = MetricSet{"kube_pod_ips": {}}
	opts.Resources = ResourceSet{"pods": {}}
	opts.Namespaces = NamespaceList{"team-a"}
	opts.NamespacesDenylist = NamespaceList{"team-b"}
	opts.Port = 8080

	c := opts.Clone()
	// The clone is the baseline of each config reload, so it has to carry
	// every value over, not only be independent of the original.
	if !reflect.DeepEqual(c, opts) {
		t.Fatalf("clone differs from the original:\n got %+v\nwant %+v", c, opts)
	}

	c.AnnotationsAllowList["secrets"] = []string{"*"}
	c.AnnotationsAllowList["pods"][0] = "changed"
	c.LabelsAllowList["secrets"] = []string{"*"}
	c.MetricAllowlist["changed"] = struct{}{}
	c.MetricDenylist["changed"] = struct{}{}
	c.MetricOptInList["changed"] = struct{}{}
	c.Resources["secrets"] = struct{}{}
	c.Namespaces[0] = "changed"
	c.NamespacesDenylist[0] = "changed"
	c.Port = 9090

	if len(opts.AnnotationsAllowList) != 1 || opts.AnnotationsAllowList["pods"][0] != "team" {
		t.Errorf("AnnotationsAllowList shared with clone: %v", opts.AnnotationsAllowList)
	}
	if len(opts.LabelsAllowList) != 1 {
		t.Errorf("LabelsAllowList shared with clone: %v", opts.LabelsAllowList)
	}
	if len(opts.MetricAllowlist) != 1 || len(opts.MetricDenylist) != 1 || len(opts.MetricOptInList) != 1 {
		t.Errorf("metric lists shared with clone: %v %v %v", opts.MetricAllowlist, opts.MetricDenylist, opts.MetricOptInList)
	}
	if len(opts.Resources) != 1 {
		t.Errorf("Resources shared with clone: %v", opts.Resources)
	}
	if opts.Namespaces[0] != "team-a" || opts.NamespacesDenylist[0] != "team-b" {
		t.Errorf("namespace lists shared with clone: %v %v", opts.Namespaces, opts.NamespacesDenylist)
	}
	if opts.Port != 8080 {
		t.Errorf("Port changed through clone: %d", opts.Port)
	}
}

func TestApplyLoggingFormatKeepsVerbosity(t *testing.T) {
	t.Cleanup(func() { _ = logsapi.ResetForTest(nil) })
	opts := NewOptions()
	cmd := &cobra.Command{}
	opts.AddFlags(cmd)
	if err := cmd.Flags().Parse([]string{"--logging-format=json", "-v=3"}); err != nil {
		t.Fatal(err)
	}

	if err := opts.ApplyLoggingFormat(); err != nil {
		t.Fatal(err)
	}

	if !klog.V(3).Enabled() {
		t.Error("expected -v=3 to survive switching to the json format")
	}
	if klog.V(4).Enabled() {
		t.Error("expected verbosity 4 to stay disabled")
	}
}

func TestApplyLoggingFormatRejectsFileOutput(t *testing.T) {
	tests := [][]string{
		{"--log_dir=/tmp"},
		{"--log_file=/tmp/ksm.log"},
		{"--logtostderr=false"},
	}
	for _, args := range tests {
		t.Run(args[0], func(t *testing.T) {
			opts := NewOptions()
			cmd := &cobra.Command{}
			opts.AddFlags(cmd)
			t.Cleanup(func() {
				for _, name := range []string{"log_dir", "log_file", "logtostderr"} {
					f := cmd.Flags().Lookup(name)
					_ = f.Value.Set(f.DefValue)
				}
			})
			if err := cmd.Flags().Parse(append([]string{"--logging-format=json"}, args...)); err != nil {
				t.Fatal(err)
			}
			if err := opts.ApplyLoggingFormat(); err == nil {
				t.Errorf("expected an error for %v", args)
			}
		})
	}
}
