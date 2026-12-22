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
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

func TestValidatingAdmissionPolicyStore(t *testing.T) {
	startTime := 1501569018
	metav1StartTime := metav1.Unix(int64(startTime), 0)
	failurePolicyFail := admissionregistrationv1.Fail
	failurePolicyIgnore := admissionregistrationv1.Ignore

	cases := []generateMetricsTestCase{
		{
			Obj: &admissionregistrationv1.ValidatingAdmissionPolicy{
				Name:            "validatingadmissionpolicy1",
				ResourceVersion: "123456",
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					ParamKind: &admissionregistrationv1.ParamKind{
						APIVersion: "rules.example.com/v1",
						Kind:       "Rule",
					},
					FailurePolicy: &failurePolicyFail,
				},
			},
			Want: `
				# HELP kube_validatingadmissionpolicy_info Information about the ValidatingAdmissionPolicy.
				# TYPE kube_validatingadmissionpolicy_info gauge
				kube_validatingadmissionpolicy_info{failure_policy="Fail",param_api_version="rules.example.com/v1",param_kind="Rule",validatingadmissionpolicy="validatingadmissionpolicy1"} 1
				`,
			MetricNames: []string{"kube_validatingadmissionpolicy_info"},
		},
		{
			Obj: &admissionregistrationv1.ValidatingAdmissionPolicy{
				Name:              "validatingadmissionpolicy2",
				CreationTimestamp: metav1StartTime,
				ResourceVersion:   "abcdef",
				Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
					FailurePolicy: &failurePolicyIgnore,
				},
			},
			Want: `
				# HELP kube_validatingadmissionpolicy_created Unix creation timestamp.
				# HELP kube_validatingadmissionpolicy_info Information about the ValidatingAdmissionPolicy.
				# TYPE kube_validatingadmissionpolicy_created gauge
				# TYPE kube_validatingadmissionpolicy_info gauge
				kube_validatingadmissionpolicy_created{validatingadmissionpolicy="validatingadmissionpolicy2"} 1.501569018e+09
				kube_validatingadmissionpolicy_info{failure_policy="Ignore",param_api_version="",param_kind="",validatingadmissionpolicy="validatingadmissionpolicy2"} 1
				`,
			MetricNames: []string{"kube_validatingadmissionpolicy_created", "kube_validatingadmissionpolicy_info"},
		},
		{
			AllowAnnotationsList: []string{"example.com/team"},
			AllowLabelsList:      []string{"app"},
			Obj: &admissionregistrationv1.ValidatingAdmissionPolicy{
				Name:        "allowlist",
				Annotations: map[string]string{"example.com/team": "sig", "other": "not-allowed"},
				Labels:      map[string]string{"app": "foobar", "other": "not-allowed"},
			},
			Want: `
				# HELP kube_validatingadmissionpolicy_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_validatingadmissionpolicy_labels Kubernetes labels converted to Prometheus labels.
				# TYPE kube_validatingadmissionpolicy_annotations gauge
				# TYPE kube_validatingadmissionpolicy_labels gauge
				kube_validatingadmissionpolicy_annotations{annotation_example_com_team="sig",validatingadmissionpolicy="allowlist"} 1
				kube_validatingadmissionpolicy_labels{label_app="foobar",validatingadmissionpolicy="allowlist"} 1
				`,
			MetricNames: []string{"kube_validatingadmissionpolicy_annotations", "kube_validatingadmissionpolicy_labels"},
		},
		{
			// Without allowlists, no annotations or labels are exposed.
			Obj: &admissionregistrationv1.ValidatingAdmissionPolicy{
				Name:        "no-allowlist",
				Annotations: map[string]string{"example.com/team": "sig"},
				Labels:      map[string]string{"app": "foobar"},
			},
			Want: `
				# HELP kube_validatingadmissionpolicy_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_validatingadmissionpolicy_labels Kubernetes labels converted to Prometheus labels.
				# TYPE kube_validatingadmissionpolicy_annotations gauge
				# TYPE kube_validatingadmissionpolicy_labels gauge
				`,
			MetricNames: []string{"kube_validatingadmissionpolicy_annotations", "kube_validatingadmissionpolicy_labels"},
		},
	}
	for i, c := range cases {
		c.Func = generator.ComposeMetricGenFuncs(validatingAdmissionPolicyMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.Headers = generator.ExtractMetricFamilyHeaders(validatingAdmissionPolicyMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.FamilyGens = validatingAdmissionPolicyMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList)
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %vth run:\n%s", i, err)
		}
	}
}
