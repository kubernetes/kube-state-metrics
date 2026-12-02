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
	"fmt"
	"math"
	"testing"
	"time"

	robfigcron "github.com/robfig/cron/v3"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
)

var (
	SuspendTrue                      = true
	SuspendFalse                     = false
	StartingDeadlineSeconds300 int64 = 300
	SuccessfulJobHistoryLimit3 int32 = 3
	FailedJobHistoryLimit1     int32 = 1

	// "1520742896" is "2018/3/11 12:34:56" in "Asia/Shanghai".
	ActiveRunningCronJob1LastScheduleTime          = time.Unix(1520742896, 0)
	SuspendedCronJob1LastScheduleTime              = time.Unix(1520742896+5.5*3600, 0) // 5.5 hours later
	ActiveCronJob1NoLastScheduledCreationTimestamp = time.Unix(1520742896+6.5*3600, 0)
	TimeZone                                       = "Asia/Shanghai"
)

func calculateNextSchedule6h(timestamp time.Time, timezone string) time.Time {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		panic(err)
	}
	// Extract the date components in the target zone, not the machine's local
	// zone, so the result is correct regardless of where the test runs.
	ts := timestamp.In(loc)
	hour := ts.Hour()
	switch {
	case hour < 6:
		return time.Date(
			ts.Year(),
			ts.Month(),
			ts.Day(),
			6,
			0,
			0, 0, loc)
	case hour < 12:
		return time.Date(
			ts.Year(),
			ts.Month(),
			ts.Day(),
			12,
			0,
			0, 0, loc)
	case hour < 18:
		return time.Date(
			ts.Year(),
			ts.Month(),
			ts.Day(),
			18,
			0,
			0, 0, loc)
	default:
		return time.Date(
			ts.Year(),
			ts.Month(),
			ts.Day()+1,
			0,
			0,
			0, 0, loc)
	}
}

func calculateNextSchedule25m(timestamp time.Time, timezone string) time.Time {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		panic(err)
	}
	ts := timestamp.In(loc)
	minute := ts.Minute()
	switch {
	case minute < 25:
		return time.Date(
			ts.Year(),
			ts.Month(),
			ts.Day(),
			ts.Hour(),
			25,
			0, 0, loc)
	default:
		return time.Date(
			ts.Year(),
			ts.Month(),
			ts.Day(),
			ts.Hour()+1,
			25,
			0, 0, loc)
	}
}
func TestCronJobStore(t *testing.T) {

	ActiveRunningCronJob1NextScheduleTime := calculateNextSchedule6h(ActiveRunningCronJob1LastScheduleTime, "Local")
	ActiveRunningCronJobWithTZ1NextScheduleTime := calculateNextSchedule6h(ActiveRunningCronJob1LastScheduleTime, TimeZone)

	ActiveCronJob1NoLastScheduledNextScheduleTime := calculateNextSchedule25m(ActiveCronJob1NoLastScheduledCreationTimestamp, "Local")

	cases := []generateMetricsTestCase{
		{
			AllowAnnotationsList: []string{
				"app.k8s.io/owner",
			},
			Obj: &batchv1.CronJob{
				Name:            "ActiveRunningCronJobWithTZ1",
				Namespace:       "ns1",
				Generation:      1,
				ResourceVersion: "11111",
				Labels: map[string]string{
					"app": "example-active-running-with-tz-1",
				},
				Annotations: map[string]string{
					"app":              "mysql-server",
					"app.k8s.io/owner": "@foo",
				},
				Status: batchv1.CronJobStatus{
					Active:             []v1.ObjectReference{{Name: "FakeJob1"}, {Name: "FakeJob2"}},
					LastScheduleTime:   &metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
					LastSuccessfulTime: nil,
				},
				Spec: batchv1.CronJobSpec{
					StartingDeadlineSeconds:    &StartingDeadlineSeconds300,
					ConcurrencyPolicy:          "Forbid",
					Suspend:                    &SuspendFalse,
					Schedule:                   "0 */6 * * *",
					SuccessfulJobsHistoryLimit: &SuccessfulJobHistoryLimit3,
					FailedJobsHistoryLimit:     &FailedJobHistoryLimit1,
					TimeZone:                   &TimeZone,
				},
			},
			Want: `
				# HELP kube_cronjob_created [STABLE] Unix creation timestamp
				# HELP kube_cronjob_info [STABLE] Info about cronjob.
				# HELP kube_cronjob_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_cronjob_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# HELP kube_cronjob_spec_failed_job_history_limit Failed job history limit tells the controller how many failed jobs should be preserved.
				# HELP kube_cronjob_spec_starting_deadline_seconds [STABLE] Deadline in seconds for starting the job if it misses scheduled time for any reason.
        		# HELP kube_cronjob_spec_successful_job_history_limit Successful job history limit tells the controller how many completed jobs should be preserved.
				# HELP kube_cronjob_spec_suspend [STABLE] Suspend flag tells the controller to suspend subsequent executions.
				# HELP kube_cronjob_status_active [STABLE] Active holds pointers to currently running jobs.
                # HELP kube_cronjob_metadata_resource_version [STABLE] Resource version representing a specific version of the cronjob.
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_created gauge
				# TYPE kube_cronjob_info gauge
				# TYPE kube_cronjob_annotations gauge
				# TYPE kube_cronjob_labels gauge
				# TYPE kube_cronjob_next_schedule_time gauge
				# TYPE kube_cronjob_spec_failed_job_history_limit gauge
				# TYPE kube_cronjob_spec_starting_deadline_seconds gauge
				# TYPE kube_cronjob_spec_successful_job_history_limit gauge
				# TYPE kube_cronjob_spec_suspend gauge
				# TYPE kube_cronjob_status_active gauge
                # TYPE kube_cronjob_metadata_resource_version gauge
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_info{concurrency_policy="Forbid",cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1",schedule="0 */6 * * *",timezone="Asia/Shanghai"} 1
				kube_cronjob_annotations{annotation_app_k8s_io_owner="@foo",cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 1
				kube_cronjob_spec_failed_job_history_limit{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 1
				kube_cronjob_spec_starting_deadline_seconds{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 300
				kube_cronjob_spec_successful_job_history_limit{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 3
				kube_cronjob_spec_suspend{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 0
				kube_cronjob_status_active{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 2
                kube_cronjob_metadata_resource_version{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 11111
				kube_cronjob_status_last_schedule_time{cronjob="ActiveRunningCronJobWithTZ1",namespace="ns1"} 1.520742896e+09
` + fmt.Sprintf("kube_cronjob_next_schedule_time{cronjob=\"ActiveRunningCronJobWithTZ1\",namespace=\"ns1\"} %ve+09\n",
				float64(ActiveRunningCronJobWithTZ1NextScheduleTime.Unix())/math.Pow10(9)),
			MetricNames: []string{
				"kube_cronjob_next_schedule_time",
				"kube_cronjob_spec_starting_deadline_seconds",
				"kube_cronjob_status_active",
				"kube_cronjob_metadata_resource_version",
				"kube_cronjob_spec_suspend",
				"kube_cronjob_info",
				"kube_cronjob_created",
				"kube_cronjob_annotations",
				"kube_cronjob_labels",
				"kube_cronjob_status_last_schedule_time",
				"kube_cronjob_spec_successful_job_history_limit",
				"kube_cronjob_spec_failed_job_history_limit",
			},
		},
		{
			AllowAnnotationsList: []string{
				"app.k8s.io/owner",
			},
			Obj: &batchv1.CronJob{
				Name:            "ActiveRunningCronJob1",
				Namespace:       "ns1",
				Generation:      1,
				ResourceVersion: "11111",
				Labels: map[string]string{
					"app": "example-active-running-1",
				},
				Annotations: map[string]string{
					"app":              "mysql-server",
					"app.k8s.io/owner": "@foo",
				},
				Status: batchv1.CronJobStatus{
					Active:             []v1.ObjectReference{{Name: "FakeJob1"}, {Name: "FakeJob2"}},
					LastScheduleTime:   &metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
					LastSuccessfulTime: nil,
				},
				Spec: batchv1.CronJobSpec{
					StartingDeadlineSeconds:    &StartingDeadlineSeconds300,
					ConcurrencyPolicy:          "Forbid",
					Suspend:                    &SuspendFalse,
					Schedule:                   "0 */6 * * *",
					SuccessfulJobsHistoryLimit: &SuccessfulJobHistoryLimit3,
					FailedJobsHistoryLimit:     &FailedJobHistoryLimit1,
				},
			},
			Want: `
				# HELP kube_cronjob_created [STABLE] Unix creation timestamp
				# HELP kube_cronjob_info [STABLE] Info about cronjob.
				# HELP kube_cronjob_annotations Kubernetes annotations converted to Prometheus labels.
				# HELP kube_cronjob_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# HELP kube_cronjob_spec_failed_job_history_limit Failed job history limit tells the controller how many failed jobs should be preserved.
				# HELP kube_cronjob_spec_starting_deadline_seconds [STABLE] Deadline in seconds for starting the job if it misses scheduled time for any reason.
        		# HELP kube_cronjob_spec_successful_job_history_limit Successful job history limit tells the controller how many completed jobs should be preserved.
				# HELP kube_cronjob_spec_suspend [STABLE] Suspend flag tells the controller to suspend subsequent executions.
				# HELP kube_cronjob_status_active [STABLE] Active holds pointers to currently running jobs.
                # HELP kube_cronjob_metadata_resource_version [STABLE] Resource version representing a specific version of the cronjob.
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_created gauge
				# TYPE kube_cronjob_info gauge
				# TYPE kube_cronjob_annotations gauge
				# TYPE kube_cronjob_labels gauge
				# TYPE kube_cronjob_next_schedule_time gauge
				# TYPE kube_cronjob_spec_failed_job_history_limit gauge
				# TYPE kube_cronjob_spec_starting_deadline_seconds gauge
				# TYPE kube_cronjob_spec_successful_job_history_limit gauge
				# TYPE kube_cronjob_spec_suspend gauge
				# TYPE kube_cronjob_status_active gauge
                # TYPE kube_cronjob_metadata_resource_version gauge
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_info{concurrency_policy="Forbid",cronjob="ActiveRunningCronJob1",namespace="ns1",schedule="0 */6 * * *",timezone="local"} 1
				kube_cronjob_annotations{annotation_app_k8s_io_owner="@foo",cronjob="ActiveRunningCronJob1",namespace="ns1"} 1
				kube_cronjob_spec_failed_job_history_limit{cronjob="ActiveRunningCronJob1",namespace="ns1"} 1
				kube_cronjob_spec_starting_deadline_seconds{cronjob="ActiveRunningCronJob1",namespace="ns1"} 300
				kube_cronjob_spec_successful_job_history_limit{cronjob="ActiveRunningCronJob1",namespace="ns1"} 3
				kube_cronjob_spec_suspend{cronjob="ActiveRunningCronJob1",namespace="ns1"} 0
				kube_cronjob_status_active{cronjob="ActiveRunningCronJob1",namespace="ns1"} 2
                kube_cronjob_metadata_resource_version{cronjob="ActiveRunningCronJob1",namespace="ns1"} 11111
				kube_cronjob_status_last_schedule_time{cronjob="ActiveRunningCronJob1",namespace="ns1"} 1.520742896e+09
` + fmt.Sprintf("kube_cronjob_next_schedule_time{cronjob=\"ActiveRunningCronJob1\",namespace=\"ns1\"} %ve+09\n",
				float64(ActiveRunningCronJob1NextScheduleTime.Unix())/math.Pow10(9)),
			MetricNames: []string{
				"kube_cronjob_next_schedule_time",
				"kube_cronjob_spec_starting_deadline_seconds",
				"kube_cronjob_status_active",
				"kube_cronjob_metadata_resource_version",
				"kube_cronjob_spec_suspend",
				"kube_cronjob_info",
				"kube_cronjob_created",
				"kube_cronjob_annotations",
				"kube_cronjob_labels",
				"kube_cronjob_status_last_schedule_time",
				"kube_cronjob_spec_successful_job_history_limit",
				"kube_cronjob_spec_failed_job_history_limit",
			},
		},
		{
			Obj: &batchv1.CronJob{
				Name:            "SuspendedCronJob1",
				Namespace:       "ns1",
				Generation:      1,
				ResourceVersion: "22222",
				Labels: map[string]string{
					"app": "example-suspended-1",
				},
				Status: batchv1.CronJobStatus{
					Active:             []v1.ObjectReference{},
					LastScheduleTime:   &metav1.Time{Time: SuspendedCronJob1LastScheduleTime},
					LastSuccessfulTime: nil,
				},
				Spec: batchv1.CronJobSpec{
					StartingDeadlineSeconds:    &StartingDeadlineSeconds300,
					ConcurrencyPolicy:          "Forbid",
					Suspend:                    &SuspendTrue,
					Schedule:                   "0 */3 * * *",
					TimeZone:                   &TimeZone,
					SuccessfulJobsHistoryLimit: &SuccessfulJobHistoryLimit3,
					FailedJobsHistoryLimit:     &FailedJobHistoryLimit1,
				},
			},
			Want: `
				# HELP kube_cronjob_created [STABLE] Unix creation timestamp
				# HELP kube_cronjob_info [STABLE] Info about cronjob.
				# HELP kube_cronjob_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# HELP kube_cronjob_spec_failed_job_history_limit Failed job history limit tells the controller how many failed jobs should be preserved.
				# HELP kube_cronjob_spec_starting_deadline_seconds [STABLE] Deadline in seconds for starting the job if it misses scheduled time for any reason.
				# HELP kube_cronjob_spec_successful_job_history_limit Successful job history limit tells the controller how many completed jobs should be preserved.
				# HELP kube_cronjob_spec_suspend [STABLE] Suspend flag tells the controller to suspend subsequent executions.
				# HELP kube_cronjob_status_active [STABLE] Active holds pointers to currently running jobs.
                # HELP kube_cronjob_metadata_resource_version [STABLE] Resource version representing a specific version of the cronjob.
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# HELP kube_cronjob_status_last_successful_time [STABLE] LastSuccessfulTime keeps information of when was the last time the job was completed successfully.
				# TYPE kube_cronjob_created gauge
				# TYPE kube_cronjob_info gauge
				# TYPE kube_cronjob_labels gauge
				# TYPE kube_cronjob_spec_failed_job_history_limit gauge
				# TYPE kube_cronjob_spec_starting_deadline_seconds gauge
				# TYPE kube_cronjob_spec_successful_job_history_limit gauge
				# TYPE kube_cronjob_spec_suspend gauge
				# TYPE kube_cronjob_status_active gauge
                # TYPE kube_cronjob_metadata_resource_version gauge
				# TYPE kube_cronjob_status_last_schedule_time gauge
				# TYPE kube_cronjob_status_last_successful_time gauge
				kube_cronjob_info{concurrency_policy="Forbid",cronjob="SuspendedCronJob1",namespace="ns1",schedule="0 */3 * * *",timezone="Asia/Shanghai"} 1
				kube_cronjob_spec_failed_job_history_limit{cronjob="SuspendedCronJob1",namespace="ns1"} 1
				kube_cronjob_spec_starting_deadline_seconds{cronjob="SuspendedCronJob1",namespace="ns1"} 300
				kube_cronjob_spec_successful_job_history_limit{cronjob="SuspendedCronJob1",namespace="ns1"} 3
				kube_cronjob_spec_suspend{cronjob="SuspendedCronJob1",namespace="ns1"} 1
				kube_cronjob_status_active{cronjob="SuspendedCronJob1",namespace="ns1"} 0
				kube_cronjob_metadata_resource_version{cronjob="SuspendedCronJob1",namespace="ns1"} 22222
				kube_cronjob_status_last_schedule_time{cronjob="SuspendedCronJob1",namespace="ns1"} 1.520762696e+09
`,
			MetricNames: []string{"kube_cronjob_status_last_successful_time", "kube_cronjob_spec_starting_deadline_seconds", "kube_cronjob_status_active", "kube_cronjob_metadata_resource_version", "kube_cronjob_spec_suspend", "kube_cronjob_info", "kube_cronjob_created", "kube_cronjob_labels", "kube_cronjob_status_last_schedule_time", "kube_cronjob_spec_successful_job_history_limit", "kube_cronjob_spec_failed_job_history_limit"},
		},
		{
			Obj: &batchv1.CronJob{
				Name:            "SuspendedCronJob1",
				Namespace:       "ns1",
				Generation:      1,
				ResourceVersion: "22222",
				Labels: map[string]string{
					"app": "example-suspended-1",
				},
				Status: batchv1.CronJobStatus{
					Active:             []v1.ObjectReference{},
					LastScheduleTime:   &metav1.Time{Time: SuspendedCronJob1LastScheduleTime},
					LastSuccessfulTime: &metav1.Time{Time: SuspendedCronJob1LastScheduleTime},
				},
				Spec: batchv1.CronJobSpec{
					StartingDeadlineSeconds:    &StartingDeadlineSeconds300,
					ConcurrencyPolicy:          "Forbid",
					Suspend:                    &SuspendTrue,
					Schedule:                   "0 */3 * * *",
					SuccessfulJobsHistoryLimit: &SuccessfulJobHistoryLimit3,
					FailedJobsHistoryLimit:     &FailedJobHistoryLimit1,
				},
			},
			Want: `
				# HELP kube_cronjob_created [STABLE] Unix creation timestamp
				# HELP kube_cronjob_info [STABLE] Info about cronjob.
				# HELP kube_cronjob_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# HELP kube_cronjob_spec_failed_job_history_limit Failed job history limit tells the controller how many failed jobs should be preserved.
				# HELP kube_cronjob_spec_starting_deadline_seconds [STABLE] Deadline in seconds for starting the job if it misses scheduled time for any reason.
				# HELP kube_cronjob_spec_successful_job_history_limit Successful job history limit tells the controller how many completed jobs should be preserved.
				# HELP kube_cronjob_spec_suspend [STABLE] Suspend flag tells the controller to suspend subsequent executions.
				# HELP kube_cronjob_status_active [STABLE] Active holds pointers to currently running jobs.
                # HELP kube_cronjob_metadata_resource_version [STABLE] Resource version representing a specific version of the cronjob.
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# HELP kube_cronjob_status_last_successful_time [STABLE] LastSuccessfulTime keeps information of when was the last time the job was completed successfully.
				# TYPE kube_cronjob_created gauge
				# TYPE kube_cronjob_info gauge
				# TYPE kube_cronjob_labels gauge
				# TYPE kube_cronjob_spec_failed_job_history_limit gauge
				# TYPE kube_cronjob_spec_starting_deadline_seconds gauge
				# TYPE kube_cronjob_spec_successful_job_history_limit gauge
				# TYPE kube_cronjob_spec_suspend gauge
				# TYPE kube_cronjob_status_active gauge
                # TYPE kube_cronjob_metadata_resource_version gauge
				# TYPE kube_cronjob_status_last_schedule_time gauge
				# TYPE kube_cronjob_status_last_successful_time gauge
				kube_cronjob_info{concurrency_policy="Forbid",cronjob="SuspendedCronJob1",namespace="ns1",schedule="0 */3 * * *",timezone="local"} 1
				kube_cronjob_spec_failed_job_history_limit{cronjob="SuspendedCronJob1",namespace="ns1"} 1
				kube_cronjob_spec_starting_deadline_seconds{cronjob="SuspendedCronJob1",namespace="ns1"} 300
				kube_cronjob_spec_successful_job_history_limit{cronjob="SuspendedCronJob1",namespace="ns1"} 3
				kube_cronjob_spec_suspend{cronjob="SuspendedCronJob1",namespace="ns1"} 1
				kube_cronjob_status_active{cronjob="SuspendedCronJob1",namespace="ns1"} 0
				kube_cronjob_metadata_resource_version{cronjob="SuspendedCronJob1",namespace="ns1"} 22222
				kube_cronjob_status_last_schedule_time{cronjob="SuspendedCronJob1",namespace="ns1"} 1.520762696e+09
				kube_cronjob_status_last_successful_time{cronjob="SuspendedCronJob1",namespace="ns1"} 1.520762696e+09
`,
			MetricNames: []string{"kube_cronjob_status_last_successful_time", "kube_cronjob_spec_starting_deadline_seconds", "kube_cronjob_status_active", "kube_cronjob_metadata_resource_version", "kube_cronjob_spec_suspend", "kube_cronjob_info", "kube_cronjob_created", "kube_cronjob_labels", "kube_cronjob_status_last_schedule_time", "kube_cronjob_spec_successful_job_history_limit", "kube_cronjob_spec_failed_job_history_limit"},
		},
		{
			Obj: &batchv1.CronJob{
				Name:              "ActiveCronJob1NoLastScheduled",
				CreationTimestamp: metav1.Time{Time: ActiveCronJob1NoLastScheduledCreationTimestamp},
				Namespace:         "ns1",
				Generation:        1,
				ResourceVersion:   "33333",
				Labels: map[string]string{
					"app": "example-active-no-last-scheduled-1",
				},
				Status: batchv1.CronJobStatus{
					Active:             []v1.ObjectReference{},
					LastScheduleTime:   nil,
					LastSuccessfulTime: nil,
				},
				Spec: batchv1.CronJobSpec{
					StartingDeadlineSeconds:    &StartingDeadlineSeconds300,
					ConcurrencyPolicy:          "Forbid",
					Suspend:                    &SuspendFalse,
					Schedule:                   "25 * * * *",
					SuccessfulJobsHistoryLimit: &SuccessfulJobHistoryLimit3,
					FailedJobsHistoryLimit:     &FailedJobHistoryLimit1,
				},
			},
			Want: `
				# HELP kube_cronjob_created [STABLE] Unix creation timestamp
				# HELP kube_cronjob_info [STABLE] Info about cronjob.
				# HELP kube_cronjob_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# HELP kube_cronjob_spec_failed_job_history_limit Failed job history limit tells the controller how many failed jobs should be preserved.
				# HELP kube_cronjob_spec_starting_deadline_seconds [STABLE] Deadline in seconds for starting the job if it misses scheduled time for any reason.
				# HELP kube_cronjob_spec_successful_job_history_limit Successful job history limit tells the controller how many completed jobs should be preserved.
				# HELP kube_cronjob_spec_suspend [STABLE] Suspend flag tells the controller to suspend subsequent executions.
				# HELP kube_cronjob_status_active [STABLE] Active holds pointers to currently running jobs.
				# HELP kube_cronjob_status_last_successful_time [STABLE] LastSuccessfulTime keeps information of when was the last time the job was completed successfully.
                # HELP kube_cronjob_metadata_resource_version [STABLE] Resource version representing a specific version of the cronjob.
				# TYPE kube_cronjob_created gauge
				# TYPE kube_cronjob_info gauge
				# TYPE kube_cronjob_labels gauge
				# TYPE kube_cronjob_next_schedule_time gauge
				# TYPE kube_cronjob_spec_failed_job_history_limit gauge
				# TYPE kube_cronjob_spec_starting_deadline_seconds gauge
				# TYPE kube_cronjob_spec_successful_job_history_limit gauge
				# TYPE kube_cronjob_spec_suspend gauge
				# TYPE kube_cronjob_status_active gauge
                		# TYPE kube_cronjob_metadata_resource_version gauge
				# TYPE kube_cronjob_status_last_successful_time gauge
				kube_cronjob_spec_starting_deadline_seconds{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 300
				kube_cronjob_status_active{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 0
				kube_cronjob_metadata_resource_version{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 33333
				kube_cronjob_spec_failed_job_history_limit{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 1
				kube_cronjob_spec_successful_job_history_limit{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 3
				kube_cronjob_spec_suspend{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 0
				kube_cronjob_info{concurrency_policy="Forbid",cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1",schedule="25 * * * *",timezone="local"} 1
				kube_cronjob_created{cronjob="ActiveCronJob1NoLastScheduled",namespace="ns1"} 1.520766296e+09
` +
				fmt.Sprintf("kube_cronjob_next_schedule_time{cronjob=\"ActiveCronJob1NoLastScheduled\",namespace=\"ns1\"} %ve+09\n",
					float64(ActiveCronJob1NoLastScheduledNextScheduleTime.Unix())/math.Pow10(9)),
			MetricNames: []string{"kube_cronjob_status_last_successful_time", "kube_cronjob_next_schedule_time", "kube_cronjob_spec_starting_deadline_seconds", "kube_cronjob_status_active", "kube_cronjob_metadata_resource_version", "kube_cronjob_spec_suspend", "kube_cronjob_info", "kube_cronjob_created", "kube_cronjob_labels", "kube_cronjob_spec_successful_job_history_limit", "kube_cronjob_spec_failed_job_history_limit"},
		},
		{
			// Verify omitted suspend falls back to the API default.
			Obj: &batchv1.CronJob{
				Name:              "ActiveCronJobNilSuspend",
				CreationTimestamp: metav1.Time{Time: ActiveCronJob1NoLastScheduledCreationTimestamp},
				Namespace:         "ns1",
				Generation:        1,
				ResourceVersion:   "44444",
				Labels: map[string]string{
					"app": "example-active-nil-suspend",
				},
				Status: batchv1.CronJobStatus{
					Active:             []v1.ObjectReference{},
					LastScheduleTime:   nil,
					LastSuccessfulTime: nil,
				},
				Spec: batchv1.CronJobSpec{
					StartingDeadlineSeconds:    &StartingDeadlineSeconds300,
					ConcurrencyPolicy:          "Forbid",
					Schedule:                   "25 * * * *",
					SuccessfulJobsHistoryLimit: &SuccessfulJobHistoryLimit3,
					FailedJobsHistoryLimit:     &FailedJobHistoryLimit1,
				},
			},
			Want: `
				# HELP kube_cronjob_created [STABLE] Unix creation timestamp
				# HELP kube_cronjob_info [STABLE] Info about cronjob.
				# HELP kube_cronjob_labels [STABLE] Kubernetes labels converted to Prometheus labels.
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# HELP kube_cronjob_spec_failed_job_history_limit Failed job history limit tells the controller how many failed jobs should be preserved.
				# HELP kube_cronjob_spec_starting_deadline_seconds [STABLE] Deadline in seconds for starting the job if it misses scheduled time for any reason.
				# HELP kube_cronjob_spec_successful_job_history_limit Successful job history limit tells the controller how many completed jobs should be preserved.
				# HELP kube_cronjob_spec_suspend [STABLE] Suspend flag tells the controller to suspend subsequent executions.
				# HELP kube_cronjob_status_active [STABLE] Active holds pointers to currently running jobs.
				# HELP kube_cronjob_status_last_successful_time [STABLE] LastSuccessfulTime keeps information of when was the last time the job was completed successfully.
                # HELP kube_cronjob_metadata_resource_version [STABLE] Resource version representing a specific version of the cronjob.
				# TYPE kube_cronjob_created gauge
				# TYPE kube_cronjob_info gauge
				# TYPE kube_cronjob_labels gauge
				# TYPE kube_cronjob_next_schedule_time gauge
				# TYPE kube_cronjob_spec_failed_job_history_limit gauge
				# TYPE kube_cronjob_spec_starting_deadline_seconds gauge
				# TYPE kube_cronjob_spec_successful_job_history_limit gauge
				# TYPE kube_cronjob_spec_suspend gauge
				# TYPE kube_cronjob_status_active gauge
                		# TYPE kube_cronjob_metadata_resource_version gauge
				# TYPE kube_cronjob_status_last_successful_time gauge
				kube_cronjob_spec_starting_deadline_seconds{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 300
				kube_cronjob_status_active{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 0
				kube_cronjob_metadata_resource_version{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 44444
				kube_cronjob_spec_failed_job_history_limit{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 1
				kube_cronjob_spec_successful_job_history_limit{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 3
				kube_cronjob_spec_suspend{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 0
				kube_cronjob_info{concurrency_policy="Forbid",cronjob="ActiveCronJobNilSuspend",namespace="ns1",schedule="25 * * * *",timezone="local"} 1
				kube_cronjob_created{cronjob="ActiveCronJobNilSuspend",namespace="ns1"} 1.520766296e+09
` +
				fmt.Sprintf("kube_cronjob_next_schedule_time{cronjob=\"ActiveCronJobNilSuspend\",namespace=\"ns1\"} %ve+09\n",
					float64(ActiveCronJob1NoLastScheduledNextScheduleTime.Unix())/math.Pow10(9)),
			MetricNames: []string{"kube_cronjob_status_last_successful_time", "kube_cronjob_next_schedule_time", "kube_cronjob_spec_starting_deadline_seconds", "kube_cronjob_status_active", "kube_cronjob_metadata_resource_version", "kube_cronjob_spec_suspend", "kube_cronjob_info", "kube_cronjob_created", "kube_cronjob_labels", "kube_cronjob_spec_successful_job_history_limit", "kube_cronjob_spec_failed_job_history_limit"},
		},
	}
	for i, c := range cases {
		c.Func = generator.ComposeMetricGenFuncs(cronJobMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.Headers = generator.ExtractMetricFamilyHeaders(cronJobMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.FamilyGens = cronJobMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList)
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %vth run:\n%s", i, err)
		}
	}
}

func TestGetNextScheduledTime(t *testing.T) {

	testCases := []struct {
		schedule         string
		lastScheduleTime metav1.Time
		createdTime      metav1.Time
		timeZone         string
		expected         time.Time
		wantErr          bool
	}{
		{
			schedule:         "0 */6 * * *",
			lastScheduleTime: metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
			createdTime:      metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
			timeZone:         "UTC",
			expected:         ActiveRunningCronJob1LastScheduleTime.Add(time.Second*4 + time.Minute*25 + time.Hour),
		},
		{
			schedule:         "0 */6 * * *",
			lastScheduleTime: metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
			createdTime:      metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
			timeZone:         TimeZone,
			expected:         ActiveRunningCronJob1LastScheduleTime.Add(time.Second*4 + time.Minute*25 + time.Hour*5),
		},
		{
			// 2100 is not a leap year, so the next Feb 29 after 2096-03-01 is outside the search window.
			schedule:         "0 0 29 2 *",
			lastScheduleTime: metav1.Time{Time: time.Date(2096, time.March, 1, 0, 0, 0, 0, time.UTC)},
			createdTime:      metav1.Time{Time: time.Date(2096, time.March, 1, 0, 0, 0, 0, time.UTC)},
			timeZone:         "UTC",
			wantErr:          true,
		},
	}

	for _, test := range testCases {
		actual, err := getNextScheduledTime(test.schedule, &test.lastScheduleTime, test.createdTime, &test.timeZone) // #nosec G601
		if (err != nil) != test.wantErr {
			t.Fatalf("%v: got error %v, wantErr %v", test.schedule, err, test.wantErr)
		}
		if !actual.Equal(test.expected) {
			t.Fatalf("%v: expected %v, actual %v", test.schedule, test.expected, actual)
		}
	}
}

// TestParseScheduleRobfigCompat verifies that schedules are parsed and
// scheduled like robfig/cron/v3, which the Kubernetes CronJob controller uses.
func TestParseScheduleRobfigCompat(t *testing.T) {
	from := time.Date(2018, 3, 11, 4, 34, 56, 0, time.UTC)
	timeZone := "UTC"

	testCases := []struct {
		schedule string
		expected time.Time
	}{
		// A step at or above the range size selects only the range start.
		{schedule: "*/120 4-22 * * *", expected: time.Date(2018, 3, 11, 5, 0, 0, 0, time.UTC)},
		// A restricted day of month and day of week match either, not both.
		{schedule: "0 1 */32,1-7 * 3", expected: time.Date(2018, 3, 14, 1, 0, 0, 0, time.UTC)},
		// A day-of-week step runs up to Saturday and does not wrap to Sunday.
		{schedule: "0 5 * * 5/2", expected: time.Date(2018, 3, 16, 5, 0, 0, 0, time.UTC)},
		// An interval below one second rounds up to one second.
		{schedule: "@every 500ms", expected: from.Add(time.Second)},
	}

	for _, tc := range testCases {
		sched, err := parseSchedule(tc.schedule, &timeZone)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", tc.schedule, err)
		}
		if actual := sched.Next(from); !actual.Equal(tc.expected) {
			t.Errorf("%q: expected %v, actual %v", tc.schedule, tc.expected, actual)
		}
	}
}

func TestCronJobStoreScheduleParsing(t *testing.T) {
	newCronJob := func(name, schedule string) *batchv1.CronJob {
		return &batchv1.CronJob{
			Name:      name,
			Namespace: "ns1",
			Status: batchv1.CronJobStatus{
				LastScheduleTime: &metav1.Time{Time: ActiveRunningCronJob1LastScheduleTime},
			},
			Spec: batchv1.CronJobSpec{
				Schedule: schedule,
			},
		}
	}

	// next schedule time for a valid "0 */6 * * *" schedule relative to LastScheduleTime.
	validNextScheduleTime := calculateNextSchedule6h(ActiveRunningCronJob1LastScheduleTime, "Local")

	// next schedule time for the same schedule evaluated in a valid named time zone.
	// This is the scenario from issue #2898: resolving "Asia/Singapore" requires the
	// IANA tz database, which internal/store/cronjob.go embeds via `_ "time/tzdata"` so that named zones
	// resolve even on minimal/distroless images that ship no tzdata.
	namedTZNextScheduleTime := calculateNextSchedule6h(ActiveRunningCronJob1LastScheduleTime, "Asia/Singapore")

	cases := []generateMetricsTestCase{
		{
			// Valid schedule: next_schedule_time is emitted, schedule_invalid is not.
			Obj: newCronJob("ValidScheduleCronJob", "0 */6 * * *"),
			Want: `
				# HELP kube_cronjob_schedule_invalid Emitted with value 1 for cronjobs whose schedule, in its configured timezone, cannot be parsed.
				# TYPE kube_cronjob_schedule_invalid gauge
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_status_last_schedule_time{cronjob="ValidScheduleCronJob",namespace="ns1"} 1.520742896e+09
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# TYPE kube_cronjob_next_schedule_time gauge
` + fmt.Sprintf("kube_cronjob_next_schedule_time{cronjob=\"ValidScheduleCronJob\",namespace=\"ns1\"} %ve+09\n",
				float64(validNextScheduleTime.Unix())/math.Pow10(9)),
			MetricNames: []string{"kube_cronjob_next_schedule_time", "kube_cronjob_schedule_invalid", "kube_cronjob_status_last_schedule_time"},
		},
		{
			// Unparseable schedule (value above the field maximum): next_schedule_time omitted, schedule_invalid emitted, no panic.
			Obj: newCronJob("UnparseableScheduleCronJob", "60 * * * *"),
			Want: `
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# TYPE kube_cronjob_next_schedule_time gauge
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_status_last_schedule_time{cronjob="UnparseableScheduleCronJob",namespace="ns1"} 1.520742896e+09
				# HELP kube_cronjob_schedule_invalid Emitted with value 1 for cronjobs whose schedule, in its configured timezone, cannot be parsed.
				# TYPE kube_cronjob_schedule_invalid gauge
				kube_cronjob_schedule_invalid{cronjob="UnparseableScheduleCronJob",namespace="ns1"} 1
`,
			MetricNames: []string{"kube_cronjob_next_schedule_time", "kube_cronjob_schedule_invalid", "kube_cronjob_status_last_schedule_time"},
		},
		{
			// Unparseable schedule (zero step): next_schedule_time omitted, schedule_invalid emitted, no panic.
			Obj: newCronJob("UnparseableScheduleCronJob", "*/0 * * * *"),
			Want: `
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# TYPE kube_cronjob_next_schedule_time gauge
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_status_last_schedule_time{cronjob="UnparseableScheduleCronJob",namespace="ns1"} 1.520742896e+09
				# HELP kube_cronjob_schedule_invalid Emitted with value 1 for cronjobs whose schedule, in its configured timezone, cannot be parsed.
				# TYPE kube_cronjob_schedule_invalid gauge
				kube_cronjob_schedule_invalid{cronjob="UnparseableScheduleCronJob",namespace="ns1"} 1
`,
			MetricNames: []string{"kube_cronjob_next_schedule_time", "kube_cronjob_schedule_invalid", "kube_cronjob_status_last_schedule_time"},
		},
		{
			// Schedule that parses but never fires (Feb 30): next_schedule_time omitted
			// rather than exported as year 1, schedule_invalid not emitted as the
			// schedule is valid.
			Obj: newCronJob("NeverFiringScheduleCronJob", "0 0 30 2 *"),
			Want: `
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# TYPE kube_cronjob_next_schedule_time gauge
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_status_last_schedule_time{cronjob="NeverFiringScheduleCronJob",namespace="ns1"} 1.520742896e+09
				# HELP kube_cronjob_schedule_invalid Emitted with value 1 for cronjobs whose schedule, in its configured timezone, cannot be parsed.
				# TYPE kube_cronjob_schedule_invalid gauge
`,
			MetricNames: []string{"kube_cronjob_next_schedule_time", "kube_cronjob_schedule_invalid", "kube_cronjob_status_last_schedule_time"},
		},
		{
			// Invalid timezone: next_schedule_time omitted, schedule_invalid emitted, no panic.
			Obj: func() *batchv1.CronJob {
				cj := newCronJob("InvalidTimeZoneCronJob", "0 */6 * * *")
				invalidTimeZone := "Invalid/Zone"
				cj.Spec.TimeZone = &invalidTimeZone
				return cj
			}(),
			Want: `
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# TYPE kube_cronjob_next_schedule_time gauge
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_status_last_schedule_time{cronjob="InvalidTimeZoneCronJob",namespace="ns1"} 1.520742896e+09
				# HELP kube_cronjob_schedule_invalid Emitted with value 1 for cronjobs whose schedule, in its configured timezone, cannot be parsed.
				# TYPE kube_cronjob_schedule_invalid gauge
				kube_cronjob_schedule_invalid{cronjob="InvalidTimeZoneCronJob",namespace="ns1"} 1
`,
			MetricNames: []string{"kube_cronjob_next_schedule_time", "kube_cronjob_schedule_invalid", "kube_cronjob_status_last_schedule_time"},
		},
		{
			// Valid named time zone (regression for issue #2898): next_schedule_time is
			// emitted, computed in that zone, and schedule_invalid is not. Before tzdata
			// was embedded into the binary, a distroless image could not resolve
			// "Asia/Singapore" and KSM wrongly flagged the schedule as invalid.
			Obj: func() *batchv1.CronJob {
				cj := newCronJob("NamedTimeZoneCronJob", "0 */6 * * *")
				namedTimeZone := "Asia/Singapore"
				cj.Spec.TimeZone = &namedTimeZone
				return cj
			}(),
			Want: `
				# HELP kube_cronjob_schedule_invalid Emitted with value 1 for cronjobs whose schedule, in its configured timezone, cannot be parsed.
				# TYPE kube_cronjob_schedule_invalid gauge
				# HELP kube_cronjob_status_last_schedule_time [STABLE] LastScheduleTime keeps information of when was the last time the job was successfully scheduled.
				# TYPE kube_cronjob_status_last_schedule_time gauge
				kube_cronjob_status_last_schedule_time{cronjob="NamedTimeZoneCronJob",namespace="ns1"} 1.520742896e+09
				# HELP kube_cronjob_next_schedule_time [STABLE] Next time the cronjob should be scheduled. The time after lastScheduleTime, or after the cron job's creation time if it's never been scheduled. Use this to determine if the job is delayed.
				# TYPE kube_cronjob_next_schedule_time gauge
` + fmt.Sprintf("kube_cronjob_next_schedule_time{cronjob=\"NamedTimeZoneCronJob\",namespace=\"ns1\"} %ve+09\n",
				float64(namedTZNextScheduleTime.Unix())/math.Pow10(9)),
			MetricNames: []string{"kube_cronjob_next_schedule_time", "kube_cronjob_schedule_invalid", "kube_cronjob_status_last_schedule_time"},
		},
	}
	for i, c := range cases {
		c.Func = generator.ComposeMetricGenFuncs(cronJobMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.Headers = generator.ExtractMetricFamilyHeaders(cronJobMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList))
		c.FamilyGens = cronJobMetricFamilies(c.AllowAnnotationsList, c.AllowLabelsList)
		if err := c.run(); err != nil {
			t.Errorf("unexpected collecting result in %vth run:\n%s", i, err)
		}
	}
}

// TestCronJobParserParity compares KSM's schedule parser with robfig/cron/v3,
// which the Kubernetes CronJob controller uses. Fixed expected times are
// covered by TestParseScheduleRobfigCompat; this test checks that both
// parsers accept or reject the same schedules and produce the same next run
// times, so a change in either library is caught.
func TestCronJobParserParity(t *testing.T) {
	defaultFrom := time.Date(2026, time.October, 17, 12, 0, 0, 0, time.UTC)
	const runsToCompare = 5

	testCases := []struct {
		name     string
		schedule string
		timeZone string
		from     time.Time
		wantErr  bool
	}{
		{
			name:     "every six hours",
			schedule: "0 */6 * * *",
		},
		{
			name:     "every fifteen minutes",
			schedule: "*/15 * * * *",
		},
		{
			name:     "weekdays at nine",
			schedule: "0 9 * * 1-5",
		},
		{
			name:     "hourly descriptor",
			schedule: "@hourly",
		},
		{
			name:     "four fields",
			schedule: "* * * *",
			wantErr:  true,
		},
		{
			name:     "zero step",
			schedule: "*/0 * * * *",
			wantErr:  true,
		},
		{
			// A step equal to the range size selects only the range start.
			name:     "minute step equal to range",
			schedule: "*/60 * * * *",
		},
		{
			// A restricted day of month and day of week match either, not both.
			name:     "day-of-month and day-of-week both restricted",
			schedule: "0 3 1 * 0",
		},
		{
			// A day-of-week step stops at Saturday instead of wrapping to Sunday.
			name:     "day-of-week step from Wednesday",
			schedule: "0 5 * * 3/2",
		},
		{
			// An interval below one second rounds up to one second.
			name:     "sub-second every descriptor",
			schedule: "@every 500ms",
		},
		{
			// 02:30 does not exist on the day clocks move forward.
			name:     "time zone across spring-forward",
			schedule: "30 2 * * *",
			timeZone: "America/New_York",
			from:     time.Date(2026, time.March, 6, 12, 0, 0, 0, time.UTC),
		},
	}

	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			var ksmTimeZone *string
			k8sSchedule := test.schedule
			if test.timeZone != "" {
				ksmTimeZone = &test.timeZone
				// The CronJob controller prefixes the schedule with TZ=.
				k8sSchedule = fmt.Sprintf("TZ=%s %s", test.timeZone, test.schedule)
			}

			ksmSched, ksmErr := parseSchedule(test.schedule, ksmTimeZone)
			k8sSched, k8sErr := robfigcron.ParseStandard(k8sSchedule)

			if (ksmErr != nil) != test.wantErr {
				t.Errorf("schedule %q: KSM parse: wantErr=%v, got %v", test.schedule, test.wantErr, ksmErr)
			}
			if (k8sErr != nil) != test.wantErr {
				t.Errorf("schedule %q: robfig/cron parse: wantErr=%v, got %v", test.schedule, test.wantErr, k8sErr)
			}
			if ksmErr != nil || k8sErr != nil {
				return
			}

			from := defaultFrom
			if !test.from.IsZero() {
				from = test.from
			}

			ksmNext, k8sNext := from, from
			for run := 1; run <= runsToCompare; run++ {
				ksmNext = ksmSched.Next(ksmNext)
				k8sNext = k8sSched.Next(k8sNext)
				if !ksmNext.Equal(k8sNext) {
					t.Fatalf("schedule %q: run %d differs: KSM %v, robfig/cron %v", test.schedule, run, ksmNext, k8sNext)
				}
			}
		})
	}
}
