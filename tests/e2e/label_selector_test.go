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

package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	v1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"k8s.io/kube-state-metrics/v2/internal"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

// Run the real CLI/server/reload path in a child process so its process-wide
// configuration watchers and exit behavior cannot leak into other tests.
func TestLabelSelectorProcess(t *testing.T) {
	if os.Getenv("KSM_LABEL_SELECTOR_TEST_PROCESS") != "1" {
		return
	}
	opts := options.NewOptions()
	cmd := &cobra.Command{Use: "kube-state-metrics", Run: func(_ *cobra.Command, _ []string) {
		internal.RunKubeStateMetricsWrapper(opts)
	}}
	opts.AddFlags(cmd)
	cmd.SetArgs(os.Args[slices.Index(os.Args, "--")+1:])
	if err := opts.Parse(); err != nil {
		t.Fatal(err)
	}
}

func TestLabelSelectorLifecycle(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run against an isolated Kubernetes API server")
	}
	testEnv := &envtest.Environment{
		CRDs: []*apiextensionsv1.CustomResourceDefinition{{
			ObjectMeta: metav1.ObjectMeta{Name: "widgets.selector.test"},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "selector.test",
				Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Kind: "Widget"},
				Scope: apiextensionsv1.NamespaceScoped,
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
					Name: "v1", Served: true, Storage: true,
					Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type: "object", XPreserveUnknownFields: ptr.To(true),
					}},
				}},
			},
		}},
	}
	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stopping API server: %v", err)
		}
	})
	ctx := context.Background()
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dynamicClient, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	widgets := dynamicClient.Resource(schema.GroupVersionResource{Group: "selector.test", Version: "v1", Resource: "widgets"})
	for i, team := range []string{"payments", "infra"} {
		ns := fmt.Sprintf("selector-%d", i)
		metadata := metav1.ObjectMeta{Name: ns, Labels: map[string]string{"team": team}}
		if _, err := client.CoreV1().Namespaces().Create(ctx, &v1.Namespace{ObjectMeta: metadata}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		metadata.Name = "sample"
		if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, &v1.ConfigMap{ObjectMeta: metadata}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "selector.test/v1", "kind": "Widget",
			"metadata": map[string]any{"name": "sample", "labels": map[string]any{"team": team}},
		}}
		if _, err := widgets.Namespace(ns).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"test": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"test": {ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}},
		Contexts:       map[string]*clientcmdapi.Context{"test": {Cluster: "test", AuthInfo: "test"}},
		CurrentContext: "test",
	}, kubeconfig); err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(dir, "options.yaml")
	writeSelector := func(selector string) {
		t.Helper()
		// Atomic replacement avoids observing a partially written configuration.
		temp := filepath.Join(dir, "next.yaml")
		if err := os.WriteFile(temp, []byte(fmt.Sprintf("label_selector: %q\n", selector)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(temp, configFile); err != nil {
			t.Fatal(err)
		}
	}
	writeSelector("team=payments")
	crConfig := `spec:
  resources:
    - groupVersionKind:
        group: selector.test
        version: v1
        kind: Widget
      labelsFromPath:
        name: [metadata, name]
        namespace: [metadata, namespace]
      metrics:
        - name: generation
          help: Widget generation.
          each:
            type: Gauge
            gauge:
              path: [metadata, generation]
`
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	port, telemetryPort := unusedPort(t), unusedPort(t)
	// Execute only this test binary, as returned by os.Executable.
	process := exec.Command(executable, //nolint:gosec
		"-test.run=^TestLabelSelectorProcess$", "--",
		"--kubeconfig="+kubeconfig, "--config="+configFile,
		"--host=127.0.0.1", "--telemetry-host=127.0.0.1",
		fmt.Sprintf("--port=%d", port), fmt.Sprintf("--telemetry-port=%d", telemetryPort),
		"--resources=configmaps,namespaces", "--namespaces=selector-0,selector-1",
		"--label-selector=team=flag", "--custom-resource-state-config="+crConfig,
	)
	process.Env = append(os.Environ(), "KSM_LABEL_SELECTOR_TEST_PROCESS=1")
	logFile, err := os.CreateTemp(dir, "ksm-*.log")
	if err != nil {
		t.Fatal(err)
	}
	process.Stdout, process.Stderr = logFile, logFile
	if err := process.Start(); err != nil {
		logFile.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = process.Process.Kill()
		_ = process.Wait()
		_ = logFile.Close()
		logs, _ := os.ReadFile(logFile.Name())
		if strings.Contains(string(logs), "WARNING: DATA RACE") {
			t.Error("race detected in KSM subprocess")
		}
		if t.Failed() {
			t.Logf("KSM output:\n%s", logs)
		}
	})
	url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)

	// YAML wins over the flag. The unlabeled CRD must still be discovered.
	assertSelectorMetrics(t, url, []string{"selector-0"}, []string{"selector-0"}, []string{"selector-0"})

	// Move both kinds across the selector boundary without restarting KSM.
	for i, team := range []string{"infra", "payments"} {
		ns := fmt.Sprintf("selector-%d", i)
		cm, err := client.CoreV1().ConfigMaps(ns).Get(ctx, "sample", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cm.Labels["team"] = team
		if _, err := client.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		obj, err := widgets.Namespace(ns).Get(ctx, "sample", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		obj.SetLabels(map[string]string{"team": team})
		if _, err := widgets.Namespace(ns).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	assertSelectorMetrics(t, url, []string{"selector-1"}, []string{"selector-1"}, []string{"selector-0"})

	// Reload must replace the selector and rebuild stores, including CRS stores.
	writeSelector("team=infra")
	assertSelectorMetrics(t, url, []string{"selector-0"}, []string{"selector-0"}, []string{"selector-1"})
	writeSelector("")
	both := []string{"selector-0", "selector-1"}
	assertSelectorMetrics(t, url, both, both, both)

	if err := client.CoreV1().ConfigMaps("selector-0").Delete(ctx, "sample", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := widgets.Namespace("selector-0").Delete(ctx, "sample", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	assertSelectorMetrics(t, url, []string{"selector-1"}, []string{"selector-1"}, both)
}

func unusedPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// Match samples, not HELP/TYPE lines, and ensure multi-namespace collection
// doesn't duplicate the cluster-scoped namespace samples.
func matchingNamespaces(body, metricName string, want []string) bool {
	var got []string
	for line := range strings.SplitSeq(body, "\n") {
		if !strings.HasPrefix(line, metricName+"{") {
			continue
		}
		for _, ns := range []string{"selector-0", "selector-1"} {
			if strings.Contains(line, fmt.Sprintf("namespace=%q", ns)) {
				got = append(got, ns)
			}
		}
	}
	slices.Sort(got)
	return slices.Equal(got, want)
}

func assertSelectorMetrics(t *testing.T, url string, configMaps, customResources, namespaces []string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	var last string
	httpClient := &http.Client{Timeout: time.Second}
	for time.Now().Before(deadline) {
		resp, err := httpClient.Get(url)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			last = string(body)
			if readErr == nil && resp.StatusCode == http.StatusOK &&
				matchingNamespaces(last, "kube_configmap_info", configMaps) &&
				matchingNamespaces(last, "kube_customresource_generation", customResources) &&
				matchingNamespaces(last, "kube_namespace_created", namespaces) {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("metrics did not converge; wanted configmaps=%v widgets=%v namespaces=%v\n%s",
		configMaps, customResources, namespaces, last)
}
