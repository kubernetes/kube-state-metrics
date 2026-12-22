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

package store

import (
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

func TestValidatingWebhookConfigurationStore(t *testing.T) {
	startTime := 1501569018
	metav1StartTime := metav1.Unix(int64(startTime), 0)
	externalURL := "example.com"

	cases := []generateMetricsTestCase{
		{
			Obj: &admissionregistrationv1.ValidatingWebhookConfiguration{
				Name:            "validatingwebhookconfiguration1",
				ResourceVersion: "123456",
			},
			Want: `
				# HELP kube_validatingwebhookconfiguration_info Information about the ValidatingWebhookConfiguration.
				# HELP kube_validatingwebhookconfiguration_metadata_resource_version Resource version representing a specific version of the ValidatingWebhookConfiguration.
				# TYPE kube_validatingwebhookconfiguration_info gauge
				# TYPE kube_validatingwebhookconfiguration_metadata_resource_version gauge
				kube_validatingwebhookconfiguration_info{validatingwebhookconfiguration="validatingwebhookconfiguration1"} 1
				kube_validatingwebhookconfiguration_metadata_resource_version{validatingwebhookconfiguration="validatingwebhookconfiguration1"} 123456
				`,
			MetricNames: []string{"kube_validatingwebhookconfiguration_info", "kube_validatingwebhookconfiguration_metadata_resource_version"},
		},
		{
			Obj: &admissionregistrationv1.ValidatingWebhookConfiguration{
				Name:              "validatingwebhookconfiguration2",
				CreationTimestamp: metav1StartTime,
				ResourceVersion:   "abcdef",
			},
			Want: `
			# HELP kube_validatingwebhookconfiguration_created Unix creation timestamp.
			# HELP kube_validatingwebhookconfiguration_info Information about the ValidatingWebhookConfiguration.
			# HELP kube_validatingwebhookconfiguration_metadata_resource_version Resource version representing a specific version of the ValidatingWebhookConfiguration.
			# TYPE kube_validatingwebhookconfiguration_created gauge
			# TYPE kube_validatingwebhookconfiguration_info gauge
			# TYPE kube_validatingwebhookconfiguration_metadata_resource_version gauge
			kube_validatingwebhookconfiguration_created{validatingwebhookconfiguration="validatingwebhookconfiguration2"} 1.501569018e+09
			kube_validatingwebhookconfiguration_info{validatingwebhookconfiguration="validatingwebhookconfiguration2"} 1
			`,
			MetricNames: []string{"kube_validatingwebhookconfiguration_created", "kube_validatingwebhookconfiguration_info", "kube_validatingwebhookconfiguration_metadata_resource_version"},
		},
		{
			Obj: &admissionregistrationv1.ValidatingWebhookConfiguration{
				Name:              "validatingwebhookconfiguration3",
				CreationTimestamp: metav1StartTime,
				ResourceVersion:   "abcdef",
				Webhooks: []admissionregistrationv1.ValidatingWebhook{
					{
						Name: "webhook_with_service",
						ClientConfig: admissionregistrationv1.WebhookClientConfig{
							Service: &admissionregistrationv1.ServiceReference{Name: "svc", Namespace: "ns"},
						},
					},
					{
						Name: "webhook_with_external_url",
						ClientConfig: admissionregistrationv1.WebhookClientConfig{
							URL: &externalURL,
						},
					},
				},
			},
			Want: `
			# HELP kube_validatingwebhookconfiguration_webhook_clientconfig_service Service used by the apiserver to connect to a validating webhook.
			# TYPE kube_validatingwebhookconfiguration_webhook_clientconfig_service gauge
			kube_validatingwebhookconfiguration_webhook_clientconfig_service{webhook_name="webhook_with_external_url",service_name="",service_namespace="",validatingwebhookconfiguration="validatingwebhookconfiguration3"} 1
			kube_validatingwebhookconfiguration_webhook_clientconfig_service{webhook_name="webhook_with_service",service_name="svc",service_namespace="ns",validatingwebhookconfiguration="validatingwebhookconfiguration3"} 1
			`,
			MetricNames: []string{"kube_validatingwebhookconfiguration_webhook_clientconfig_service"},
		},
		{
			AllowAnnotationsList: []string{"example.com/team"},
			AllowLabelsList:      []string{"app"},
			Obj: &admissionregistrationv1.ValidatingWebhookConfiguration{
				Name:        "allowlist",
				Annotations: map[string]string{"example.com/team": "sig", "other": "not-allowed"},
				Labels:      map[string]string{"app": "foobar", "other": "not-allowed"},
			},
			Want: `
				# HELP kube_validatingwebhookconfiguration_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_validatingwebhookconfiguration_labels Kubernetes labels converted to Prometheus labels.
				# TYPE kube_validatingwebhookconfiguration_annotations gauge
				# TYPE kube_validatingwebhookconfiguration_labels gauge
				kube_validatingwebhookconfiguration_annotations{annotation_example_com_team="sig",validatingwebhookconfiguration="allowlist"} 1
				kube_validatingwebhookconfiguration_labels{label_app="foobar",validatingwebhookconfiguration="allowlist"} 1
				`,
			MetricNames: []string{"kube_validatingwebhookconfiguration_annotations", "kube_validatingwebhookconfiguration_labels"},
		},
		{
			// Without allowlists, no annotations or labels are exposed.
			Obj: &admissionregistrationv1.ValidatingWebhookConfiguration{
				Name:        "no-allowlist",
				Annotations: map[string]string{"example.com/team": "sig"},
				Labels:      map[string]string{"app": "foobar"},
			},
			Want: `
				# HELP kube_validatingwebhookconfiguration_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_validatingwebhookconfiguration_labels Kubernetes labels converted to Prometheus labels.
				# TYPE kube_validatingwebhookconfiguration_annotations gauge
				# TYPE kube_validatingwebhookconfiguration_labels gauge
				`,
			MetricNames: []string{"kube_validatingwebhookconfiguration_annotations", "kube_validatingwebhookconfiguration_labels"},
		},
	}
	for i, c := range cases {
		c.Func = generator.ComposeMetricGenFuncs(validatingWebhookConfigurationMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.Headers = generator.ExtractMetricFamilyHeaders(validatingWebhookConfigurationMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.FamilyGens = validatingWebhookConfigurationMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList)
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %vth run:\n%s", i, err)
		}
	}
}
