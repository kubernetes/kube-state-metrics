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

func TestMutatingAdmissionPolicyStore(t *testing.T) {
	startTime := 1501569018
	metav1StartTime := metav1.Unix(int64(startTime), 0)
	failurePolicyFail := admissionregistrationv1.Fail
	failurePolicyIgnore := admissionregistrationv1.Ignore
	reinvocationPolicyNever := admissionregistrationv1.NeverReinvocationPolicy
	reinvocationPolicyIfNeeded := admissionregistrationv1.IfNeededReinvocationPolicy

	cases := []generateMetricsTestCase{
		{
			Obj: &admissionregistrationv1.MutatingAdmissionPolicy{
				Name:            "mutatingadmissionpolicy1",
				ResourceVersion: "123456",
				Spec: admissionregistrationv1.MutatingAdmissionPolicySpec{
					ParamKind: &admissionregistrationv1.ParamKind{
						APIVersion: "rules.example.com/v1",
						Kind:       "Rule",
					},
					FailurePolicy:      &failurePolicyFail,
					ReinvocationPolicy: reinvocationPolicyNever,
				},
			},
			Want: `
				# HELP kube_mutatingadmissionpolicy_info Information about the MutatingAdmissionPolicy.
				# TYPE kube_mutatingadmissionpolicy_info gauge
				kube_mutatingadmissionpolicy_info{failure_policy="Fail",param_api_version="rules.example.com/v1",param_kind="Rule",reinvocation_policy="Never",mutatingadmissionpolicy="mutatingadmissionpolicy1"} 1
				`,
			MetricNames: []string{"kube_mutatingadmissionpolicy_info"},
		},
		{
			Obj: &admissionregistrationv1.MutatingAdmissionPolicy{
				Name:              "mutatingadmissionpolicy2",
				CreationTimestamp: metav1StartTime,
				ResourceVersion:   "abcdef",
				Spec: admissionregistrationv1.MutatingAdmissionPolicySpec{
					FailurePolicy:      &failurePolicyIgnore,
					ReinvocationPolicy: reinvocationPolicyIfNeeded,
				},
			},
			Want: `
				# HELP kube_mutatingadmissionpolicy_created Unix creation timestamp.
				# HELP kube_mutatingadmissionpolicy_info Information about the MutatingAdmissionPolicy.
				# TYPE kube_mutatingadmissionpolicy_created gauge
				# TYPE kube_mutatingadmissionpolicy_info gauge
				kube_mutatingadmissionpolicy_created{mutatingadmissionpolicy="mutatingadmissionpolicy2"} 1.501569018e+09
				kube_mutatingadmissionpolicy_info{failure_policy="Ignore",param_api_version="",param_kind="",reinvocation_policy="IfNeeded",mutatingadmissionpolicy="mutatingadmissionpolicy2"} 1
				`,
			MetricNames: []string{"kube_mutatingadmissionpolicy_created", "kube_mutatingadmissionpolicy_info"},
		},
		{
			AllowAnnotationsList: []string{"example.com/team"},
			AllowLabelsList:      []string{"app"},
			Obj: &admissionregistrationv1.MutatingAdmissionPolicy{
				Name:        "allowlist",
				Annotations: map[string]string{"example.com/team": "sig", "other": "not-allowed"},
				Labels:      map[string]string{"app": "foobar", "other": "not-allowed"},
			},
			Want: `
				# HELP kube_mutatingadmissionpolicy_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_mutatingadmissionpolicy_labels Kubernetes labels converted to Prometheus labels.
				# TYPE kube_mutatingadmissionpolicy_annotations gauge
				# TYPE kube_mutatingadmissionpolicy_labels gauge
				kube_mutatingadmissionpolicy_annotations{annotation_example_com_team="sig",mutatingadmissionpolicy="allowlist"} 1
				kube_mutatingadmissionpolicy_labels{label_app="foobar",mutatingadmissionpolicy="allowlist"} 1
				`,
			MetricNames: []string{"kube_mutatingadmissionpolicy_annotations", "kube_mutatingadmissionpolicy_labels"},
		},
		{
			// Without allowlists, no annotations or labels are exposed.
			Obj: &admissionregistrationv1.MutatingAdmissionPolicy{
				Name:        "no-allowlist",
				Annotations: map[string]string{"example.com/team": "sig"},
				Labels:      map[string]string{"app": "foobar"},
			},
			Want: `
				# HELP kube_mutatingadmissionpolicy_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_mutatingadmissionpolicy_labels Kubernetes labels converted to Prometheus labels.
				# TYPE kube_mutatingadmissionpolicy_annotations gauge
				# TYPE kube_mutatingadmissionpolicy_labels gauge
				`,
			MetricNames: []string{"kube_mutatingadmissionpolicy_annotations", "kube_mutatingadmissionpolicy_labels"},
		},
	}
	for i, c := range cases {
		c.Func = generator.ComposeMetricGenFuncs(mutatingAdmissionPolicyMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.Headers = generator.ExtractMetricFamilyHeaders(mutatingAdmissionPolicyMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %vth run:\n%s", i, err)
		}
	}
}
