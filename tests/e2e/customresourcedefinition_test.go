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

package e2e

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"k8s.io/kube-state-metrics/v2/internal"
	"k8s.io/kube-state-metrics/v2/pkg/options"
	ksmFramework "k8s.io/kube-state-metrics/v2/tests/e2e/framework"
)

// TestCustomResourceDefinitionMetrics runs kube-state-metrics with the opt-in
// customresourcedefinitions resource enabled and checks that the metrics of
// the CRD in tests/manifests/customresourcedefinition.yaml are exposed.
//
// kube-state-metrics impersonates the kube-state-metrics ServiceAccount, so
// the test also checks the RBAC rules in examples/standard. tests/e2e.sh
// creates both the CRD and the RBAC rules before running this test.
func TestCustomResourceDefinitionMetrics(t *testing.T) {
	kubeconfig, found := os.LookupEnv("KUBECONFIG")
	if !found {
		t.Fatalf("KUBECONFIG environment variable not set")
	}

	// Write a copy of the kubeconfig that impersonates the ServiceAccount.
	config, err := clientcmd.LoadFromFile(kubeconfig)
	if err != nil {
		t.Fatalf("failed to load kubeconfig: %v", err)
	}
	kubeContext, ok := config.Contexts[config.CurrentContext]
	if !ok {
		t.Fatalf("current context %q not found in kubeconfig", config.CurrentContext)
	}
	authInfo, ok := config.AuthInfos[kubeContext.AuthInfo]
	if !ok {
		t.Fatalf("user %q not found in kubeconfig", kubeContext.AuthInfo)
	}
	authInfo.Impersonate = "system:serviceaccount:kube-system:kube-state-metrics"
	impersonatingKubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*config, impersonatingKubeconfig); err != nil {
		t.Fatalf("failed to write kubeconfig: %v", err)
	}

	opts := options.NewOptions()
	cmd := options.InitCommand
	opts.AddFlags(cmd)

	opts.Resources = options.ResourceSet{"customresourcedefinitions": struct{}{}}
	opts.Kubeconfig = impersonatingKubeconfig
	if err := opts.Parse(); err != nil {
		t.Fatalf("failed to parse options: %v", err)
	}
	klog.InfoS("parsed options", "options", opts)

	go internal.RunKubeStateMetricsWrapper(opts)

	err = wait.PollUntilContextTimeout(context.TODO(), 1*time.Second, 20*time.Second, true, func(_ context.Context) (bool, error) {
		conn, err := net.Dial("tcp", "localhost:8080")
		if err != nil {
			return false, nil
		}
		err = conn.Close()
		if err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("failed while waiting for port 8080 to come up: %v", err)
	}

	f, err := ksmFramework.New("http://localhost:8080", "http://localhost:8081")
	if err != nil {
		t.Fatalf("failed to create test framework: %v", err)
	}

	expected := map[string]map[string]string{
		"kube_customresourcedefinition_info": {
			"customresourcedefinition": "foos.test.example.com",
			"group":                    "test.example.com",
			"kind":                     "Foo",
			"scope":                    "Namespaced",
		},
		"kube_customresourcedefinition_created": {
			"customresourcedefinition": "foos.test.example.com",
		},
	}
	for metric, labels := range expected {
		err = wait.PollUntilContextTimeout(context.TODO(), 1*time.Second, 20*time.Second, true, func(_ context.Context) (bool, error) {
			found, err := f.HasMetricWithLabels(metric, labels)
			if err != nil {
				klog.ErrorS(err, "failed to check for metric", "metric", metric)
				return false, nil
			}
			return found, nil
		})
		if err != nil {
			t.Fatalf("failed while waiting for metric %s with labels %v: %v", metric, labels, err)
		}
	}
}
