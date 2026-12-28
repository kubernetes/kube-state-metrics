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

package internal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/cobra"

	"k8s.io/kube-state-metrics/v2/pkg/options"
)

func TestLoadConfigFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	writeConfig := func(content string) {
		t.Helper()
		if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	base := options.NewOptions()
	// AddFlags applies the defaults, which the file is validated with.
	base.AddFlags(&cobra.Command{})
	base.Config = configPath
	base.CustomResourceConfigFile = "/etc/ksm/from-flag.yaml"
	base.Kubeconfig = "/etc/ksm/kubeconfig-from-flag"
	base.Resources = options.ResourceSet{"configmaps": {}}

	t.Run("missing file is left to the run", func(t *testing.T) {
		configFile, got, err := loadConfigFile(base)
		if err != nil || configFile != nil {
			t.Fatalf("got (%q, %v), want no contents and no error", configFile, err)
		}
		if got.CustomResourceConfigFile != "/etc/ksm/from-flag.yaml" {
			t.Errorf("expected the flags, got %q", got.CustomResourceConfigFile)
		}
	})

	tests := []struct {
		name           string
		config         string
		wantCRC        string
		wantKubeconfig string
		wantErr        bool
	}{
		{
			name:           "config file overrides the flags",
			config:         "custom_resource_state_config_file: /etc/ksm/from-config.yaml\nkubeconfig: /etc/ksm/kubeconfig-from-config\n",
			wantCRC:        "/etc/ksm/from-config.yaml",
			wantKubeconfig: "/etc/ksm/kubeconfig-from-config",
		},
		{
			name:           "override removed falls back to the flags",
			config:         "port: 8080\n",
			wantCRC:        "/etc/ksm/from-flag.yaml",
			wantKubeconfig: "/etc/ksm/kubeconfig-from-flag",
		},
		{
			name:           "empty file",
			config:         "",
			wantCRC:        "/etc/ksm/from-flag.yaml",
			wantKubeconfig: "/etc/ksm/kubeconfig-from-flag",
		},
		{name: "unparsable config file", config: "port: [\n", wantErr: true},
		{name: "unknown key", config: "prot: 9090\n", wantErr: true},
		{name: "removed key", config: "custom_resource_config_file: /etc/ksm/removed.yaml\n", wantErr: true},
		// Decodes, but the run would serve nothing with it.
		{name: "negative store sync timeout", config: "store_sync_timeout: -1s\n", wantErr: true},
		{name: "invalid value", config: "total_shards: 0\n", wantErr: true},
		{name: "shard out of range", config: "shard: 2\ntotal_shards: 2\n", wantErr: true},
		// The file's resources replace configmaps from the command line, so
		// they are what is validated for sharding by node.
		{
			name:           "resources replace the flags before validation",
			config:         "node: node-1\nresources: {pods: {}}\n",
			wantCRC:        "/etc/ksm/from-flag.yaml",
			wantKubeconfig: "/etc/ksm/kubeconfig-from-flag",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writeConfig(tt.config)
			configFile, got, err := loadConfigFile(base)
			if (err != nil) != tt.wantErr {
				t.Fatalf("got error %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			// The run is given these contents instead of reading the file
			// again, and nil would tell it that there is no config file.
			if configFile == nil || string(configFile) != tt.config {
				t.Errorf("got contents %q, want %q", configFile, tt.config)
			}
			if got.CustomResourceConfigFile != tt.wantCRC || got.Kubeconfig != tt.wantKubeconfig {
				t.Errorf("got (%q, %q), want (%q, %q)", got.CustomResourceConfigFile, got.Kubeconfig, tt.wantCRC, tt.wantKubeconfig)
			}
		})
	}
	if base.CustomResourceConfigFile != "/etc/ksm/from-flag.yaml" || base.Kubeconfig != "/etc/ksm/kubeconfig-from-flag" {
		t.Errorf("the base options must not change, got (%q, %q)", base.CustomResourceConfigFile, base.Kubeconfig)
	}

	t.Run("no config file", func(t *testing.T) {
		if configFile, _, err := loadConfigFile(options.NewOptions()); err != nil || configFile != nil {
			t.Errorf("got (%q, %v), want no contents and no error", configFile, err)
		}
	})

	// A directory exists but cannot be read as a file, like a file without
	// read permission, and the run would exit on it.
	t.Run("unreadable file", func(t *testing.T) {
		unreadable := options.NewOptions()
		unreadable.Config = dir
		if _, _, err := loadConfigFile(unreadable); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestMovableWatch(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.yaml")
	second := filepath.Join(dir, "second.yaml")
	for _, f := range []string{first, second} {
		if err := os.WriteFile(f, []byte("a: 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	events := make(chan fsnotify.Event, 16)
	onChange := func(e fsnotify.Event) { events <- e }
	w := &movableWatch{name: "test file"}
	t.Cleanup(func() { w.watch("", onChange) })

	w.watch(first, onChange)
	w.watch(second, onChange)

	if err := os.WriteFile(first, []byte("a: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectNoEvent(t, events)

	if err := os.WriteFile(second, []byte("a: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectEvent(t, events)
}

func TestConfigStatus(t *testing.T) {
	// reporter returns the reportRejected callback of a run and counts its calls.
	reporter := func() (*int, func()) {
		var n int
		return &n, func() { n++ }
	}

	t.Run("rejected before the run reports in", func(t *testing.T) {
		s := &configStatus{}
		onReady := s.newRun(false)
		// A reload is rejected while the run is still starting, then the run
		// reports the file it was started with as loaded.
		s.reject()
		n, report := reporter()
		onReady(report)
		if *n != 1 {
			t.Fatalf("expected the rejection to be applied once the run reports in, got %d calls", *n)
		}
	})

	t.Run("rejected after the run reported in", func(t *testing.T) {
		s := &configStatus{}
		n, report := reporter()
		s.newRun(false)(report)
		if *n != 0 {
			t.Fatalf("expected no rejection for an accepted file, got %d calls", *n)
		}
		s.reject()
		if *n != 1 {
			t.Fatalf("expected the rejection to be applied, got %d calls", *n)
		}
	})

	t.Run("restarted with a rejected file", func(t *testing.T) {
		s := &configStatus{}
		n, report := reporter()
		s.newRun(true)(report)
		if *n != 1 {
			t.Fatalf("expected the rejection to carry over to the restarted run, got %d calls", *n)
		}
	})

	t.Run("accepted reload clears the rejection", func(t *testing.T) {
		s := &configStatus{}
		s.newRun(false)
		s.reject()
		n, report := reporter()
		s.newRun(false)(report)
		if *n != 0 {
			t.Fatalf("expected no rejection for the new run, got %d calls", *n)
		}
	})

	t.Run("chmod is only handled while rejected or not serving", func(t *testing.T) {
		s := &configStatus{}
		s.newRun(false)
		if !s.ignoresChmod(true, true) {
			t.Fatal("expected a chmod of an accepted file to be ignored")
		}
		if s.ignoresChmod(true, false) {
			t.Fatal("expected a chmod to be handled while not serving")
		}
		if s.ignoresChmod(false, true) {
			t.Fatal("expected a write never to be ignored")
		}
		s.reject()
		if s.ignoresChmod(true, true) {
			t.Fatal("expected a chmod of a rejected file to be handled")
		}
		s.newRun(true)
		if s.ignoresChmod(true, true) {
			t.Fatal("expected a restart with a rejected file to stay rejected")
		}
		s.newRun(false)
		if !s.ignoresChmod(true, true) {
			t.Fatal("expected an accepted reload to clear the rejection")
		}
	})

	t.Run("a replaced run cannot report in", func(t *testing.T) {
		s := &configStatus{}
		stale := s.newRun(false)
		current := s.newRun(false)
		staleN, staleReport := reporter()
		n, report := reporter()
		current(report)
		stale(staleReport)
		s.reject()
		if *staleN != 0 || *n != 1 {
			t.Fatalf("expected only the current run to be marked, got stale=%d current=%d", *staleN, *n)
		}
	})
}
