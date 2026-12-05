# Command line arguments

kube-state-metrics can be configured through command line arguments.

Those arguments can be passed during startup when running locally:

 `kube-state-metrics --telemetry-port=8081 --kubeconfig=<KUBE-CONFIG> --apiserver=<APISERVER> ...`

Or configured in the `args` section of your deployment configuration in a Kubernetes / Openshift context:

```yaml
spec:
  template:
    spec:
      containers:
        - args:
          - '--telemetry-port=8081'
          - '--kubeconfig=<KUBE-CONFIG>'
          - '--apiserver=<APISERVER>'
```

## Filtering objects by label

Use `--label-selector` to collect only objects whose `metadata.labels` match a
Kubernetes label selector:

```sh
kube-state-metrics --label-selector='team=payments,environment in (production,staging)'
```

Alternatively, set the `label_selector` key in the options YAML file passed
with `--config`:

```yaml
label_selector: 'team=payments'
```

An explicitly configured YAML value overrides the command-line flag. The default
is an empty selector, matching all objects. An explicit empty YAML value clears
a selector supplied through the flag.
YAML changes use the existing configuration reload mechanism. Invalid selectors
cause startup or reload to fail with a configuration error.

The selector applies to list and watch requests for every enabled built-in and
custom resource, including cluster-scoped resources such as nodes and namespaces.
Each object's own labels are evaluated; labels on its namespace or owner are not
inherited. Standard Kubernetes selector syntax is supported, including equality,
set membership, existence, and nonexistence. Some operators, such as `!=` and
`notin`, also match objects without the specified label.

Objects begin or stop producing metrics when their labels begin or stop matching.
Existing namespace restrictions, node filters, and sharding also apply. The
selector is independent of `--metric-labels-allowlist`: labels used for selection
do not need to be exposed in metrics. KSM self-metrics and the operational watches
used for resource discovery and autosharding are unaffected.

## Available options

<!-- markdownlint-disable blanks-around-fences -->
<!-- markdownlint-disable link-image-reference-definitions -->
```txt
{{ file.Read "help.txt" }}
```
<!-- markdownlint-enable link-image-reference-definitions -->
<!-- markdownlint-enable blanks-around-fences -->
