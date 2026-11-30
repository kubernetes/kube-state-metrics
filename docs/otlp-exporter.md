# OTLP Metrics Exporter (Experimental)

> [!WARNING]
> This feature is experimental and may change or be removed in future releases.

`kube-state-metrics` supports exporting metrics via the [OpenTelemetry Protocol (OTLP)](https://opentelemetry.io/docs/specs/otel/protocol/). This allows you to push metrics directly to an OTLP-compatible backend (e.g., the OpenTelemetry Collector, or Prometheus with its OTLP receiver) instead of or in addition to scraping the `/metrics` endpoint.

## Configuration

The OTLP exporter is disabled by default. You can enable and configure it using the following CLI flags:

| Flag | Description | Default |
|---|---|---|
| `--enable-otlp-export` | Enable the OTLP exporter. | `false` |
| `--otlp-endpoint` | The endpoint of the OTLP receiver. Required if export is enabled. | `""` |
| `--otlp-protocol` | The protocol to use for export. Supported values: `grpc`, `http`. | `grpc` |
| `--otlp-insecure` | Allow insecure connections (no TLS) to the OTLP receiver. | `false` |
| `--otlp-interval` | The interval at which metrics are exported. Must be greater than 0. | `1m0s` |
| `--otlp-url-path` | Override the URL path of the OTLP HTTP receiver. Ignored for `grpc`. | `""` |
| `--otlp-compression` | Compression for the export payload: `gzip` or `none`. | `gzip` |
| `--otlp-mode` | Shape of the export: `prometheus` exports the metrics as `/metrics` serves them, `semconv` follows the OpenTelemetry semantic conventions for Kubernetes. See [Modes](#modes). | `prometheus` |

### Environment variables

These `OTEL_EXPORTER_OTLP_*` variables are supported, each also in its
`OTEL_EXPORTER_OTLP_METRICS_*` form, which takes precedence:

| Variable | Description |
|---|---|
| `OTEL_EXPORTER_OTLP_HEADERS` | Headers sent with every request, as `key1=value1,key2=value2` with URL-encoded values, e.g. for authentication. |
| `OTEL_EXPORTER_OTLP_TIMEOUT` | Timeout of one attempt at a request, in milliseconds. Default `10000`. |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | CA certificate, in PEM, to verify the collector's certificate with. Default: the system's. |
| `OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE`, `OTEL_EXPORTER_OTLP_CLIENT_KEY` | Client certificate and key, in PEM, for mutual TLS. |

The endpoint, protocol, compression and TLS are set with the flags above; the
variables for them are not read.

### Examples

**Export to a local OpenTelemetry Collector via gRPC:**

```bash
kube-state-metrics \
  --enable-otlp-export \
  --otlp-endpoint=localhost:4317 \
  --otlp-protocol=grpc \
  --otlp-insecure
```

**Export to a remote HTTP endpoint:**

`--otlp-endpoint` takes a host and optional port only — no scheme and no path.
TLS is used unless `--otlp-insecure` is set, and the path defaults to
`/v1/metrics`; override it with `--otlp-url-path`.

```bash
kube-state-metrics \
  --enable-otlp-export \
  --otlp-endpoint=otel-collector.example.com:4318 \
  --otlp-protocol=http
```

A full URL such as `https://otel-collector.example.com:4318/v1/metrics` is
rejected at startup, for both protocols.

## Modes

`--otlp-mode=prometheus`, the default, exports every metric as `/metrics`
serves it, on one resource that describes kube-state-metrics, with every label
an attribute. The rest of this page describes this mode.

`--otlp-mode=semconv` exports the objects of the kinds the
[OpenTelemetry semantic conventions for Kubernetes](https://opentelemetry.io/docs/specs/semconv/system/k8s-metrics/)
cover with a resource each, identified by attributes such as `k8s.pod.name`,
`k8s.pod.uid` and `k8s.namespace.name`, and the containers of pods with a
resource each, with `k8s.container.name`. Families the conventions have a
metric for are exported under its name, instrument and unit, e.g.
`kube_pod_container_resource_requests{resource="cpu"}` as
`k8s.container.cpu.request.desired`; labels and annotations become resource
attributes such as `k8s.pod.label.<key>`. Every other family keeps its name and
moves to its object's resource, without the labels the resource carries. Kinds
the conventions do not cover, and custom resources, are exported as in the
`prometheus` mode. The conventions are at stability "development", so this
mode follows a fixed version of them, 1.45.0, which its resources declare as
their schema URL. The mapping and its limits, e.g. label keys stay in their
Prometheus form (`k8s.pod.label.app_kubernetes_io_name`), are in
[the design document](design/otlp-semantic-conventions.md).

In the `semconv` mode, what tells objects apart, such as `k8s.pod.name` and
`k8s.namespace.name`, is only on the resource. A backend that turns OTLP into
Prometheus series has to promote these resource attributes to labels, or the
series of different objects get the same labels and all but one are dropped.
By default, Prometheus' OTLP receiver and the Collector's
`prometheusremotewrite` exporter promote only `service.name` and
`service.instance.id`. Set `otlp.promote_resource_attributes` (or
`otlp.promote_all_resource_attributes`) in Prometheus, or
`resource_to_telemetry_conversion` in the exporter, or send to a backend that
keeps resources, such as one native to OpenTelemetry.

## Metric conversion

`kube-state-metrics` converts its internal metrics (which follow the OpenMetrics/Prometheus model) to OTLP metrics as follows:

* **Gauge** -> OTLP Gauge
* **Counter** -> OTLP Sum (Monotonic, Cumulative)
* **Info** -> OTLP Gauge (value 1, labels as attributes)
* **StateSet** -> OTLP Gauge (value 0 or 1 per series)

Labels are converted to OTLP Attributes, and each metric's `# HELP` text is
carried across as the OTLP metric description.

The exporter reads the same rendered metrics that `/metrics` serves, so an
export carries exactly the series a scrape would, after the same allow and deny
lists and sharding. The data points of a metric are grouped into as few OTLP
metrics as possible. If two families share a name but map to different OTLP
types, for example a gauge and a counter from two custom resource
configurations, only the first is exported, as only its header is served on
`/metrics`. Data points carry no start timestamp: gauges have none, and
counters such as `kube_pod_container_status_restarts_total` count over the
lifetime of an object, from a point the exporter does not know. Reporting the
time the exporter started instead would make every restart of kube-state-metrics
look like a counter reset.

A cluster's metrics are usually far larger than the 4 MiB the OpenTelemetry
Collector accepts in one gRPC message by default, so each export is sent as a
series of requests of at most about 2 MiB each, before compression. A request
that fails with a retryable error is retried for up to 10 seconds. A failed
request does not stop the rest of the export, but an export ends once it has
run for `--otlp-interval`, so that exports against an unreachable collector do
not pile up. The next interval sends everything again.

The first export goes out as soon as every store has completed its initial list,
rather than one interval after startup, and a last export goes out on shutdown,
bounded to 5 seconds, unless no export has run yet and the stores have not
synced. A restart or config reload therefore leaves a gap of about the time the
stores take to sync, rather than up to two intervals. A store that never syncs,
for example for lack of RBAC permissions or because the cluster does not serve
its API, delays the first export until the first interval has passed; the
exporter then logs which resources have not synced. With
OTLP export enabled, shutdown can take up to 6 seconds longer, so leave that
much more room between `--shutdown-delay` and the pod's
`terminationGracePeriodSeconds`.

Exported batches carry the resource attributes `service.name=kube-state-metrics`,
`service.version` and `service.instance.id`. The instance id is taken from
`--pod` when set (the downward API value used for autosharding) and otherwise
from the hostname, so each replica of a sharded deployment is a distinct target.
Without it every shard would report the same identity and their `target_info`
samples would interleave into a single series.

`OTEL_RESOURCE_ATTRIBUTES` and `OTEL_SERVICE_NAME` are honoured and take
precedence over all three -- this is how you attach cluster identity in a
multi-cluster setup. They are read once, when the process starts.

kube-state-metrics' own telemetry (the `kube_state_metrics_*` families otherwise
served on the telemetry port) is exported too, so a push-only deployment can
still alert on `kube_state_metrics_watch_total{result="error"}` and the
config-reload metrics. They are sent first, in a request of their own, so they
arrive even when later requests fail, and
`kube_state_metrics_otlp_export_requests_total{result="error"}` counts the
requests that failed. A collector that accepts a request only in part, and
says so, is logged. Counters and histograms report the time they were created
as their start timestamp. Prometheus summaries among them are skipped: the OTLP
Summary type exists only for backwards compatibility.

Metric units are not populated. kube-state-metrics has no family-level unit
metadata -- units are encoded in metric names (`_seconds`, `_bytes`) and, for
resource metrics, in a `unit` label -- and receivers that append a unit suffix
during translation could otherwise produce names like
`kube_pod_start_time_seconds_seconds`.
