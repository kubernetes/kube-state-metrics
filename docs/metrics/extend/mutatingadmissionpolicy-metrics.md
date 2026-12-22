# MutatingAdmissionPolicy Metrics

| Metric name                                                   | Metric type | Description | Labels/tags | Status |
| ------------------------------------------------------------- | ----------- | ----------- | ----------- | ------ |
| kube_mutatingadmissionpolicy_annotations                      | Gauge       | Kubernetes annotations converted to Prometheus labels controlled via [--metric-annotations-allowlist](../../developer/cli-arguments.md) | `mutatingadmissionpolicy`=&lt;mutatingadmissionpolicy-name&gt; <br> `annotation_MUTATINGADMISSIONPOLICY_ANNOTATION`=&lt;MUTATINGADMISSIONPOLICY_ANNOTATION&gt; | EXPERIMENTAL |
| kube_mutatingadmissionpolicy_labels                           | Gauge       | Kubernetes labels converted to Prometheus labels controlled via [--metric-labels-allowlist](../../developer/cli-arguments.md) | `mutatingadmissionpolicy`=&lt;mutatingadmissionpolicy-name&gt; <br> `label_MUTATINGADMISSIONPOLICY_LABEL`=&lt;MUTATINGADMISSIONPOLICY_LABEL&gt; | EXPERIMENTAL |
| kube_mutatingadmissionpolicy_info                          | Gauge       |             | `mutatingadmissionpolicy`=&lt;mutatingadmissionpolicy-name&gt; <br> `param_api_version`=&lt;param-api-version&gt; <br> `param_kind`=&lt;param-kind&gt; <br> `failure_policy`=&lt;failure-policy&gt; <br> `reinvocation_policy`=&lt;reinvocation-policy&gt; | EXPERIMENTAL |
| kube_mutatingadmissionpolicy_created                       | Gauge       |             | `mutatingadmissionpolicy`=&lt;mutatingadmissionpolicy-name&gt; | EXPERIMENTAL |
