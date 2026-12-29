/*
Copyright 2016 The Kubernetes Authors All rights reserved.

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
	"slices"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	"k8s.io/kube-state-metrics/v2/pkg/options"
)

func TestPodStore(t *testing.T) {
	var test = true
	runtimeclass := "foo"
	startTime := 1501569018
	metav1StartTime := metav1.Unix(int64(startTime), 0)
	restartPolicyAlways := v1.ContainerRestartPolicyAlways
	// The kubelet reports a terminated state without timestamps when it lost
	// track of a container.
	unknownTerminated := v1.ContainerState{
		Terminated: &v1.ContainerStateTerminated{Reason: "ContainerStatusUnknown", ExitCode: 137},
	}

	cases := []generateMetricsTestCase{
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						{Name: "gpu", ResourceClaimName: new("shared-gpu-claim")},
						{Name: "gpu-tmpl", ResourceClaimTemplateName: new("gpu-template")},
					},
				},
				Status: v1.PodStatus{
					ResourceClaimStatuses: []v1.PodResourceClaimStatus{
						{Name: "gpu-tmpl", ResourceClaimName: new("pod1-gpu-tmpl-abcde")},
					},
				},
			},
			Want: `
				# HELP kube_pod_resourceclaim_info Information about a DRA ResourceClaim referenced by a pod, one series per pod.spec.resourceClaims entry; claim_name is the pod-local reference and resourceclaim is the resolved ResourceClaim object name.
				# TYPE kube_pod_resourceclaim_info gauge
				kube_pod_resourceclaim_info{claim_name="gpu",namespace="ns1",pod="pod1",resourceclaim="shared-gpu-claim",resourceclaimtemplate="",uid="uid1"} 1
				kube_pod_resourceclaim_info{claim_name="gpu-tmpl",namespace="ns1",pod="pod1",resourceclaim="pod1-gpu-tmpl-abcde",resourceclaimtemplate="gpu-template",uid="uid1"} 1
			`,
			MetricNames: []string{"kube_pod_resourceclaim_info"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					ResourceClaims: []v1.PodResourceClaim{
						// Template-backed claim with no status resolution yet (pending):
						// resourceclaim stays empty but the series is still emitted.
						{Name: "pending", ResourceClaimTemplateName: new("gpu-template")},
						// Malformed entry with neither name nor template set -> skipped.
						{Name: "bad"},
					},
				},
			},
			Want: `
				# HELP kube_pod_resourceclaim_info Information about a DRA ResourceClaim referenced by a pod, one series per pod.spec.resourceClaims entry; claim_name is the pod-local reference and resourceclaim is the resolved ResourceClaim object name.
				# TYPE kube_pod_resourceclaim_info gauge
				kube_pod_resourceclaim_info{claim_name="pending",namespace="ns2",pod="pod2",resourceclaim="",resourceclaimtemplate="gpu-template",uid="uid2"} 1
			`,
			MetricNames: []string{"kube_pod_resourceclaim_info"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container1",
							Image: "k8s.gcr.io/hyperkube1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:        "container1",
							Image:       "k8s.gcr.io/hyperkube1",
							ImageID:     "docker://sha256:aaa",
							ContainerID: "docker://ab123",
						},
					},
				},
			},
			Want: `
			# HELP kube_pod_container_info [STABLE] Information about a container in a pod.
			# TYPE kube_pod_container_info gauge
			kube_pod_container_info{container="container1",container_id="docker://ab123",image="k8s.gcr.io/hyperkube1",image_spec="k8s.gcr.io/hyperkube1_spec",image_id="docker://sha256:aaa",namespace="ns1",pod="pod1",uid="uid1"} 1`,
			MetricNames: []string{"kube_pod_container_info"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container2",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container3",
							Image: "k8s.gcr.io/hyperkube3_spec",
						},
					},
					InitContainers: []v1.Container{
						{
							Name:          "initContainer",
							Image:         "k8s.gcr.io/initfoo_spec",
							RestartPolicy: &restartPolicyAlways,
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:        "container2",
							Image:       "k8s.gcr.io/hyperkube2",
							ImageID:     "docker://sha256:bbb",
							ContainerID: "docker://cd456",
						},
						{
							Name:        "container3",
							Image:       "k8s.gcr.io/hyperkube3",
							ImageID:     "docker://sha256:ccc",
							ContainerID: "docker://ef789",
						},
					},
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name:        "initContainer",
							Image:       "k8s.gcr.io/initfoo",
							ImageID:     "docker://sha256:wxyz",
							ContainerID: "docker://ef123",
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_info [STABLE] Information about a container in a pod.
				# HELP kube_pod_init_container_info [STABLE] Information about an init container in a pod.
				# TYPE kube_pod_container_info gauge
				# TYPE kube_pod_init_container_info gauge
				kube_pod_container_info{container="container2",container_id="docker://cd456",image_spec="k8s.gcr.io/hyperkube2_spec",image="k8s.gcr.io/hyperkube2",image_id="docker://sha256:bbb",namespace="ns2",pod="pod2",uid="uid2"} 1
				kube_pod_container_info{container="container3",container_id="docker://ef789",image_spec="k8s.gcr.io/hyperkube3_spec",image="k8s.gcr.io/hyperkube3",image_id="docker://sha256:ccc",namespace="ns2",pod="pod2",uid="uid2"} 1
				kube_pod_init_container_info{container="initContainer",container_id="docker://ef123",image_spec="k8s.gcr.io/initfoo_spec",image="k8s.gcr.io/initfoo",image_id="docker://sha256:wxyz",namespace="ns2",pod="pod2",uid="uid2",restart_policy="Always"} 1`,
			MetricNames: []string{"kube_pod_container_info", "kube_pod_init_container_info"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container1",
							Image: "k8s.gcr.io/hyperkube1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:  "container1",
							Ready: true,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_ready [STABLE] Describes whether the containers readiness check succeeded.
				# TYPE kube_pod_container_status_ready gauge
				kube_pod_container_status_ready{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 1`,
			MetricNames: []string{"kube_pod_container_status_ready"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container2",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container3",
							Image: "k8s.gcr.io/hyperkube3_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:  "container2",
							Ready: true,
						},
						{
							Name:  "container3",
							Ready: false,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_ready [STABLE] Describes whether the containers readiness check succeeded.
				# TYPE kube_pod_container_status_ready gauge
				kube_pod_container_status_ready{container="container2",namespace="ns2",pod="pod2",uid="uid2"} 1
				kube_pod_container_status_ready{container="container3",namespace="ns2",pod="pod2",uid="uid2"} 0
				`,
			MetricNames: []string{"kube_pod_container_status_ready"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod3",
				Namespace: "ns3",
				UID:       "uid3",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container2",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container3",
							Image: "k8s.gcr.io/hyperkube3_spec",
						},
					},
					InitContainers: []v1.Container{
						{
							Name:  "initcontainer1",
							Image: "k8s.gcr.io/initfoo_spec",
						},
						{
							Name:  "initcontainer2",
							Image: "k8s.gcr.io/initfoo_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:  "container2",
							Ready: true,
						},
						{
							Name:  "container3",
							Ready: false,
						},
					},
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name:  "initcontainer1",
							Ready: true,
						},
						{
							Name:  "initcontainer2",
							Ready: false,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_init_container_status_ready [STABLE] Describes whether the init containers readiness check succeeded.
				# TYPE kube_pod_init_container_status_ready gauge
				kube_pod_init_container_status_ready{container="initcontainer1",namespace="ns3",pod="pod3",uid="uid3"} 1
				kube_pod_init_container_status_ready{container="initcontainer2",namespace="ns3",pod="pod3",uid="uid3"} 0
				`,
			MetricNames: []string{"kube_pod_init_container_status_ready"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container1",
							Image: "k8s.gcr.io/hyperkube1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:         "container1",
							RestartCount: 0,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_restarts_total [STABLE] The number of container restarts per container.
				# TYPE kube_pod_container_status_restarts_total counter
				kube_pod_container_status_restarts_total{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 0
				`,
			MetricNames: []string{"kube_pod_container_status_restarts_total"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					InitContainers: []v1.Container{
						{
							Name:  "initcontainer1",
							Image: "k8s.gcr.io/initfoo_spec",
						},
					},
				},
				Status: v1.PodStatus{
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name:         "initcontainer1",
							RestartCount: 1,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_init_container_status_restarts_total [STABLE] The number of restarts for the init container.
				# TYPE kube_pod_init_container_status_restarts_total counter
				kube_pod_init_container_status_restarts_total{container="initcontainer1",namespace="ns2",pod="pod2",uid="uid2"} 1
				`,
			MetricNames: []string{"kube_pod_init_container_status_restarts_total"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container2",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container3",
							Image: "k8s.gcr.io/hyperkube3_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:         "container2",
							RestartCount: 0,
						},
						{
							Name:         "container3",
							RestartCount: 1,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_restarts_total [STABLE] The number of container restarts per container.
				# TYPE kube_pod_container_status_restarts_total counter
				kube_pod_container_status_restarts_total{container="container2",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_container_status_restarts_total{container="container3",namespace="ns2",pod="pod2",uid="uid2"} 1
				`,
			MetricNames: []string{"kube_pod_container_status_restarts_total"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					InitContainers: []v1.Container{
						{
							Name:  "initcontainer2",
							Image: "k8s.gcr.io/initfoo_spec",
						},
						{
							Name:  "initcontainer3",
							Image: "k8s.gcr.io/initfoo_spec",
						},
					},
				},
				Status: v1.PodStatus{
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name:         "initcontainer2",
							RestartCount: 0,
						},
						{
							Name:         "initcontainer3",
							RestartCount: 1,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_init_container_status_restarts_total [STABLE] The number of restarts for the init container.
				# TYPE kube_pod_init_container_status_restarts_total counter
				kube_pod_init_container_status_restarts_total{container="initcontainer2",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_init_container_status_restarts_total{container="initcontainer3",namespace="ns2",pod="pod2",uid="uid2"} 1
				`,
			MetricNames: []string{"kube_pod_init_container_status_restarts_total"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container1",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
					},
					InitContainers: []v1.Container{
						{
							Name:  "initcontainer1",
							Image: "k8s.gcr.io/initfoo_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container1",
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
						},
					},
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name: "initcontainer1",
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_state_started [STABLE] Start time in unix timestamp for a pod container.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# HELP kube_pod_init_container_status_running [STABLE] Describes whether the init container is currently in running state.
				# HELP kube_pod_init_container_status_terminated [STABLE] Describes whether the init container is currently in terminated state.
				# HELP kube_pod_init_container_status_terminated_reason Describes the reason the init container is currently in terminated state.
				# HELP kube_pod_init_container_status_waiting [STABLE] Describes whether the init container is currently in waiting state.
				# HELP kube_pod_init_container_status_waiting_reason Describes the reason the init container is currently in waiting state.
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_state_started gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				# TYPE kube_pod_init_container_status_running gauge
				# TYPE kube_pod_init_container_status_terminated gauge
				# TYPE kube_pod_init_container_status_terminated_reason gauge
				# TYPE kube_pod_init_container_status_waiting gauge
				# TYPE kube_pod_init_container_status_waiting_reason gauge
				kube_pod_container_state_started{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 1.501777018e+09
				kube_pod_container_status_running{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 1
				kube_pod_container_status_terminated{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 0
				kube_pod_container_status_waiting{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 0
				kube_pod_init_container_status_running{container="initcontainer1",namespace="ns1",pod="pod1",uid="uid1"} 1
				kube_pod_init_container_status_terminated{container="initcontainer1",namespace="ns1",pod="pod1",uid="uid1"} 0
				kube_pod_init_container_status_waiting{container="initcontainer1",namespace="ns1",pod="pod1",uid="uid1"} 0
			`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_state_started",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_init_container_status_running",
				"kube_pod_init_container_status_waiting",
				"kube_pod_init_container_status_waiting_reason",
				"kube_pod_init_container_status_terminated",
				"kube_pod_init_container_status_terminated_reason",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container1",
							Image: "k8s.gcr.io/hyperkube1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container1",
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
									Reason: "Completed",
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_state_started [STABLE] Start time in unix timestamp for a pod container.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_state_started gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				kube_pod_container_state_started{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 1.501777018e+09
				kube_pod_container_status_running{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 0
				kube_pod_container_status_terminated_reason{container="container1",namespace="ns1",pod="pod1",reason="Completed",uid="uid1"} 1
				kube_pod_container_status_terminated{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 1
				kube_pod_container_status_waiting{container="container1",namespace="ns1",pod="pod1",uid="uid1"} 0
			`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_state_started",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container2",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container3",
							Image: "k8s.gcr.io/hyperkube3_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container2",
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
									Reason:   "OOMKilled",
									ExitCode: 137,
								},
							},
						},
						{
							Name: "container3",
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "ContainerCreating",
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_state_started [STABLE] Start time in unix timestamp for a pod container.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_state_started gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				kube_pod_container_status_running{container="container2",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_container_status_running{container="container3",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_container_state_started{container="container2",namespace="ns2",pod="pod2",uid="uid2"} 1.501777018e+09
				kube_pod_container_status_terminated_reason{container="container2",namespace="ns2",pod="pod2",reason="OOMKilled",uid="uid2"} 1
				kube_pod_container_status_terminated{container="container2",namespace="ns2",pod="pod2",uid="uid2"} 1
				kube_pod_container_status_terminated{container="container3",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_container_status_waiting_reason{container="container3",namespace="ns2",pod="pod2",reason="ContainerCreating",uid="uid2"} 1
				kube_pod_container_status_waiting{container="container2",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_container_status_waiting{container="container3",namespace="ns2",pod="pod2",uid="uid2"} 1
`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_state_started",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod3",
				Namespace: "ns3",
				UID:       "uid3",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container4",
							Image: "k8s.gcr.io/hyperkube4_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container4",
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "CrashLoopBackOff",
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_last_terminated_exitcode Describes the exit code for the last container in terminated state.
				# HELP kube_pod_container_status_last_terminated_reason Describes the last reason the container was in terminated state.
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# TYPE kube_pod_container_status_last_terminated_exitcode gauge
				# TYPE kube_pod_container_status_last_terminated_reason gauge
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				kube_pod_container_status_running{container="container4",namespace="ns3",pod="pod3",uid="uid3"} 0
				kube_pod_container_status_terminated{container="container4",namespace="ns3",pod="pod3",uid="uid3"} 0
				kube_pod_container_status_waiting_reason{container="container4",namespace="ns3",pod="pod3",reason="CrashLoopBackOff",uid="uid3"} 1
				kube_pod_container_status_waiting{container="container4",namespace="ns3",pod="pod3",uid="uid3"} 1
`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_waiting_reason",
				"kube_pod_container_status_last_terminated_reason",
				"kube_pod_container_status_last_terminated_reason",
				"kube_pod_container_status_last_terminated_reason",
				"kube_pod_container_status_last_terminated_reason",
				"kube_pod_container_status_last_terminated_exitcode",
				"kube_pod_container_status_last_terminated_exitcode",
				"kube_pod_container_status_last_terminated_exitcode",
				"kube_pod_container_status_last_terminated_exitcode",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod6",
				Namespace: "ns6",
				UID:       "uid6",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container7",
							Image: "k8s.gcr.io/hyperkube7_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container7",
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
							LastTerminationState: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									Reason:   "OOMKilled",
									ExitCode: 137,
									FinishedAt: metav1.Time{
										Time: time.Unix(1501779547, 0),
									},
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_last_terminated_reason Describes the last reason the container was in terminated state.
				# HELP kube_pod_container_status_last_terminated_exitcode Describes the exit code for the last container in terminated state.
				# HELP kube_pod_container_status_last_terminated_timestamp Last terminated time for a pod container in unix timestamp.
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# HELP kube_pod_container_state_started [STABLE] Start time in unix timestamp for a pod container.
				# TYPE kube_pod_container_status_last_terminated_reason gauge
				# TYPE kube_pod_container_status_last_terminated_exitcode gauge
				# TYPE kube_pod_container_status_last_terminated_timestamp gauge
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				# TYPE kube_pod_container_state_started gauge
				kube_pod_container_status_running{container="container7",namespace="ns6",pod="pod6",uid="uid6"} 1
				kube_pod_container_state_started{container="container7",namespace="ns6",pod="pod6",uid="uid6"} 1.501777018e+09
				kube_pod_container_status_terminated{container="container7",namespace="ns6",pod="pod6",uid="uid6"} 0
				kube_pod_container_status_waiting{container="container7",namespace="ns6",pod="pod6",uid="uid6"} 0
				kube_pod_container_status_last_terminated_reason{container="container7",namespace="ns6",pod="pod6",reason="OOMKilled",uid="uid6"} 1
				kube_pod_container_status_last_terminated_exitcode{container="container7",namespace="ns6",pod="pod6",uid="uid6"} 137
				kube_pod_container_status_last_terminated_timestamp{container="container7",namespace="ns6",pod="pod6",uid="uid6"} 1.501779547e+09
			`,
			MetricNames: []string{
				"kube_pod_container_status_last_terminated_reason",
				"kube_pod_container_status_last_terminated_exitcode",
				"kube_pod_container_status_last_terminated_timestamp",
				"kube_pod_container_status_running",
				"kube_pod_container_state_started",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_waiting",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod7",
				Namespace: "ns7",
				UID:       "uid7",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container7",
							Image: "k8s.gcr.io/hyperkube7_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container7",
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
							LastTerminationState: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									Reason:   "DeadlineExceeded",
									ExitCode: 143,
									FinishedAt: metav1.Time{
										Time: time.Unix(1501779547, 0),
									},
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_last_terminated_exitcode Describes the exit code for the last container in terminated state.
				# HELP kube_pod_container_status_last_terminated_reason Describes the last reason the container was in terminated state.
				# HELP kube_pod_container_status_last_terminated_timestamp Last terminated time for a pod container in unix timestamp.
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_state_started [STABLE] Start time in unix timestamp for a pod container.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# TYPE kube_pod_container_status_last_terminated_exitcode gauge
				# TYPE kube_pod_container_status_last_terminated_reason gauge
				# TYPE kube_pod_container_status_last_terminated_timestamp gauge
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_state_started gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				kube_pod_container_state_started{container="container7",namespace="ns7",pod="pod7",uid="uid7"} 1.501777018e+09
				kube_pod_container_status_last_terminated_exitcode{container="container7",namespace="ns7",pod="pod7",uid="uid7"} 143
				kube_pod_container_status_last_terminated_reason{container="container7",namespace="ns7",pod="pod7",reason="DeadlineExceeded",uid="uid7"} 1
				kube_pod_container_status_last_terminated_timestamp{container="container7",namespace="ns7",pod="pod7",uid="uid7"} 1.501779547e+09
				kube_pod_container_status_running{container="container7",namespace="ns7",pod="pod7",uid="uid7"} 1
				kube_pod_container_status_terminated{container="container7",namespace="ns7",pod="pod7",uid="uid7"} 0
				kube_pod_container_status_waiting{container="container7",namespace="ns7",pod="pod7",uid="uid7"} 0
			`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_state_started",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_last_terminated_timestamp",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_last_terminated_reason",
				"kube_pod_container_status_last_terminated_exitcode",
			},
		},
		{
			// Unset timestamps must not be emitted as year 1.
			Obj: &v1.Pod{
				Name:      "pod_unknown",
				Namespace: "ns",
				UID:       "uid_unknown",
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:                 "container",
							State:                unknownTerminated,
							LastTerminationState: unknownTerminated,
						},
					},
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name:                 "init",
							State:                unknownTerminated,
							LastTerminationState: unknownTerminated,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_state_started [STABLE] Start time in unix timestamp for a pod container.
				# HELP kube_pod_container_status_last_terminated_timestamp Last terminated time for a pod container in unix timestamp.
				# HELP kube_pod_init_container_state_started Start time in unix timestamp for a pod init container.
				# HELP kube_pod_init_container_status_last_terminated_timestamp Last terminated time for a pod init container in unix timestamp.
				# TYPE kube_pod_container_state_started gauge
				# TYPE kube_pod_container_status_last_terminated_timestamp gauge
				# TYPE kube_pod_init_container_state_started gauge
				# TYPE kube_pod_init_container_status_last_terminated_timestamp gauge
			`,
			MetricNames: []string{
				"kube_pod_container_state_started",
				"kube_pod_container_status_last_terminated_timestamp",
				"kube_pod_init_container_state_started",
				"kube_pod_init_container_status_last_terminated_timestamp",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod4",
				Namespace: "ns4",
				UID:       "uid4",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container5",
							Image: "k8s.gcr.io/hyperkube5_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container5",
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "ImagePullBackOff",
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				kube_pod_container_status_running{container="container5",namespace="ns4",pod="pod4",uid="uid4"} 0
				kube_pod_container_status_terminated{container="container5",namespace="ns4",pod="pod4",uid="uid4"} 0
				kube_pod_container_status_waiting_reason{container="container5",namespace="ns4",pod="pod4",reason="ImagePullBackOff",uid="uid4"} 1
				kube_pod_container_status_waiting{container="container5",namespace="ns4",pod="pod4",uid="uid4"} 1
`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_waiting_reason",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod5",
				Namespace: "ns5",
				UID:       "uid5",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container6",
							Image: "k8s.gcr.io/hyperkube1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container6",
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "ErrImagePull",
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
				# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
				# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
				# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
				# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
				# TYPE kube_pod_container_status_running gauge
				# TYPE kube_pod_container_status_terminated gauge
				# TYPE kube_pod_container_status_terminated_reason gauge
				# TYPE kube_pod_container_status_waiting gauge
				# TYPE kube_pod_container_status_waiting_reason gauge
				kube_pod_container_status_running{container="container6",namespace="ns5",pod="pod5",uid="uid5"} 0
				kube_pod_container_status_terminated{container="container6",namespace="ns5",pod="pod5",uid="uid5"} 0
				kube_pod_container_status_waiting_reason{container="container6",namespace="ns5",pod="pod5",reason="ErrImagePull",uid="uid5"} 1
				kube_pod_container_status_waiting{container="container6",namespace="ns5",pod="pod5",uid="uid5"} 1
			`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_waiting_reason",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod7",
				Namespace: "ns7",
				UID:       "uid7",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name:  "container8",
							Image: "k8s.gcr.io/hyperkube1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name: "container8",
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "CreateContainerConfigError",
								},
							},
						},
					},
				},
			},
			Want: `
					# HELP kube_pod_container_status_running [STABLE] Describes whether the container is currently in running state.
					# HELP kube_pod_container_status_terminated [STABLE] Describes whether the container is currently in terminated state.
					# HELP kube_pod_container_status_terminated_reason Describes the reason the container is currently in terminated state.
					# HELP kube_pod_container_status_waiting [STABLE] Describes whether the container is currently in waiting state.
					# HELP kube_pod_container_status_waiting_reason [STABLE] Describes the reason the container is currently in waiting state.
					# TYPE kube_pod_container_status_running gauge
					# TYPE kube_pod_container_status_terminated gauge
					# TYPE kube_pod_container_status_terminated_reason gauge
					# TYPE kube_pod_container_status_waiting gauge
					# TYPE kube_pod_container_status_waiting_reason gauge
					kube_pod_container_status_running{container="container8",namespace="ns7",pod="pod7",uid="uid7"} 0
					kube_pod_container_status_terminated{container="container8",namespace="ns7",pod="pod7",uid="uid7"} 0
					kube_pod_container_status_waiting_reason{container="container8",namespace="ns7",pod="pod7",reason="CreateContainerConfigError",uid="uid7"} 1
					kube_pod_container_status_waiting{container="container8",namespace="ns7",pod="pod7",uid="uid7"} 1
			`,
			MetricNames: []string{
				"kube_pod_container_status_running",
				"kube_pod_container_status_terminated",
				"kube_pod_container_status_terminated_reason",
				"kube_pod_container_status_waiting",
				"kube_pod_container_status_waiting_reason",
			},
		},
		{

			Obj: &v1.Pod{
				Name:              "pod1",
				CreationTimestamp: metav1.Time{Time: time.Unix(1500000000, 0)},
				Namespace:         "ns1",
				UID:               "abc-123-xxx",
				Spec: v1.PodSpec{
					NodeName:          "node1",
					PriorityClassName: "system-node-critical",
					HostNetwork:       true,
					Containers: []v1.Container{
						{
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
					},
				},
				Status: v1.PodStatus{
					HostIP: "1.1.1.1",
					PodIP:  "1.2.3.4",
					PodIPs: []v1.PodIP{
						{
							IP: "1.2.3.4",
						},
						{
							IP: "fc00:1234:5678:90ab:cdef:cafe:f00d:d00d",
						},
						{
							IP: "::ffff:1.2.3.4",
						},
					},
					StartTime: &metav1StartTime,
				},
			},
			// TODO: Should it be '1501569018' instead?
			Want: `
				# HELP kube_pod_completion_time [STABLE] Completion time in unix timestamp for a pod.
				# HELP kube_pod_created [STABLE] Unix creation timestamp
				# HELP kube_pod_info [STABLE] Information about pod.
				# HELP kube_pod_ips Pod IP addresses
				# HELP kube_pod_owner [STABLE] Information about the Pod's owner.
				# HELP kube_pod_start_time [STABLE] Start time in unix timestamp for a pod.
				# TYPE kube_pod_completion_time gauge
				# TYPE kube_pod_created gauge
				# TYPE kube_pod_info gauge
				# TYPE kube_pod_ips gauge
				# TYPE kube_pod_owner gauge
				# TYPE kube_pod_start_time gauge
				kube_pod_created{namespace="ns1",pod="pod1",uid="abc-123-xxx"} 1.5e+09
				kube_pod_info{created_by_kind="",created_by_name="",host_ip="1.1.1.1",namespace="ns1",node="node1",pod="pod1",pod_ip="1.2.3.4",uid="abc-123-xxx",priority_class="system-node-critical",host_network="true"} 1
				kube_pod_ips{namespace="ns1",pod="pod1",uid="abc-123-xxx",ip="1.2.3.4",ip_family="4"} 1
				kube_pod_ips{namespace="ns1",pod="pod1",uid="abc-123-xxx",ip="fc00:1234:5678:90ab:cdef:cafe:f00d:d00d",ip_family="6"} 1
				kube_pod_ips{namespace="ns1",pod="pod1",uid="abc-123-xxx",ip="::ffff:1.2.3.4",ip_family="4"} 1
				kube_pod_start_time{namespace="ns1",pod="pod1",uid="abc-123-xxx"} 1.501569018e+09
				kube_pod_owner{namespace="ns1",owner_api_version="",owner_api_group="",owner_is_controller="",owner_kind="",owner_name="",pod="pod1",uid="abc-123-xxx"} 1
`,
			MetricNames: []string{"kube_pod_created", "kube_pod_info", "kube_pod_ips", "kube_pod_start_time", "kube_pod_completion_time", "kube_pod_owner"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod1",
				CreationTimestamp: metav1.Time{Time: time.Unix(1500000000, 0)},
				Namespace:         "ns1",
				UID:               "abc-123-xxx",
				DeletionTimestamp: &metav1.Time{Time: time.Unix(1800000000, 0)},
				Spec: v1.PodSpec{
					NodeName:          "node1",
					PriorityClassName: "system-node-critical",
				},
				Status: v1.PodStatus{
					HostIP:    "1.1.1.1",
					PodIP:     "1.2.3.4",
					StartTime: &metav1StartTime,
				},
			},
			Want: `
				# HELP kube_pod_deletion_timestamp Unix deletion timestamp
				# TYPE kube_pod_deletion_timestamp gauge
				kube_pod_deletion_timestamp{namespace="ns1",pod="pod1",uid="abc-123-xxx"} 1.8e+09
`,
			MetricNames: []string{"kube_pod_deletion_timestamp"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					RestartPolicy: v1.RestartPolicyAlways,
				},
			},
			Want: `
				# HELP kube_pod_restart_policy [STABLE] Describes the restart policy in use by this pod.
				# TYPE kube_pod_restart_policy gauge
				kube_pod_restart_policy{namespace="ns2",pod="pod2",type="Always",uid="uid2"} 1
				`,
			MetricNames: []string{"kube_pod_restart_policy"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					RestartPolicy: v1.RestartPolicyOnFailure,
				},
			},
			Want: `
				# HELP kube_pod_restart_policy [STABLE] Describes the restart policy in use by this pod.
				# TYPE kube_pod_restart_policy gauge
				kube_pod_restart_policy{namespace="ns2",pod="pod2",type="OnFailure",uid="uid2"} 1
				`,
			MetricNames: []string{"kube_pod_restart_policy"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "abc-456-xxx",
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "apps/v1",
						Kind:       "ReplicaSet",
						Name:       "rs-name",
						Controller: &test,
					},
				},
				Spec: v1.PodSpec{
					NodeName: "node2",
					Containers: []v1.Container{
						{
							Name:  "container2_1",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container2_2",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
						{
							Name:  "container2_3",
							Image: "k8s.gcr.io/hyperkube2_spec",
						},
					},
				},
				Status: v1.PodStatus{
					HostIP: "1.1.1.1",
					PodIP:  "2.3.4.5",
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:        "container2_1",
							Image:       "k8s.gcr.io/hyperkube2",
							ImageID:     "docker://sha256:bbb",
							ContainerID: "docker://cd456",
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									FinishedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
						},
						{
							Name:        "container2_2",
							Image:       "k8s.gcr.io/hyperkube2",
							ImageID:     "docker://sha256:bbb",
							ContainerID: "docker://cd456",
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									FinishedAt: metav1.Time{
										Time: time.Unix(1501888018, 0),
									},
								},
							},
						},
						{
							Name:        "container2_3",
							Image:       "k8s.gcr.io/hyperkube2",
							ImageID:     "docker://sha256:bbb",
							ContainerID: "docker://cd456",
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									FinishedAt: metav1.Time{
										Time: time.Unix(1501666018, 0),
									},
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_completion_time [STABLE] Completion time in unix timestamp for a pod.
				# HELP kube_pod_created [STABLE] Unix creation timestamp
				# HELP kube_pod_info [STABLE] Information about pod.
				# HELP kube_pod_owner [STABLE] Information about the Pod's owner.
				# HELP kube_pod_start_time [STABLE] Start time in unix timestamp for a pod.
				# TYPE kube_pod_completion_time gauge
				# TYPE kube_pod_created gauge
				# TYPE kube_pod_info gauge
				# TYPE kube_pod_owner gauge
				# TYPE kube_pod_start_time gauge
				kube_pod_info{created_by_kind="ReplicaSet",created_by_name="rs-name",host_ip="1.1.1.1",namespace="ns2",node="node2",pod="pod2",pod_ip="2.3.4.5",uid="abc-456-xxx",priority_class="",host_network="false"} 1
				kube_pod_completion_time{namespace="ns2",pod="pod2",uid="abc-456-xxx"} 1.501888018e+09
				kube_pod_owner{namespace="ns2",owner_api_version="v1",owner_api_group="apps",owner_is_controller="true",owner_kind="ReplicaSet",owner_name="rs-name",pod="pod2",uid="abc-456-xxx"} 1
				`,
			MetricNames: []string{"kube_pod_created", "kube_pod_info", "kube_pod_start_time", "kube_pod_completion_time", "kube_pod_owner"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
				},
			},
			Want: `
				# HELP kube_pod_status_phase [STABLE] The pods current phase.
				# TYPE kube_pod_status_phase gauge
				kube_pod_status_phase{namespace="ns1",phase="Failed",pod="pod1",uid="uid1"} 0
				kube_pod_status_phase{namespace="ns1",phase="Pending",pod="pod1",uid="uid1"} 0
				kube_pod_status_phase{namespace="ns1",phase="Running",pod="pod1",uid="uid1"} 1
				kube_pod_status_phase{namespace="ns1",phase="Succeeded",pod="pod1",uid="uid1"} 0
				kube_pod_status_phase{namespace="ns1",phase="Unknown",pod="pod1",uid="uid1"} 0
`,
			MetricNames: []string{"kube_pod_status_phase"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Status: v1.PodStatus{
					Phase: v1.PodPending,
				},
			},
			Want: `
				# HELP kube_pod_status_phase [STABLE] The pods current phase.
				# TYPE kube_pod_status_phase gauge
				kube_pod_status_phase{namespace="ns2",phase="Failed",pod="pod2",uid="uid2"} 0
				kube_pod_status_phase{namespace="ns2",phase="Pending",pod="pod2",uid="uid2"} 1
				kube_pod_status_phase{namespace="ns2",phase="Running",pod="pod2",uid="uid2"} 0
				kube_pod_status_phase{namespace="ns2",phase="Succeeded",pod="pod2",uid="uid2"} 0
				kube_pod_status_phase{namespace="ns2",phase="Unknown",pod="pod2",uid="uid2"} 0
`,
			MetricNames: []string{"kube_pod_status_phase"},
		},
		{

			Obj: &v1.Pod{
				Name:      "pod3",
				Namespace: "ns3",
				UID:       "uid3",
				Status: v1.PodStatus{
					Phase: v1.PodUnknown,
				},
			},
			Want: `
				# HELP kube_pod_status_phase [STABLE] The pods current phase.
				# TYPE kube_pod_status_phase gauge
				kube_pod_status_phase{namespace="ns3",phase="Failed",pod="pod3",uid="uid3"} 0
				kube_pod_status_phase{namespace="ns3",phase="Pending",pod="pod3",uid="uid3"} 0
				kube_pod_status_phase{namespace="ns3",phase="Running",pod="pod3",uid="uid3"} 0
				kube_pod_status_phase{namespace="ns3",phase="Succeeded",pod="pod3",uid="uid3"} 0
				kube_pod_status_phase{namespace="ns3",phase="Unknown",pod="pod3",uid="uid3"} 1
`,
			MetricNames: []string{"kube_pod_status_phase"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "NodeLost",
				},
			},
			Want: `
				# HELP kube_pod_status_phase [STABLE] The pods current phase.
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_phase gauge
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_phase{namespace="ns4",phase="Failed",pod="pod4",uid="uid4"} 0
				kube_pod_status_phase{namespace="ns4",phase="Pending",pod="pod4",uid="uid4"} 0
				kube_pod_status_phase{namespace="ns4",phase="Running",pod="pod4",uid="uid4"} 1
				kube_pod_status_phase{namespace="ns4",phase="Succeeded",pod="pod4",uid="uid4"} 0
				kube_pod_status_phase{namespace="ns4",phase="Unknown",pod="pod4",uid="uid4"} 0
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="NodeLost",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_phase", "kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodFailed,
					Reason: "OutOfcpu",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="OutOfcpu",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodFailed,
					Reason: "OutOfmemory",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="OutOfmemory",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod4",
				Namespace: "ns4",
				UID:       "uid4",
				Status: v1.PodStatus{
					Phase:  v1.PodFailed,
					Reason: "TopologyAffinityError",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="TopologyAffinityError",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					QOSClass: v1.PodQOSBestEffort,
				},
			},
			Want: `
				# HELP kube_pod_status_qos_class The pods current qosClass.
				# TYPE kube_pod_status_qos_class gauge
				kube_pod_status_qos_class{namespace="ns1",qos_class="BestEffort",pod="pod1",uid="uid1"} 1
				kube_pod_status_qos_class{namespace="ns1",qos_class="Burstable",pod="pod1",uid="uid1"} 0
				kube_pod_status_qos_class{namespace="ns1",qos_class="Guaranteed",pod="pod1",uid="uid1"} 0
`,
			MetricNames: []string{"kube_pod_status_qos_class"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "Evicted",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="Evicted",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod5",
				Namespace: "ns5",
				UID:       "uid5",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.DisruptionTarget,
							Reason: "EvictionByEvictionAPI",
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_disruption_reason The pod disruption condition reason
				# TYPE kube_pod_status_disruption_reason gauge
				kube_pod_status_disruption_reason{namespace="ns5",pod="pod5",reason="EvictionByEvictionAPI",uid="uid5"} 1
`,
			MetricNames: []string{"kube_pod_status_disruption_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod6",
				Namespace: "ns6",
				UID:       "uid6",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodReady,
							Reason: "EvictionByEvictionAPI",
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_disruption_reason The pod disruption condition reason
				# TYPE kube_pod_status_disruption_reason gauge
`,
			MetricNames: []string{"kube_pod_status_disruption_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod7disruption",
				Namespace: "ns7",
				UID:       "uid7",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.DisruptionTarget,
							Reason: "SomeFutureReason",
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_disruption_reason The pod disruption condition reason
				# TYPE kube_pod_status_disruption_reason gauge
				kube_pod_status_disruption_reason{namespace="ns7",pod="pod7disruption",reason="Other",uid="uid7"} 1
`,
			MetricNames: []string{"kube_pod_status_disruption_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "UnexpectedAdmissionError",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="UnexpectedAdmissionError",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "NodeAffinity",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="NodeAffinity",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "Shutdown",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="Shutdown",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "PreemptionByScheduler",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="PreemptionByScheduler",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "TerminationByKubelet",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="TerminationByKubelet",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:              "pod4",
				Namespace:         "ns4",
				UID:               "uid4",
				DeletionTimestamp: &metav1.Time{},
				Status: v1.PodStatus{
					Phase:  v1.PodRunning,
					Reason: "other reason",
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="Other",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod4",
				Namespace: "ns4",
				UID:       "uid4",
				Status: v1.PodStatus{
					Phase: v1.PodPending,
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodScheduled,
							Status: v1.ConditionFalse,
							Reason: "SchedulingGated",
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_reason The pod status reasons
				# TYPE kube_pod_status_reason gauge
				kube_pod_status_reason{namespace="ns4",pod="pod4",reason="SchedulingGated",uid="uid4"} 1
`,
			MetricNames: []string{"kube_pod_status_reason"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodInitialized,
							Status: v1.ConditionTrue,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_initialized_time Initialized time in unix timestamp for a pod.
				# TYPE kube_pod_status_initialized_time gauge
				kube_pod_status_initialized_time{namespace="ns1",pod="pod1",uid="uid1"} 1.501666018e+09
			`,
			MetricNames: []string{"kube_pod_status_initialized_time"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodInitialized,
							Status: v1.ConditionFalse,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_initialized_time Initialized time in unix timestamp for a pod.
				# TYPE kube_pod_status_initialized_time gauge
			`,
			MetricNames: []string{"kube_pod_status_initialized_time"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.ContainersReady,
							Status: v1.ConditionTrue,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_container_ready_time Readiness achieved time in unix timestamp for a pod containers.
				# TYPE kube_pod_status_container_ready_time gauge
				kube_pod_status_container_ready_time{namespace="ns1",pod="pod1",uid="uid1"} 1.501666018e+09
			`,
			MetricNames: []string{"kube_pod_status_container_ready_time"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.ContainersReady,
							Status: v1.ConditionFalse,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_container_ready_time Readiness achieved time in unix timestamp for a pod containers.
				# TYPE kube_pod_status_container_ready_time gauge
			`,
			MetricNames: []string{"kube_pod_status_container_ready_time"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodReady,
							Status: v1.ConditionTrue,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_ready [STABLE] Describes whether the pod is ready to serve requests.
				# HELP kube_pod_status_ready_time Readiness achieved time in unix timestamp for a pod.
				# TYPE kube_pod_status_ready gauge
				# TYPE kube_pod_status_ready_time gauge
				kube_pod_status_ready_time{namespace="ns1",pod="pod1",uid="uid1"} 1.501666018e+09
				kube_pod_status_ready{condition="false",namespace="ns1",pod="pod1",uid="uid1"} 0
				kube_pod_status_ready{condition="true",namespace="ns1",pod="pod1",uid="uid1"} 1
				kube_pod_status_ready{condition="unknown",namespace="ns1",pod="pod1",uid="uid1"} 0
			`,
			MetricNames: []string{"kube_pod_status_ready_time", "kube_pod_status_ready"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodReady,
							Status: v1.ConditionFalse,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_ready [STABLE] Describes whether the pod is ready to serve requests.
				# HELP kube_pod_status_ready_time Readiness achieved time in unix timestamp for a pod.
				# TYPE kube_pod_status_ready gauge
				# TYPE kube_pod_status_ready_time gauge
				kube_pod_status_ready{condition="false",namespace="ns2",pod="pod2",uid="uid2"} 1
				kube_pod_status_ready{condition="true",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_status_ready{condition="unknown",namespace="ns2",pod="pod2",uid="uid2"} 0
			`,
			MetricNames: []string{"kube_pod_status_ready_time", "kube_pod_status_ready"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodScheduled,
							Status: v1.ConditionTrue,
							LastTransitionTime: metav1.Time{
								Time: time.Unix(1501666018, 0),
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_scheduled [STABLE] Describes the status of the scheduling process for the pod.
				# HELP kube_pod_status_scheduled_time [STABLE] Unix timestamp when pod moved into scheduled status
				# TYPE kube_pod_status_scheduled gauge
				# TYPE kube_pod_status_scheduled_time gauge
				kube_pod_status_scheduled_time{namespace="ns1",pod="pod1",uid="uid1"} 1.501666018e+09
				kube_pod_status_scheduled{condition="false",namespace="ns1",pod="pod1",uid="uid1"} 0
				kube_pod_status_scheduled{condition="true",namespace="ns1",pod="pod1",uid="uid1"} 1
				kube_pod_status_scheduled{condition="unknown",namespace="ns1",pod="pod1",uid="uid1"} 0
			`,
			MetricNames: []string{"kube_pod_status_scheduled", "kube_pod_status_scheduled_time"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:   v1.PodScheduled,
							Status: v1.ConditionFalse,
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_scheduled [STABLE] Describes the status of the scheduling process for the pod.
				# HELP kube_pod_status_scheduled_time [STABLE] Unix timestamp when pod moved into scheduled status
				# TYPE kube_pod_status_scheduled gauge
				# TYPE kube_pod_status_scheduled_time gauge
				kube_pod_status_scheduled{condition="false",namespace="ns2",pod="pod2",uid="uid2"} 1
				kube_pod_status_scheduled{condition="true",namespace="ns2",pod="pod2",uid="uid2"} 0
				kube_pod_status_scheduled{condition="unknown",namespace="ns2",pod="pod2",uid="uid2"} 0
			`,
			MetricNames: []string{"kube_pod_status_scheduled", "kube_pod_status_scheduled_time"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Type:    v1.PodScheduled,
							Status:  v1.ConditionFalse,
							Reason:  "Unschedulable",
							Message: "0/3 nodes are available: 3 Insufficient cpu.",
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_status_unschedulable [STABLE] Describes the unschedulable status for the pod.
				# TYPE kube_pod_status_unschedulable gauge
				kube_pod_status_unschedulable{namespace="ns2",pod="pod2",uid="uid2"} 1
			`,
			MetricNames: []string{"kube_pod_status_unschedulable"},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name: "pod1_con1",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:                    resource.MustParse("200m"),
									v1.ResourceMemory:                 resource.MustParse("100M"),
									v1.ResourceEphemeralStorage:       resource.MustParse("300M"),
									v1.ResourceStorage:                resource.MustParse("400M"),
									v1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:                    resource.MustParse("200m"),
									v1.ResourceMemory:                 resource.MustParse("100M"),
									v1.ResourceEphemeralStorage:       resource.MustParse("300M"),
									v1.ResourceStorage:                resource.MustParse("400M"),
									v1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
								},
							},
						},
						{
							Name: "pod1_con2",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("300m"),
									v1.ResourceMemory: resource.MustParse("200M"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("300m"),
									v1.ResourceMemory: resource.MustParse("200M"),
								},
							},
						},
					},
					InitContainers: []v1.Container{
						{
							Name: "pod1_initcon1",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:                    resource.MustParse("200m"),
									v1.ResourceMemory:                 resource.MustParse("100M"),
									v1.ResourceEphemeralStorage:       resource.MustParse("300M"),
									v1.ResourceStorage:                resource.MustParse("400M"),
									v1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:                    resource.MustParse("200m"),
									v1.ResourceMemory:                 resource.MustParse("100M"),
									v1.ResourceEphemeralStorage:       resource.MustParse("300M"),
									v1.ResourceStorage:                resource.MustParse("400M"),
									v1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_resource_limits [STABLE] The number of requested limit resource by a container. It is recommended to use the kube_pod_resource_limits metric exposed by kube-scheduler instead, as it is more precise.
				# HELP kube_pod_container_resource_requests [STABLE] The number of requested request resource by a container. It is recommended to use the kube_pod_resource_requests metric exposed by kube-scheduler instead, as it is more precise.
				# HELP kube_pod_init_container_resource_limits The number of requested limit resource by an init container.
				# HELP kube_pod_init_container_resource_requests The number of requested request resource by an init container.
				# HELP kube_pod_init_container_status_last_terminated_reason Describes the last reason the init container was in terminated state.
				# TYPE kube_pod_container_resource_limits gauge
				# TYPE kube_pod_container_resource_requests gauge
				# TYPE kube_pod_init_container_resource_limits gauge
				# TYPE kube_pod_init_container_resource_requests gauge
				# TYPE kube_pod_init_container_status_last_terminated_reason gauge
				kube_pod_container_resource_limits{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="cpu",unit="core",uid="uid1"} 0.2
				kube_pod_container_resource_limits{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="ephemeral_storage",unit="byte",uid="uid1"} 3e+08
				kube_pod_container_resource_limits{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="memory",unit="byte",uid="uid1"} 1e+08
				kube_pod_container_resource_limits{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="nvidia_com_gpu",unit="integer",uid="uid1"} 1
				kube_pod_container_resource_limits{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="storage",unit="byte",uid="uid1"} 4e+08
				kube_pod_container_resource_limits{container="pod1_con2",namespace="ns1",node="",pod="pod1",resource="cpu",unit="core",uid="uid1"} 0.3
				kube_pod_container_resource_limits{container="pod1_con2",namespace="ns1",node="",pod="pod1",resource="memory",unit="byte",uid="uid1"} 2e+08
				kube_pod_container_resource_requests{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="cpu",unit="core",uid="uid1"} 0.2
				kube_pod_container_resource_requests{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="ephemeral_storage",unit="byte",uid="uid1"} 3e+08
				kube_pod_container_resource_requests{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="memory",unit="byte",uid="uid1"} 1e+08
				kube_pod_container_resource_requests{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="nvidia_com_gpu",unit="integer",uid="uid1"} 1
				kube_pod_container_resource_requests{container="pod1_con1",namespace="ns1",node="",pod="pod1",resource="storage",unit="byte",uid="uid1"} 4e+08
				kube_pod_container_resource_requests{container="pod1_con2",namespace="ns1",node="",pod="pod1",resource="cpu",unit="core",uid="uid1"} 0.3
				kube_pod_container_resource_requests{container="pod1_con2",namespace="ns1",node="",pod="pod1",resource="memory",unit="byte",uid="uid1"} 2e+08
				kube_pod_init_container_resource_limits{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="cpu",unit="core",uid="uid1"} 0.2
				kube_pod_init_container_resource_limits{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="ephemeral_storage",unit="byte",uid="uid1"} 3e+08
				kube_pod_init_container_resource_limits{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="memory",unit="byte",uid="uid1"} 1e+08
				kube_pod_init_container_resource_limits{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="nvidia_com_gpu",unit="integer",uid="uid1"} 1
				kube_pod_init_container_resource_limits{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="storage",unit="byte",uid="uid1"} 4e+08
				kube_pod_init_container_resource_requests{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="cpu",unit="core",uid="uid1"} 0.2
				kube_pod_init_container_resource_requests{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="ephemeral_storage",unit="byte",uid="uid1"} 3e+08
				kube_pod_init_container_resource_requests{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="memory",unit="byte",uid="uid1"} 1e+08
				kube_pod_init_container_resource_requests{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="nvidia_com_gpu",unit="integer",uid="uid1"} 1
				kube_pod_init_container_resource_requests{container="pod1_initcon1",namespace="ns1",pod="pod1",resource="storage",unit="byte",uid="uid1"} 4e+08
			`,
			MetricNames: []string{
				"kube_pod_container_resource_requests",
				"kube_pod_container_resource_limits",
				"kube_pod_init_container_resource_limits",
				"kube_pod_init_container_resource_requests",
				"kube_pod_init_container_status_last_terminated_reason",
			},
		},
		{
			// Huge pages and attachable volumes are labelled with the byte unit; a
			// name that is also an extended resource gets an integer series too.
			Obj: &v1.Pod{
				Name:      "pod3",
				Namespace: "ns3",
				UID:       "uid3",
				Spec: v1.PodSpec{
					NodeName: "node1",
					Containers: []v1.Container{
						{
							Name: "pod3_con1",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceName("hugepages-2Mi"):              resource.MustParse("4Mi"),
									v1.ResourceName("attachable-volumes-aws-ebs"): resource.MustParse("39"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceName("hugepages-2Mi"):              resource.MustParse("8Mi"),
									v1.ResourceName("attachable-volumes-aws-ebs"): resource.MustParse("40"),
									// Both a huge page and an extended resource name.
									v1.ResourceName("hugepages-vendor.example.com/foo"): resource.MustParse("4"),
								},
							},
						},
					},
					InitContainers: []v1.Container{
						{
							Name: "pod3_initcon1",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceName("hugepages-1Gi"):              resource.MustParse("1Gi"),
									v1.ResourceName("attachable-volumes-csi-foo"): resource.MustParse("2"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceName("hugepages-1Gi"):              resource.MustParse("2Gi"),
									v1.ResourceName("attachable-volumes-csi-foo"): resource.MustParse("3"),
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_resource_limits [STABLE] The number of requested limit resource by a container. It is recommended to use the kube_pod_resource_limits metric exposed by kube-scheduler instead, as it is more precise.
				# HELP kube_pod_container_resource_requests [STABLE] The number of requested request resource by a container. It is recommended to use the kube_pod_resource_requests metric exposed by kube-scheduler instead, as it is more precise.
				# HELP kube_pod_init_container_resource_limits The number of requested limit resource by an init container.
				# HELP kube_pod_init_container_resource_requests The number of requested request resource by an init container.
				# TYPE kube_pod_container_resource_limits gauge
				# TYPE kube_pod_container_resource_requests gauge
				# TYPE kube_pod_init_container_resource_limits gauge
				# TYPE kube_pod_init_container_resource_requests gauge
				kube_pod_container_resource_limits{container="pod3_con1",namespace="ns3",node="node1",pod="pod3",resource="attachable_volumes_aws_ebs",unit="byte",uid="uid3"} 40
				kube_pod_container_resource_limits{container="pod3_con1",namespace="ns3",node="node1",pod="pod3",resource="hugepages_2Mi",unit="byte",uid="uid3"} 8.388608e+06
				kube_pod_container_resource_limits{container="pod3_con1",namespace="ns3",node="node1",pod="pod3",resource="hugepages_vendor_example_com_foo",unit="byte",uid="uid3"} 4
				kube_pod_container_resource_limits{container="pod3_con1",namespace="ns3",node="node1",pod="pod3",resource="hugepages_vendor_example_com_foo",unit="integer",uid="uid3"} 4
				kube_pod_container_resource_requests{container="pod3_con1",namespace="ns3",node="node1",pod="pod3",resource="attachable_volumes_aws_ebs",unit="byte",uid="uid3"} 39
				kube_pod_container_resource_requests{container="pod3_con1",namespace="ns3",node="node1",pod="pod3",resource="hugepages_2Mi",unit="byte",uid="uid3"} 4.194304e+06
				kube_pod_init_container_resource_limits{container="pod3_initcon1",namespace="ns3",pod="pod3",resource="attachable_volumes_csi_foo",unit="byte",uid="uid3"} 3
				kube_pod_init_container_resource_limits{container="pod3_initcon1",namespace="ns3",pod="pod3",resource="hugepages_1Gi",unit="byte",uid="uid3"} 2.147483648e+09
				kube_pod_init_container_resource_requests{container="pod3_initcon1",namespace="ns3",pod="pod3",resource="attachable_volumes_csi_foo",unit="byte",uid="uid3"} 2
				kube_pod_init_container_resource_requests{container="pod3_initcon1",namespace="ns3",pod="pod3",resource="hugepages_1Gi",unit="byte",uid="uid3"} 1.073741824e+09
			`,
			MetricNames: []string{
				"kube_pod_container_resource_requests",
				"kube_pod_container_resource_limits",
				"kube_pod_init_container_resource_limits",
				"kube_pod_init_container_resource_requests",
			},
		},
		{

			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns2",
				UID:       "uid2",
				Spec: v1.PodSpec{
					Containers: []v1.Container{
						{
							Name: "pod2_con1",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("400m"),
									v1.ResourceMemory: resource.MustParse("300M"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("400m"),
									v1.ResourceMemory: resource.MustParse("300M"),
								},
							},
						},
						{
							Name: "pod2_con2",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("500m"),
									v1.ResourceMemory: resource.MustParse("400M"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("500m"),
									v1.ResourceMemory: resource.MustParse("400M"),
								},
							},
						},
						// A container without a resource specification. No metrics will be emitted for that.
						{
							Name: "pod2_con3",
						},
					},
					InitContainers: []v1.Container{
						{
							Name: "pod2_initcon1",
							Resources: v1.ResourceRequirements{
								Requests: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("400m"),
									v1.ResourceMemory: resource.MustParse("300M"),
								},
								Limits: map[v1.ResourceName]resource.Quantity{
									v1.ResourceCPU:    resource.MustParse("400m"),
									v1.ResourceMemory: resource.MustParse("300M"),
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_init_container_resource_limits The number of requested limit resource by an init container.
				# HELP kube_pod_init_container_resource_requests The number of requested request resource by an init container.
				# TYPE kube_pod_init_container_resource_limits gauge
				# TYPE kube_pod_init_container_resource_requests gauge
				kube_pod_init_container_resource_limits{container="pod2_initcon1",namespace="ns2",pod="pod2",resource="cpu",uid="uid2",unit="core"} 0.4
				kube_pod_init_container_resource_limits{container="pod2_initcon1",namespace="ns2",pod="pod2",resource="memory",uid="uid2",unit="byte"} 3e+08
				kube_pod_init_container_resource_requests{container="pod2_initcon1",namespace="ns2",pod="pod2",resource="cpu",uid="uid2",unit="core"} 0.4
				kube_pod_init_container_resource_requests{container="pod2_initcon1",namespace="ns2",pod="pod2",resource="memory",uid="uid2",unit="byte"} 3e+08
			`,
			MetricNames: []string{
				"kube_pod_init_container_resource_limits",
				"kube_pod_init_container_resource_requests",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Labels: map[string]string{
					"app": "example",
				},
				Spec: v1.PodSpec{},
			},
			Want: `
				# HELP kube_pod_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# TYPE kube_pod_labels gauge
		`,
			MetricNames: []string{
				"kube_pod_labels",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Labels: map[string]string{
					"app": "example",
				},
				Spec: v1.PodSpec{
					Volumes: []v1.Volume{
						{
							Name: "myvol",
							PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
								ClaimName: "claim1",
								ReadOnly:  false,
							},
						},
						{
							Name: "my-readonly-vol",
							PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
								ClaimName: "claim2",
								ReadOnly:  true,
							},
						},
						{
							Name:      "my-ephemeral-vol",
							Ephemeral: &v1.EphemeralVolumeSource{},
						},
						{
							Name: "not-pvc-vol",
							EmptyDir: &v1.EmptyDirVolumeSource{
								Medium: "memory",
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_spec_volumes_persistentvolumeclaims_info [STABLE] Information about persistentvolumeclaim and ephemeral volumes in a pod.
				# HELP kube_pod_spec_volumes_persistentvolumeclaims_readonly [STABLE] Describes whether a persistentvolumeclaim is mounted read only. Ephemeral volumes always report 0 since the ephemeral volume source does not support a read-only flag.
				# TYPE kube_pod_spec_volumes_persistentvolumeclaims_info gauge
				# TYPE kube_pod_spec_volumes_persistentvolumeclaims_readonly gauge
				kube_pod_spec_volumes_persistentvolumeclaims_info{ephemeral="false",namespace="ns1",persistentvolumeclaim="claim1",pod="pod1",volume="myvol",uid="uid1"} 1
				kube_pod_spec_volumes_persistentvolumeclaims_info{ephemeral="false",namespace="ns1",persistentvolumeclaim="claim2",pod="pod1",volume="my-readonly-vol",uid="uid1"} 1
				kube_pod_spec_volumes_persistentvolumeclaims_info{ephemeral="true",namespace="ns1",persistentvolumeclaim="pod1-my-ephemeral-vol",pod="pod1",volume="my-ephemeral-vol",uid="uid1"} 1
				kube_pod_spec_volumes_persistentvolumeclaims_readonly{ephemeral="false",namespace="ns1",persistentvolumeclaim="claim1",pod="pod1",volume="myvol",uid="uid1"} 0
				kube_pod_spec_volumes_persistentvolumeclaims_readonly{ephemeral="false",namespace="ns1",persistentvolumeclaim="claim2",pod="pod1",volume="my-readonly-vol",uid="uid1"} 1
				kube_pod_spec_volumes_persistentvolumeclaims_readonly{ephemeral="true",namespace="ns1",persistentvolumeclaim="pod1-my-ephemeral-vol",pod="pod1",volume="my-ephemeral-vol",uid="uid1"} 0

		`,
			MetricNames: []string{
				"kube_pod_spec_volumes_persistentvolumeclaims_info",
				"kube_pod_spec_volumes_persistentvolumeclaims_readonly",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Labels: map[string]string{
					"app": "example",
				},
				Spec: v1.PodSpec{
					RuntimeClassName: &runtimeclass,
				},
			},
			Want: `
				# HELP kube_pod_runtimeclass_name_info The runtimeclass associated with the pod.
				# TYPE kube_pod_runtimeclass_name_info gauge
				kube_pod_runtimeclass_name_info{namespace="ns1",pod="pod1",runtimeclass_name="foo",uid="uid1"} 1
			`,
			MetricNames: []string{
				"kube_pod_runtimeclass_name_info",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Labels: map[string]string{
					"app": "example",
				},
				Spec: v1.PodSpec{},
			},
			AllowLabelsList: []string{"wildcard-not-first", options.LabelWildcard},
			Want: `
				# HELP kube_pod_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# TYPE kube_pod_labels gauge
				kube_pod_labels{namespace="ns1",pod="pod1",uid="uid1"} 1
		`,
			MetricNames: []string{
				"kube_pod_labels",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Labels: map[string]string{
					"app": "example",
				},
				Spec: v1.PodSpec{},
			},
			AllowLabelsList: []string{options.LabelWildcard},
			Want: `
				# HELP kube_pod_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# TYPE kube_pod_labels gauge
				kube_pod_labels{label_app="example",namespace="ns1",pod="pod1",uid="uid1"} 1
		`,
			MetricNames: []string{
				"kube_pod_labels",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					NodeSelector: map[string]string{
						"a": "b",
					},
				},
			},
			AllowLabelsList: []string{options.LabelWildcard},
			Want: `
				# HELP kube_pod_nodeselectors Describes the Pod nodeSelectors.
				# TYPE kube_pod_nodeselectors gauge
				kube_pod_nodeselectors{nodeselector_a="b",namespace="ns1",pod="pod1",uid="uid1"} 1
		`,
			MetricNames: []string{
				"kube_pod_nodeselectors",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod2",
				Namespace: "ns1",
				UID:       "uid6",
				Spec: v1.PodSpec{
					NodeSelector: map[string]string{
						"kubernetes.io/os":                 "linux",
						"cloud.google.com/gke-accelerator": "nvidia-tesla-t4",
					},
				},
			},
			AllowLabelsList: []string{options.LabelWildcard},
			Want: `
				# HELP kube_pod_nodeselectors Describes the Pod nodeSelectors.
				# TYPE kube_pod_nodeselectors gauge
				kube_pod_nodeselectors{nodeselector_kubernetes_io_os="linux",nodeselector_cloud_google_com_gke_accelerator="nvidia-tesla-t4",namespace="ns1",pod="pod2",uid="uid6"} 1
		`,
			MetricNames: []string{
				"kube_pod_nodeselector",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Annotations: map[string]string{
					"app": "example",
				},
				Spec: v1.PodSpec{},
			},
			AllowAnnotationsList: []string{options.LabelWildcard},
			Want: `
				# HELP kube_pod_annotations Kubernetes annotations converted to Prometheus labels.
				# TYPE kube_pod_annotations gauge
				kube_pod_annotations{annotation_app="example",namespace="ns1",pod="pod1",uid="uid1"} 1
		`,
			MetricNames: []string{
				"kube_pod_annotations",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					Tolerations: []v1.Toleration{
						{
							Key:      "key1",
							Operator: v1.TolerationOpEqual,
							Value:    "value1",
							Effect:   v1.TaintEffectNoSchedule,
						},
						{
							Key:      "key2",
							Operator: v1.TolerationOpExists,
						},
						{
							Key:      "key3",
							Operator: v1.TolerationOpEqual,
							Value:    "value3",
						},
						{
							// Duplicate toleration, to ensure that doesn't result in a duplicate metric
							Key:      "key3",
							Operator: v1.TolerationOpEqual,
							Value:    "value3",
						},
						{
							// an empty toleration to ensure that an empty toleration does not result in a metric
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_tolerations Information about the pod tolerations
				# TYPE kube_pod_tolerations gauge
				kube_pod_tolerations{effect="",key="",namespace="ns1",operator="",pod="pod1",toleration_seconds="",uid="uid1",value=""} 1
				kube_pod_tolerations{effect="",key="key2",namespace="ns1",operator="Exists",pod="pod1",toleration_seconds="",uid="uid1",value=""} 1
				kube_pod_tolerations{effect="",key="key3",namespace="ns1",operator="Equal",pod="pod1",toleration_seconds="",uid="uid1",value="value3"} 1
				kube_pod_tolerations{effect="NoSchedule",key="key1",namespace="ns1",operator="Equal",pod="pod1",toleration_seconds="",uid="uid1",value="value1"} 1
			`,
			MetricNames: []string{
				"kube_pod_tolerations",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					ServiceAccountName: "service-account-name",
				},
			},
			Want: `
				# HELP kube_pod_service_account The service account for a pod.
				# TYPE kube_pod_service_account gauge
				kube_pod_service_account{namespace="ns1",pod="pod1",service_account="service-account-name",uid="uid1"} 1
			`,
			MetricNames: []string{
				"kube_pod_service_account",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod1",
				Namespace: "ns1",
				UID:       "uid1",
				Spec: v1.PodSpec{
					SchedulerName: "scheduler1",
				},
			},
			Want: `
				# HELP kube_pod_scheduler The scheduler for a pod.
				# TYPE kube_pod_scheduler gauge
				kube_pod_scheduler{namespace="ns1",pod="pod1",name="scheduler1",uid="uid1"} 1
			`,
			MetricNames: []string{
				"kube_pod_scheduler",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod8",
				Namespace: "ns8",
				UID:       "uid8",
				Spec: v1.PodSpec{
					InitContainers: []v1.Container{
						{
							Name:  "initcontainer1",
							Image: "k8s.gcr.io/init1_spec",
						},
						{
							Name:  "initcontainer2",
							Image: "k8s.gcr.io/init2_spec",
						},
					},
				},
				Status: v1.PodStatus{
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name: "initcontainer1",
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
						},
						{
							Name: "initcontainer2",
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_init_container_state_started Start time in unix timestamp for a pod init container.
				# TYPE kube_pod_init_container_state_started gauge
				kube_pod_init_container_state_started{container="initcontainer1",namespace="ns8",pod="pod8",uid="uid8"} 1.501777018e+09
				kube_pod_init_container_state_started{container="initcontainer2",namespace="ns8",pod="pod8",uid="uid8"} 1.501777018e+09
			`,
			MetricNames: []string{
				"kube_pod_init_container_state_started",
			},
		},
		{
			Obj: &v1.Pod{
				Name:      "pod9",
				Namespace: "ns9",
				UID:       "uid9",
				Spec: v1.PodSpec{
					InitContainers: []v1.Container{
						{
							Name:  "initcontainer1",
							Image: "k8s.gcr.io/init1_spec",
						},
					},
				},
				Status: v1.PodStatus{
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name: "initcontainer1",
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{
									StartedAt: metav1.Time{
										Time: time.Unix(1501777018, 0),
									},
								},
							},
							LastTerminationState: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									Reason:   "OOMKilled",
									ExitCode: 137,
									FinishedAt: metav1.Time{
										Time: time.Unix(1501779547, 0),
									},
								},
							},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_init_container_state_started Start time in unix timestamp for a pod init container.
				# HELP kube_pod_init_container_status_last_terminated_exitcode Describes the exit code for the last init container in terminated state.
				# HELP kube_pod_init_container_status_last_terminated_timestamp Last terminated time for a pod init container in unix timestamp.
				# TYPE kube_pod_init_container_state_started gauge
				# TYPE kube_pod_init_container_status_last_terminated_exitcode gauge
				# TYPE kube_pod_init_container_status_last_terminated_timestamp gauge
				kube_pod_init_container_state_started{container="initcontainer1",namespace="ns9",pod="pod9",uid="uid9"} 1.501777018e+09
				kube_pod_init_container_status_last_terminated_exitcode{container="initcontainer1",namespace="ns9",pod="pod9",uid="uid9"} 137
				kube_pod_init_container_status_last_terminated_timestamp{container="initcontainer1",namespace="ns9",pod="pod9",uid="uid9"} 1.501779547e+09
			`,
			MetricNames: []string{
				"kube_pod_init_container_state_started",
				"kube_pod_init_container_status_last_terminated_exitcode",
				"kube_pod_init_container_status_last_terminated_timestamp",
			},
		},
		{
			// Container status resource metrics (status.containerStatuses[*].resources)
			// report what the kubelet applied to running containers, separately
			// from the spec: here container1's CPU request is being resized from
			// the applied 200m to the 100m in its spec. The kubelet reports a
			// container that is not running with its allocated resources, as for
			// the completed init container and the terminated container2, which
			// get no series. The sidecar is an init container that keeps running.
			Obj: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-resize",
					Namespace: "ns1",
					UID:       "uid-resize",
				},
				Spec: v1.PodSpec{
					NodeName: "node1",
					InitContainers: []v1.Container{
						{
							Name:      "init",
							Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("10m")}},
						},
						{
							Name: "sidecar",
							Resources: v1.ResourceRequirements{
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("50m")},
								Limits:   v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")},
							},
						},
					},
					Containers: []v1.Container{
						{
							Name: "container1",
							Resources: v1.ResourceRequirements{
								Requests: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("100m"),
									v1.ResourceMemory: resource.MustParse("100Mi"),
								},
								Limits: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("400m"),
									v1.ResourceMemory: resource.MustParse("200Mi"),
								},
							},
						},
						{
							Name:      "container2",
							Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("20m")}},
						},
						{
							Name:      "container3",
							Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("30m")}},
						},
					},
				},
				Status: v1.PodStatus{
					InitContainerStatuses: []v1.ContainerStatus{
						{
							Name:      "init",
							State:     v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 0}},
							Resources: &v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("10m")}},
						},
						{
							Name:  "sidecar",
							State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
							Resources: &v1.ResourceRequirements{
								Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("50m")},
								Limits:   v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")},
							},
						},
					},
					ContainerStatuses: []v1.ContainerStatus{
						{
							Name:  "container1",
							State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
							Resources: &v1.ResourceRequirements{
								Requests: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("200m"),
									v1.ResourceMemory: resource.MustParse("100Mi"),
								},
								Limits: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("400m"),
									v1.ResourceMemory: resource.MustParse("200Mi"),
								},
							},
						},
						{
							Name:      "container2",
							State:     v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 0}},
							Resources: &v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("20m")}},
						},
						// A kubelet without in-place pod resize reports no resources.
						{
							Name:  "container3",
							State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
						},
					},
				},
			},
			Want: `
				# HELP kube_pod_container_resource_requests [STABLE] The number of requested request resource by a container. It is recommended to use the kube_pod_resource_requests metric exposed by kube-scheduler instead, as it is more precise.
				# HELP kube_pod_container_status_resource_limits The resource limits currently applied to the running container, as reported by the kubelet.
				# HELP kube_pod_container_status_resource_requests The resource requests currently applied to the running container, as reported by the kubelet.
				# HELP kube_pod_init_container_status_resource_limits The resource limits currently applied to the running init container, such as a sidecar, as reported by the kubelet.
				# HELP kube_pod_init_container_status_resource_requests The resource requests currently applied to the running init container, such as a sidecar, as reported by the kubelet.
				# TYPE kube_pod_container_resource_requests gauge
				# TYPE kube_pod_container_status_resource_limits gauge
				# TYPE kube_pod_container_status_resource_requests gauge
				# TYPE kube_pod_init_container_status_resource_limits gauge
				# TYPE kube_pod_init_container_status_resource_requests gauge
				kube_pod_container_resource_requests{container="container1",namespace="ns1",node="node1",pod="pod-resize",resource="cpu",uid="uid-resize",unit="core"} 0.1
				kube_pod_container_resource_requests{container="container1",namespace="ns1",node="node1",pod="pod-resize",resource="memory",uid="uid-resize",unit="byte"} 1.048576e+08
				kube_pod_container_resource_requests{container="container2",namespace="ns1",node="node1",pod="pod-resize",resource="cpu",uid="uid-resize",unit="core"} 0.02
				kube_pod_container_resource_requests{container="container3",namespace="ns1",node="node1",pod="pod-resize",resource="cpu",uid="uid-resize",unit="core"} 0.03
				kube_pod_container_status_resource_limits{container="container1",namespace="ns1",node="node1",pod="pod-resize",resource="cpu",uid="uid-resize",unit="core"} 0.4
				kube_pod_container_status_resource_limits{container="container1",namespace="ns1",node="node1",pod="pod-resize",resource="memory",uid="uid-resize",unit="byte"} 2.097152e+08
				kube_pod_container_status_resource_requests{container="container1",namespace="ns1",node="node1",pod="pod-resize",resource="cpu",uid="uid-resize",unit="core"} 0.2
				kube_pod_container_status_resource_requests{container="container1",namespace="ns1",node="node1",pod="pod-resize",resource="memory",uid="uid-resize",unit="byte"} 1.048576e+08
				kube_pod_init_container_status_resource_limits{container="sidecar",namespace="ns1",pod="pod-resize",resource="memory",uid="uid-resize",unit="byte"} 6.7108864e+07
				kube_pod_init_container_status_resource_requests{container="sidecar",namespace="ns1",pod="pod-resize",resource="cpu",uid="uid-resize",unit="core"} 0.05
			`,
			MetricNames: []string{
				"kube_pod_container_resource_requests",
				"kube_pod_container_status_resource_requests",
				"kube_pod_container_status_resource_limits",
				"kube_pod_init_container_status_resource_requests",
				"kube_pod_init_container_status_resource_limits",
			},
		},
	}

	for i, c := range cases {
		c.Func = generator.ComposeMetricGenFuncs(podMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.Headers = generator.ExtractMetricFamilyHeaders(podMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.FamilyGens = podMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList)
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %vth run:\n%s", i, err)
		}
	}
}

func benchmarkPod() *v1.Pod {
	return &v1.Pod{
		Name:      "pod1",
		Namespace: "ns1",
		UID:       "uid1",
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name:  "container1",
					Image: "k8s.gcr.io/hyperkube1_spec",
				},
				{
					Name:  "container2",
					Image: "k8s.gcr.io/hyperkube1_spec",
				},
				{
					Name:  "container3",
					Image: "k8s.gcr.io/hyperkube1_spec",
				},
			},
		},
		Status: v1.PodStatus{
			ContainerStatuses: []v1.ContainerStatus{
				{
					Name:         "container1",
					Image:        "k8s.gcr.io/hyperkube1",
					ImageID:      "docker://sha256:aaa",
					ContainerID:  "docker://ab123",
					Ready:        true,
					RestartCount: 0,
					State: v1.ContainerState{
						Running: &v1.ContainerStateRunning{},
					},
					LastTerminationState: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							FinishedAt: metav1.Time{
								Time: time.Unix(1501779547, 0),
							},
							Reason:   "OOMKilled",
							ExitCode: 137,
						},
					},
				},
				{
					Name:         "container2",
					Image:        "k8s.gcr.io/hyperkube1",
					ImageID:      "docker://sha256:aaa",
					ContainerID:  "docker://ab123",
					Ready:        true,
					RestartCount: 0,
					State: v1.ContainerState{
						Running: &v1.ContainerStateRunning{},
					},
					LastTerminationState: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							FinishedAt: metav1.Time{
								Time: time.Unix(1501779547, 0),
							},
							Reason:   "OOMKilled",
							ExitCode: 137,
						},
					},
				},
				{
					Name:         "container3",
					Image:        "k8s.gcr.io/hyperkube1",
					ImageID:      "docker://sha256:aaa",
					ContainerID:  "docker://ab123",
					Ready:        true,
					RestartCount: 0,
					State: v1.ContainerState{
						Running: &v1.ContainerStateRunning{},
					},
					LastTerminationState: v1.ContainerState{
						Terminated: &v1.ContainerStateTerminated{
							FinishedAt: metav1.Time{
								Time: time.Unix(1501779547, 0),
							},
							Reason:   "OOMKilled",
							ExitCode: 137,
						},
					},
				},
			},
		},
	}
}

func BenchmarkPodStore(b *testing.B) {
	b.ReportAllocs()

	f := generator.ComposeMetricGenFuncs(podMetricFamilies(nil, nil))
	pod := benchmarkPod()

	expectedFamilies := 64
	for n := 0; n < b.N; n++ {
		families := f(pod)
		if len(families) != expectedFamilies {
			b.Fatalf("expected %d but got %v", expectedFamilies, len(families))
		}
	}
}

// BenchmarkPodStoreResources generates the families of a pod whose containers
// set resources and whose kubelet reports them in the container status.
func BenchmarkPodStoreResources(b *testing.B) {
	b.ReportAllocs()

	f := generator.ComposeMetricGenFuncs(podMetricFamilies(nil, nil))
	pod := benchmarkPod()
	resources := v1.ResourceRequirements{
		Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("100m"), v1.ResourceMemory: resource.MustParse("100Mi")},
		Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse("200m"), v1.ResourceMemory: resource.MustParse("200Mi")},
	}
	for i := range pod.Spec.Containers {
		pod.Spec.Containers[i].Resources = resources
		pod.Status.ContainerStatuses[i].Resources = &resources
	}

	for b.Loop() {
		f(pod)
	}
}

// BenchmarkPodStoreRender generates and renders the families of a pod, as the
// store does on every event.
func BenchmarkPodStoreRender(b *testing.B) {
	b.ReportAllocs()

	f := generator.ComposeMetricGenFuncs(podMetricFamilies(nil, nil))
	pod := benchmarkPod()

	var buf []byte
	for b.Loop() {
		buf = buf[:0]
		for _, family := range f(pod) {
			buf = family.(interface{ AppendBytes([]byte) []byte }).AppendBytes(buf)
		}
	}
}

func TestHasPodStatusReason(t *testing.T) {
	reason := "TestReason"

	tests := []struct {
		name string
		pod  *v1.Pod
		want bool
	}{
		{
			name: "matches Status.Reason",
			pod: &v1.Pod{
				Status: v1.PodStatus{
					Reason: "TestReason",
				},
			},
			want: true,
		},
		{
			name: "matches condition Reason",
			pod: &v1.Pod{
				Status: v1.PodStatus{
					Conditions: []v1.PodCondition{
						{
							Reason: "TestReason",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "matches container terminated Reason",
			pod: &v1.Pod{
				Status: v1.PodStatus{
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									Reason: "TestReason",
								},
							},
						},
					},
				},
			},
			want: true,
		},
		{
			name: "no match returns false",
			pod: &v1.Pod{
				Status: v1.PodStatus{
					Reason: "OtherReason",
					Conditions: []v1.PodCondition{
						{
							Reason: "NotTestReason",
						},
					},
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									Reason: "AnotherReason",
								},
							},
						},
					},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasPodStatusReason(tt.pod, reason)
			if got != tt.want {
				t.Errorf("hasPodStatusReason() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPodStatusReasonFamilyGeneratorOtherFallback(t *testing.T) {
	cases := []struct {
		name        string
		statusField string
		condition   string
		container   string
		wantReasons []string
	}{
		{
			name:        "empty Status.Reason emits nothing",
			statusField: "",
			wantReasons: nil,
		},
		{
			name:        "known Status.Reason is unaffected",
			statusField: "Evicted",
			wantReasons: []string{"Evicted"},
		},
		{
			name:        "unrecognized Status.Reason falls back to Other",
			statusField: "SomeFutureReason",
			wantReasons: []string{"Other"},
		},
		{
			name:      "unrecognized condition reason does not trigger Other",
			condition: "SomeFutureConditionReason",
		},
		{
			name:      "unrecognized container terminated reason does not trigger Other",
			container: "OOMKilled",
		},
	}

	g := createPodStatusReasonFamilyGenerator()

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &v1.Pod{Status: v1.PodStatus{Reason: c.statusField}}
			if c.condition != "" {
				p.Status.Conditions = []v1.PodCondition{{Reason: c.condition}}
			}
			if c.container != "" {
				p.Status.ContainerStatuses = []v1.ContainerStatus{
					{State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{Reason: c.container}}},
				}
			}

			family := g.Generate(p)

			got := []string{}
			for _, m := range family.Metrics {
				for i, k := range m.LabelKeys {
					if k == "reason" {
						got = append(got, m.LabelValues[i])
					}
				}
			}
			slices.Sort(got)
			want := append([]string{}, c.wantReasons...)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("got reasons %v, want %v", got, want)
			}
		})
	}
}

func TestKubePodTolerations_DeduplicatesDuplicateEntries_WithTolerationSeconds(t *testing.T) {
	seconds1 := int64(3600)
	seconds2 := int64(3600)
	seconds3 := int64(1800)
	secondsKey2 := int64(0)

	pod := &v1.Pod{
		Name:      "dup-tolerations-pod-ts",
		Namespace: "default",
		UID:       "testuid-ts",
		Spec: v1.PodSpec{
			Tolerations: []v1.Toleration{
				{
					Key:               "key1",
					Operator:          v1.TolerationOpEqual,
					Value:             "value1",
					Effect:            v1.TaintEffectNoSchedule,
					TolerationSeconds: &seconds1,
				},
				{
					Key:               "key1",
					Operator:          v1.TolerationOpEqual,
					Value:             "value1",
					Effect:            v1.TaintEffectNoSchedule,
					TolerationSeconds: &seconds2, // same value as first, different pointer
				},
				{
					Key:               "key1",
					Operator:          v1.TolerationOpEqual,
					Value:             "value1",
					Effect:            v1.TaintEffectNoSchedule,
					TolerationSeconds: &seconds3, // different value
				},
				{
					Key:               "key2",
					Operator:          v1.TolerationOpExists,
					TolerationSeconds: &secondsKey2, // "0"
				},
				{
					Key:               "key2",
					Operator:          v1.TolerationOpExists,
					TolerationSeconds: &secondsKey2, // duplicate of above by identity
				},
				{
					Key:      "key2",
					Operator: v1.TolerationOpExists,
					// TolerationSeconds nil -> distinct from "0"
				},
			},
		},
	}

	gen := createPodTolerationsFamilyGenerator()
	fam := gen.Generate(pod)
	if fam == nil {
		t.Fatalf("expected non-nil metric family")
	}

	type metricKey struct {
		key, operator, value, effect, tolerationSeconds string
	}
	metricsSeen := make(map[metricKey]struct{})

	for _, m := range fam.Metrics {
		lbls := map[string]string{}
		for i, k := range m.LabelKeys {
			lbls[k] = m.LabelValues[i]
		}
		km := metricKey{
			key:               lbls["key"],
			operator:          lbls["operator"],
			value:             lbls["value"],
			effect:            lbls["effect"],
			tolerationSeconds: lbls["toleration_seconds"],
		}
		if _, exists := metricsSeen[km]; exists {
			t.Errorf("duplicate toleration metric found: %+v", km)
		}
		metricsSeen[km] = struct{}{}
	}

	wantMetricCount := 4 // key1@3600, key1@1800, key2@0, key2@nil
	if got := len(metricsSeen); got != wantMetricCount {
		t.Errorf("expected %d unique toleration metrics, got %d", wantMetricCount, got)
	}
}

func TestPodStatusDisruptionReasonFamilyGenerator(t *testing.T) {
	cases := []struct {
		name       string
		conditions []v1.PodCondition
		wantReason string
	}{
		{
			name:       "no conditions",
			conditions: nil,
		},
		{
			name: "known disruption target reason: PreemptionByScheduler",
			conditions: []v1.PodCondition{
				{Type: v1.DisruptionTarget, Reason: "PreemptionByScheduler"},
			},
			wantReason: "PreemptionByScheduler",
		},
		{
			name: "known disruption target reason: DeletionByTaintManager",
			conditions: []v1.PodCondition{
				{Type: v1.DisruptionTarget, Reason: "DeletionByTaintManager"},
			},
			wantReason: "DeletionByTaintManager",
		},
		{
			name: "known disruption target reason: EvictionByEvictionAPI",
			conditions: []v1.PodCondition{
				{Type: v1.DisruptionTarget, Reason: "EvictionByEvictionAPI"},
			},
			wantReason: "EvictionByEvictionAPI",
		},
		{
			name: "known disruption target reason: DeletionByPodGC",
			conditions: []v1.PodCondition{
				{Type: v1.DisruptionTarget, Reason: "DeletionByPodGC"},
			},
			wantReason: "DeletionByPodGC",
		},
		{
			name: "known disruption target reason: TerminationByKubelet",
			conditions: []v1.PodCondition{
				{Type: v1.DisruptionTarget, Reason: "TerminationByKubelet"},
			},
			wantReason: "TerminationByKubelet",
		},
		{
			name: "unknown disruption target reason falls back to Other",
			conditions: []v1.PodCondition{
				{Type: v1.DisruptionTarget, Reason: "SomeFutureReason"},
			},
			wantReason: "Other",
		},
		{
			name: "matching reason on a different condition type",
			conditions: []v1.PodCondition{
				{Type: v1.PodReady, Reason: "EvictionByEvictionAPI"},
			},
		},
	}

	g := createPodStatusDisruptionReasonFamilyGenerator()

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &v1.Pod{Status: v1.PodStatus{Conditions: c.conditions}}
			family := g.Generate(p)

			if c.wantReason == "" {
				if len(family.Metrics) != 0 {
					t.Errorf("expected no metrics, got %d", len(family.Metrics))
				}
				return
			}

			if len(family.Metrics) != 1 {
				t.Fatalf("expected 1 metric, got %d", len(family.Metrics))
			}
			m := family.Metrics[0]
			lbls := map[string]string{}
			for i, k := range m.LabelKeys {
				lbls[k] = m.LabelValues[i]
			}
			if m.Value != 1 || lbls["reason"] != c.wantReason {
				t.Errorf("got reason=%s value=%v, want reason=%s value=1", lbls["reason"], m.Value, c.wantReason)
			}
		})
	}
}
