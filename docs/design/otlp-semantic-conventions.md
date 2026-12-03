# OTLP export following the OpenTelemetry semantic conventions

> [!NOTE]
> Status: implemented as `--otlp-mode=semconv`. Targets OpenTelemetry semantic conventions
> [v1.45.0](https://github.com/open-telemetry/semantic-conventions/tree/v1.45.0/model/k8s).
> Every cluster-state metric there is still at stability "development".

## Goal

`--otlp-mode=semconv` exports the same store the `/metrics` endpoint and
`--otlp-mode=prometheus` (the default) read, shaped the way the OpenTelemetry
semantic conventions for Kubernetes describe:

* one OTLP resource per Kubernetes object, identified by resource attributes;
* metric names, instruments and units from the conventions where they define
  one;
* object labels and annotations as resource attributes;
* every other family passed through under its Prometheus name, on the object's
  resource, so the mode loses no data.

Only one mode runs at a time. Like the Prometheus mode, it reads the rendered
families and keeps no extra state, so it costs no memory beyond one request.

## Resources

The export walks the store object by object; every object becomes a resource.
Attributes:

| Object | Resource attributes |
|---|---|
| any namespaced object | `k8s.namespace.name` |
| Pod | `k8s.pod.name`, `k8s.pod.uid`, `k8s.node.name` (from `kube_pod_info`), the owner's `k8s.<kind>.name` (from `kube_pod_owner`, for ReplicaSet, StatefulSet, DaemonSet, Job, ReplicationController) |
| Container | the pod's attributes plus `k8s.container.name` (init containers alike; names are unique within a pod) |
| Node | `k8s.node.name`, `k8s.node.uid` |
| Namespace | `k8s.namespace.name` |
| Deployment, ReplicaSet, ReplicationController, StatefulSet, DaemonSet, Job, CronJob, HPA, ResourceQuota, PersistentVolumeClaim, PersistentVolume, Service | `k8s.<kind>.name`, `k8s.<kind>.uid` |

Resource attributes are taken from the labels of the object's rendered lines
(`namespace`, `pod`, `uid`, `container`, `node`, …), which every family carries,
and are removed from the data points' attributes. Container-level lines (those
with a `container` label) go to a resource for that container.

The `service.*` attributes of the Prometheus mode stay on every resource, so
each shard remains identifiable, and so do `k8s.cluster.name` and
`k8s.cluster.uid` from `OTEL_RESOURCE_ATTRIBUTES`. Its other `k8s.*`
attributes, which describe the pod kube-state-metrics runs in, are left off:
each resource describes its object.

Kinds the conventions do not cover, and custom resources, are exported as in
the Prometheus mode, on the kube-state-metrics resource.

### Labels and annotations

`kube_<kind>_labels` and `kube_<kind>_annotations` become
`k8s.<kind>.label.<key>` and `k8s.<kind>.annotation.<key>` resource attributes,
for the kinds the conventions define them for (pod, node, namespace,
deployment, replicaset, statefulset, daemonset, job, cronjob, PV, PVC,
service). They are only present for labels and annotations the existing
`--metric-labels-allowlist` and `--metric-annotations-allowlist` select. See
[decision 1](#decisions) on the key names.

### Info families

`kube_<kind>_info` families become resource attributes where the conventions
name one (`kube_pod_info{node}` → `k8s.node.name`, `kube_pod_info{pod_ip}` →
`k8s.pod.ip`), and are removed from its data point; their other labels pass through as a `kube_<kind>_info` data
point on the resource.

## Metric mapping

UDC = UpDownCounter (a non-monotonic cumulative sum). "{state} per value" means
one data point per enumerated value, 1 for the current one and 0 for the rest.

### Pod and container

| kube-state-metrics family | OTel metric | Instrument, unit | Attributes / conversion |
|---|---|---|---|
| `kube_pod_status_phase{phase}` | `k8s.pod.status.phase` | UDC, `{pod}` | `k8s.pod.status.phase` = phase |
| `kube_pod_status_reason{reason}` | `k8s.pod.status.reason` | UDC, `{pod}` | `k8s.pod.status.reason` = reason |
| `kube_pod_container_status_{running,waiting,terminated}` (and `kube_pod_init_container_…`) | `k8s.container.status.state` | UDC, `{container}` | `k8s.container.status.state` = `running` / `waiting` / `terminated`, from which family is 1 |
| `kube_pod_container_status_waiting_reason{reason}`, `kube_pod_container_status_terminated_reason{reason}` (and init) | `k8s.container.status.reason` | UDC, `{container}` | `k8s.container.status.reason` = reason; see [decision 2](#decisions) |
| `kube_pod_container_status_ready` (and init) | `k8s.container.ready` | UDC, `{container}` | value as is |
| `kube_pod_container_status_restarts_total` (and init) | `k8s.container.restart.count` | UDC, `{restart}` | value as is |
| `kube_pod_container_resource_requests{resource="cpu"}` (and init) | `k8s.container.cpu.request.desired` | UDC, `{cpu}` | cores |
| `kube_pod_container_resource_limits{resource="cpu"}` (and init) | `k8s.container.cpu.limit.desired` | UDC, `{cpu}` | cores |
| `…_resource_requests{resource="memory"}` / `…_limits{resource="memory"}` | `k8s.container.memory.request.desired` / `.limit.desired` | UDC, `By` | bytes |
| `…_resource_requests{resource="ephemeral_storage"}` / `…_limits` | `k8s.container.ephemeral_storage.request` / `.limit` | UDC, `By` | bytes |
| `…_resource_requests{resource="storage"}` / `…_limits` | `k8s.container.storage.request` / `.limit` | UDC, `By` | bytes |
| `…_resource_requests` / `…_limits` for other resources (hugepages, extended resources such as `nvidia.com/gpu`) | passed through | | |

The conventions' `.desired` metrics are the container spec, which is what
kube-state-metrics reports. Their `.current` metrics (the resources the
container status reports after an in-place resize) and the pod-level
`k8s.pod.{cpu,memory}.{request,limit}.*` metrics (the pod-level `resources`
field) have no kube-state-metrics family and are not exported.

### Node

| kube-state-metrics family | OTel metric | Instrument, unit | Attributes / conversion |
|---|---|---|---|
| `kube_node_status_allocatable{resource="cpu"}` | `k8s.node.cpu.allocatable` | UDC, `{cpu}` | |
| `kube_node_status_allocatable{resource="memory"}` | `k8s.node.memory.allocatable` | UDC, `By` | |
| `kube_node_status_allocatable{resource="ephemeral_storage"}` | `k8s.node.ephemeral_storage.allocatable` | UDC, `By` | |
| `kube_node_status_allocatable{resource="pods"}` | `k8s.node.pod.allocatable` | UDC, `{pod}` | |
| `kube_node_status_allocatable` for other resources, `kube_node_status_capacity` | passed through | | |
| `kube_node_status_condition{condition,status}` | `k8s.node.condition.status` | UDC, `{node}` | `k8s.node.condition.type` = condition, `k8s.node.condition.status` = status |

### Namespace

| kube-state-metrics family | OTel metric | Instrument, unit | Attributes / conversion |
|---|---|---|---|
| `kube_namespace_status_phase{phase}` | `k8s.namespace.phase` | UDC, `{namespace}` | `k8s.namespace.phase` = phase, lower-cased (`active`, `terminating`) |

### Workloads

| kube-state-metrics family | OTel metric | Instrument, unit |
|---|---|---|
| `kube_deployment_spec_replicas` | `k8s.deployment.pod.desired` | UDC, `{pod}` |
| `kube_deployment_status_replicas_available` | `k8s.deployment.pod.available` | UDC, `{pod}` |
| `kube_replicaset_spec_replicas` | `k8s.replicaset.pod.desired` | UDC, `{pod}` |
| `kube_replicationcontroller_spec_replicas` | `k8s.replicationcontroller.pod.desired` | UDC, `{pod}` |
| `kube_replicationcontroller_status_available_replicas` | `k8s.replicationcontroller.pod.available` | UDC, `{pod}` |
| `kube_statefulset_replicas` | `k8s.statefulset.pod.desired` | UDC, `{pod}` |
| `kube_statefulset_status_replicas_ready` | `k8s.statefulset.pod.ready` | UDC, `{pod}` |
| `kube_statefulset_status_replicas_current` | `k8s.statefulset.pod.current` | UDC, `{pod}` |
| `kube_statefulset_status_replicas_updated` | `k8s.statefulset.pod.updated` | UDC, `{pod}` |
| `kube_statefulset_status_replicas_available` | `k8s.statefulset.pod.available` | UDC, `{pod}` |
| `kube_daemonset_status_current_number_scheduled` | `k8s.daemonset.node.current_scheduled` | UDC, `{node}` |
| `kube_daemonset_status_desired_number_scheduled` | `k8s.daemonset.node.desired_scheduled` | UDC, `{node}` |
| `kube_daemonset_status_number_misscheduled` | `k8s.daemonset.node.misscheduled` | UDC, `{node}` |
| `kube_daemonset_status_number_ready` | `k8s.daemonset.node.ready` | UDC, `{node}` |
| `kube_job_status_active` | `k8s.job.pod.active` | UDC, `{pod}` |
| `kube_job_status_failed` without a `reason` | `k8s.job.pod.failed` | UDC, `{pod}` |
| `kube_job_status_succeeded` | `k8s.job.pod.successful` | UDC, `{pod}` |
| `kube_job_spec_completions` | `k8s.job.pod.desired_successful` | UDC, `{pod}` |
| `kube_job_spec_parallelism` | `k8s.job.pod.max_parallel` | UDC, `{pod}` |
| `kube_cronjob_status_active` | `k8s.cronjob.job.active` | UDC, `{job}` |

### HorizontalPodAutoscaler

| kube-state-metrics family | OTel metric | Instrument, unit | Attributes / conversion |
|---|---|---|---|
| `kube_horizontalpodautoscaler_status_desired_replicas` | `k8s.hpa.pod.desired` | UDC, `{pod}` | |
| `kube_horizontalpodautoscaler_status_current_replicas` | `k8s.hpa.pod.current` | UDC, `{pod}` | |
| `kube_horizontalpodautoscaler_spec_max_replicas` | `k8s.hpa.pod.max` | UDC, `{pod}` | |
| `kube_horizontalpodautoscaler_spec_min_replicas` | `k8s.hpa.pod.min` | UDC, `{pod}` | |
| `kube_horizontalpodautoscaler_spec_target_metric{metric_name="cpu", metric_target_type="utilization"}` | `k8s.hpa.metric.target.cpu.average_utilization` | Gauge, `1` | percent, as the conventions define it; `k8s.hpa.metric.type` = `ContainerResource` with `k8s.container.name` when the `container` label is set, else `Resource` |
| `…{metric_name="cpu", metric_target_type="average"}` | `k8s.hpa.metric.target.cpu.average_value` | Gauge, `{cpu}` | as above |
| other target metrics | passed through | | kube-state-metrics does not tell a Resource metric named cpu from a custom one; only Resource and ContainerResource metrics take a utilization target, and none takes a value one, so `metric_target_type="value"` is passed through rather than mapped to `k8s.hpa.metric.target.cpu.value` |

### ResourceQuota

`kube_resourcequota{resource, type}` maps by `resource`, with `type` (`hard` /
`used`) choosing the `.hard` / `.used` metric:

| `resource` | OTel metric | Unit | Attributes |
|---|---|---|---|
| `limits.cpu` | `k8s.resourcequota.cpu.limit.{hard,used}` | `{cpu}` | |
| `cpu`, `requests.cpu` | `k8s.resourcequota.cpu.request.{hard,used}` | `{cpu}` | |
| `limits.memory` | `k8s.resourcequota.memory.limit.{hard,used}` | `By` | |
| `memory`, `requests.memory` | `k8s.resourcequota.memory.request.{hard,used}` | `By` | |
| `limits.ephemeral-storage` | `k8s.resourcequota.ephemeral_storage.limit.{hard,used}` | `By` | |
| `ephemeral-storage`, `requests.ephemeral-storage` | `k8s.resourcequota.ephemeral_storage.request.{hard,used}` | `By` | |
| `requests.storage`, `<class>.storageclass.storage.k8s.io/requests.storage` | `k8s.resourcequota.storage.request.{hard,used}` | `By` | `k8s.storageclass.name` = class, when given |
| `persistentvolumeclaims`, `<class>.storageclass.storage.k8s.io/persistentvolumeclaims` | `k8s.resourcequota.persistentvolumeclaim_count.{hard,used}` | `{persistentvolumeclaim}` | `k8s.storageclass.name` = class, when given |
| `hugepages-<size>`, `requests.hugepages-<size>` | `k8s.resourcequota.hugepage_count.request.{hard,used}` | `{hugepage}` | `k8s.hugepage.size` = size; the bytes kube-state-metrics reports divided by the page size |
| `count/<resource>` and the object counts `pods`, `services`, `services.loadbalancers`, `services.nodeports`, `configmaps`, `secrets`, `replicationcontrollers`, `resourcequotas` | `k8s.resourcequota.object_count.{hard,used}` | `{object}` | `k8s.resourcequota.resource_name` = resource |
| other resources, e.g. extended resources | passed through | | |

All are UDCs. A quota may set both `cpu` and `requests.cpu` (or `memory`,
`ephemeral-storage`, `hugepages-<size>` and their `requests.` forms), which map to
the same metric: the `requests.` form is mapped and the other passed through.

### Storage

| kube-state-metrics family | OTel metric | Instrument, unit | Attributes / conversion |
|---|---|---|---|
| `kube_persistentvolumeclaim_status_phase{phase}` | `k8s.persistentvolumeclaim.status.phase` | UDC, `{persistentvolumeclaim}` | `k8s.persistentvolumeclaim.status.phase` = phase |
| `kube_persistentvolumeclaim_resource_requests_storage_bytes` | `k8s.persistentvolumeclaim.storage.request` | UDC, `By` | |
| `kube_persistentvolume_status_phase{phase}` | `k8s.persistentvolume.status.phase` | UDC, `{persistentvolume}` | `k8s.persistentvolume.status.phase` = phase |
| `kube_persistentvolume_capacity_bytes` | `k8s.persistentvolume.storage.capacity` | UDC, `By` | |

### Service

| kube-state-metrics family | OTel metric | Instrument, unit | Attributes / conversion |
|---|---|---|---|
| `kube_service_status_load_balancer_ingress` | `k8s.service.load_balancer.ingress.count` | Gauge, `{ingress}` | the number of the service's ingress series; 0 for a service of type LoadBalancer (per `kube_service_spec_type`) without any |

## Passed-through families

Every family not mapped above keeps its Prometheus name, help and type (as in
the Prometheus mode), and moves to its object's resource: the labels that
became resource attributes are dropped from its data points. This covers most
families, including all timestamps (`kube_pod_created`, …) and the remaining
`kube_*_info` labels.

A zero-valued data point the conventions want reported, e.g. the container
status reasons other than the current one, is only added when the family it
comes from is exported, so a family left out with `--metric-denylist` does not
turn into a misleading 0.

## Not exported in this mode

Conventions metrics without a kube-state-metrics source:
`k8s.replicaset.pod.available`, `k8s.persistentvolumeclaim.storage.capacity`,
`k8s.node.pid.limit`, `k8s.service.endpoint.count` (needs endpoint slices
aggregated per service), `k8s.job.pod.failed` while a known failure reason
applies (`kube_job_status_failed` then reports which reason applies instead of
the count), the container `.current` and pod-level
request/limit metrics, and the `.utilization` ones, which need usage data
kube-state-metrics does not have. Adding families for the first two to
kube-state-metrics, and the failed count under a known reason, would be a
separate change, as it changes `/metrics`.

## Decisions

1. **Label and annotation keys** are exported sanitized, as kube-state-metrics
   stores them: `k8s.pod.label.app_kubernetes_io_name` for
   `app.kubernetes.io/name`. The store does not keep the original key, and
   keeping it would cost memory in every mode. The conventions' key format is
   therefore not met; the documentation says so.
2. **All values of an enumeration** are exported: for
   `k8s.container.status.reason`, the export adds a 0 data point for every
   reason the conventions list that kube-state-metrics did not report, so a
   reason that clears goes to 0 rather than disappearing. kube-state-metrics
   already reports every value for pod phase and pod status reason.
3. **Missing sources** (`k8s.replicaset.pod.available`,
   `k8s.persistentvolumeclaim.storage.capacity`) are left out. Adding their
   families to kube-state-metrics changes `/metrics`, so it is a separate
   change.
4. **Schema URL.** Resources and the instrumentation scope declare
   `https://opentelemetry.io/schemas/1.45.0`, so a later conventions version
   can be adopted with a schema transformation rather than a silent rename.

## Transport

The OpenTelemetry Go SDK exporters send one resource per request
(`metric.Exporter.Export` takes a single `metricdata.ResourceMetrics`). With
one resource per object, that would be one request per object and interval.
This mode therefore needs requests that carry many resources, which the SDK
exporters cannot build. kube-state-metrics builds the OTLP protobuf requests
itself and sends them over its own OTLP/HTTP and OTLP/gRPC clients, in both
modes. Building them directly also avoids the SDK's intermediate data model:
in a benchmark of 100,000 series, it cut the allocations of a Prometheus-mode
export by 95% and its time by 30%. A semconv-mode export of the same
benchmark makes about 56,000 allocations and sends 46% fewer bytes than the
Prometheus mode, as the identifying labels move from every data point to the
resources.
