# ValidatingAdmissionPolicy Metrics

| Metric name                                                   | Metric type | Description | Labels/tags | Status |
| ------------------------------------------------------------- | ----------- | ----------- | ----------- | ------ |
| kube_validatingadmissionpolicy_annotations                    | Gauge       | Kubernetes annotations converted to Prometheus labels controlled via [--metric-annotations-allowlist](../../developer/cli-arguments.md) | `validatingadmissionpolicy`=&lt;validatingadmissionpolicy-name&gt; <br> `annotation_VALIDATINGADMISSIONPOLICY_ANNOTATION`=&lt;VALIDATINGADMISSIONPOLICY_ANNOTATION&gt; | EXPERIMENTAL |
| kube_validatingadmissionpolicy_labels                         | Gauge       | Kubernetes labels converted to Prometheus labels controlled via [--metric-labels-allowlist](../../developer/cli-arguments.md) | `validatingadmissionpolicy`=&lt;validatingadmissionpolicy-name&gt; <br> `label_VALIDATINGADMISSIONPOLICY_LABEL`=&lt;VALIDATINGADMISSIONPOLICY_LABEL&gt; | EXPERIMENTAL |
| kube_validatingadmissionpolicy_info                          | Gauge       |             | `validatingadmissionpolicy`=&lt;validatingadmissionpolicy-name&gt; <br> `param_api_version`=&lt;param-api-version&gt; <br> `param_kind`=&lt;param-kind&gt; <br> `failure_policy`=&lt;failure-policy&gt; | EXPERIMENTAL |
| kube_validatingadmissionpolicy_created                       | Gauge       |             | `validatingadmissionpolicy`=&lt;validatingadmissionpolicy-name&gt; | EXPERIMENTAL |
