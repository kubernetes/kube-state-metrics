# Kube-State-Metrics - Timeseries best practices

---

Author: Manuel Rüger (<manuel@rueg.eu>)

Date: October 17th 2024

---

## Introduction

Kube-State-Metrics' goal is to provide insights into the state of Kubernetes objects by exposing them as metrics.
This document provides guidelines with the goal to create a good user experience when using these metrics.

Please be aware that this document is introduced in a later stage of the project and there might be metrics that do not follow these best practices.
Feel encouraged to report these metrics and provide a pull request to improve them.

## General best practices

We follow [Prometheus](https://prometheus.io/docs/practices/naming/) best practices in terms of naming and labeling.

## Best practices for kube-state-metrics

### Avoid pre-computation

kube-state-metrics should expose metrics on an individual object level and avoid any sort of pre-computation unless it is required due to for example high cardinality on objects.
We prefer not to add metrics that can be derived from existing raw metrics. For example, we would not want to expose a metric called `kube_pod_total` as it can be computed with `count(kube_pod_info)`.
This way kube-state-metrics allows the user to have full control on how they want to use the metrics and gives them flexibility to do specific computation.

### Static object properties

An object usually has a stable set of properties that do not change during its lifecycle in Kubernetes.
This includes properties like name, namespace, uid etc. that have a 1:1 relationship with the object.
It is a good practice to group those together into an `_info` metric.
If there is a 1:n relationship (e.g. a list of ports), it should be in a separate metric to avoid generating too many metrics.

### Dynamic object properties

An object can also have a dynamic set of properties, which are usually part of the status field.
These change during the lifecycle of the object.
For example a pod can be in different states like "Pending", "Running" etc.
These should be part of a "State Set" that includes labels that identify the object as well as the dynamic property.

### Sparse reason / optional-condition properties

Not every dynamic property is a State Set. A State Set (see above) fits a property where exactly one value out of a small, stable set is *always* true, like a pod's phase; every row carries information, since the object is always in exactly one of those states.

Some properties instead model something that is usually **not** set at all: an optional reason field, a rarely-hit edge-case condition, or similar. For these, do not emit one row per known value with `0`/`1`. Emit a row only when the value is actually present, using `1`. Fold any value that isn't in your known list into a fallback `Other` value, so cardinality stays bounded even if the upstream API grows more possible values later; do not use an empty-string default here as [Optional properties](#optional-properties) suggests, since the point is to avoid a row existing at all when nothing applies. See `kube_pod_status_disruption_reason` and `kube_pod_status_reason` for the pattern.

The test for which shape applies: if the property is a true partition (the object is always in exactly one of N states), use a State Set. If most objects will match none of the known values, use this pattern instead: emitting all-`0` rows for every object regardless of whether any reason ever applies is pure cardinality cost with no offsetting information.

Applying this to an existing **stable** metric is a breaking change to which series exist, and needs the deprecation path in [Stability](#stability) below rather than a direct change.

### Linked properties

If an object contains a substructure that links multiple properties together (e.g. endpoint address and port), those should be reported in the same metric.

### Optional properties

Some Kubernetes objects have optional fields. In case there is an optional value, the label should still be exposed, ideally as an empty string.

### Label names

Label names are lowercase and separate words with an underscore, like `host_ip` or `reclaim_policy`.

* The label for the object itself is its kind in lowercase, written as one word: `persistentvolumeclaim`, `horizontalpodautoscaler`. Namespaced objects also carry `namespace`.
* A reference to another object of a fixed kind uses that kind's label, without a `_name` suffix: `node`, `storageclass`, `persistentvolumeclaim`. The same label name lets users join metrics of both objects, for example `kube_pod_info{node}` with `kube_node_info{node}`. This applies when the referenced object is cluster-scoped or in the same namespace as the object, and no other label describes it; otherwise use the grouped form below.
* Any other single property is named after its API field, split into words: `host_ip` for `status.hostIP`, `reclaim_policy` for `spec.reclaimPolicy`. The name of an item in a list is labeled with the list name in the singular: `container`, `volume`.
* When an object references several objects of the same kind, only one of them can use the kind's label. The others are named after their field, for example `node` for `spec.nodeName`, while `status.nominatedNodeName` would be labeled `nominated_node`.
* When several labels describe the same thing, they share a prefix and its name is `<prefix>_name`. The prefix comes from the API field, written as one word: `owner_kind`, `owner_name` and `owner_is_controller` for `ownerReferences`, `port_name`, `port_number` and `port_protocol` for `ports`, or `service_name` and `service_port` for the Service an Ingress path routes to. A reference whose kind is not fixed takes this form, with a `<prefix>_kind` label next to it.
* A reference to an object in another namespace also takes this form, with a `<prefix>_namespace` label, as `namespace` already holds the namespace of the object itself: `service_name` and `service_namespace`, or `targetref_name` and `targetref_namespace`.
* Other terms from the Kubernetes API are split into words: `api_group`, `api_version`. Kinds stay one word, and so does an API field name used as a prefix, like `roleref`, `targetref` and `scaletargetref`: `resource_api_group`, `scaletargetref_api_version`.
* Labels that Prometheus attaches to every series, `job` and `instance`, are not used: by default Prometheus renames them to `exported_job` and `exported_instance`, and with `honor_labels: true` they would replace the labels of the scrape target. Where the rules above give one of them, the label is `<kind>_name`, like `job_name` for Jobs.

These rules apply to new labels. Some existing metrics predate them and keep their label names, because renaming a label breaks users' queries. For example, `kube_pod_runtimeclass_name_info` has a `runtimeclass_name` label where the rules give `runtimeclass`, and `kube_pod_resourceclaim_info` has a `claim_name` label.

### Timestamps

Timestamps like creation time or modification time should be exposed as a value. The metric should end with `_timestamp_seconds`. The date value is represented in [UNIX epoch seconds](https://en.wikipedia.org/wiki/Unix_time).

### Cardinality

Some object properties can cause cardinality issues if they can contain a lot of different values or are linked together with multiple properties that also can change a lot.
In this case it is better to limit the number of values that can be exposed within kube-state-metrics by allowing only a few of them and have a default for others.
If for example the Kubernetes object contains a status field that contains an error message that can change a lot, it would be better to have a boolean `error="true"` label in case there is an error.
If there are some error messages that are worth exposing, those could be exposed and for any other message, a default value could be provided.

For a fixed list of known reason/condition values where most objects match none of them, see [Sparse reason / optional-condition properties](#sparse-reason--optional-condition-properties): emit a row only for the value that applies, not one padded row per known value.

## Stability

We follow the stability framework derived from Kubernetes, in which we expose experimental and stable metrics.
Experimental metrics are recently introduced or expose alpha/beta resources in the Kubernetes API.
They can change anytime and should be used with caution.
They can be promoted to a stable metric once the object stabilized in the Kubernetes API or they were part of two consecutive releases and haven't observed any changes in them.

Stable metrics are considered frozen with the exception of new labels being added.
A stable metric or a label on a stable metric can be deprecated in release Major.Minor and the earliest point it will be removed is the release Major.Minor+2.
