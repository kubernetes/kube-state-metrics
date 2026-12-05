# End2end testsuite

This folder contains simple e2e tests.
When launched, it spins up a kubernetes cluster using [kind](https://kind.sigs.k8s.io/), creates several kubernetes resources and launches a kube-state-metrics deployment.
Then, it runs verification tests: check metrics' presence, lint metrics, check service health, etc.

The test suite is run automatically using Github Actions.

## Running locally

To run the e2e tests locally run the following command:

```bash
./tests/e2e.sh
```

## Label selector integration test

The label selector integration test starts an isolated API server and etcd using
controller-runtime's envtest. It exercises collection of built-in and custom
resources, label changes, and YAML configuration reloads. It does not use your
current Kubernetes context.

Point `KUBEBUILDER_ASSETS` at a directory containing compatible `kube-apiserver`
and `etcd` binaries, then run:

```bash
KUBEBUILDER_ASSETS=/path/to/envtest/binaries go test -race -v ./tests/e2e/label_selector_test.go
```

The integration test is skipped when `KUBEBUILDER_ASSETS` is unset.
