FLAGS =
TESTENVVAR =
TAG_PREFIX = v
VERSION = $(shell grep '^version:' data.yaml | grep -oE "[0-9]+.[0-9]+.[0-9]+")
TAG ?= $(TAG_PREFIX)$(VERSION)
PKGS = $(shell go list ./... | grep -v /vendor/ | grep -v /tests/e2e)
ARCH ?= $(shell go env GOARCH)
OS ?= $(shell uname -s | tr A-Z a-z)
USER ?= $(shell id -u -n)
HOST ?= $(shell hostname)
BRANCH = $(strip $(shell git rev-parse --abbrev-ref HEAD))
BUILD_DATE = $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')
GIT_COMMIT ?= $(shell git rev-parse --short HEAD)
PKG = github.com/prometheus/common
KSM_MODULE = $(shell go list -m)
PROMETHEUS_VERSION = 3.9.1
GO_VERSION = $(shell cat .go-version)
GORELEASER_VERSION = 2.20.4
MARKDOWNLINT_CLI2_VERSION = 0.21.0
CLIENT_GO_VERSION = $(shell go list -m -f '{{.Version}}' k8s.io/client-go)

# Release assets are named after `uname -s`/`uname -m`, except that goreleaser
# publishes arm64 where Linux reports aarch64.
GORELEASER_OS = $(shell uname -s)
GORELEASER_ARCH = $(patsubst aarch64,arm64,$(shell uname -m))
GORELEASER_INSTALL_DIR ?= /usr/local/bin
# macOS ships shasum rather than sha256sum.
SHA256SUM ?= $(shell command -v sha256sum 2>/dev/null || echo shasum -a 256)
comma := ,

DOCKER_CLI ?= docker
PROMTOOL_CLI ?= promtool
GOMPLATE_CLI ?= go tool github.com/hairyhenderson/gomplate/v4/cmd/gomplate
GOJQ_CLI ?= go tool github.com/itchyny/gojq/cmd/gojq
JSONNET_CLI ?= go tool github.com/google/go-jsonnet/cmd/jsonnet
JB_CLI ?= go tool github.com/jsonnet-bundler/jsonnet-bundler/cmd/jb

validate-modules:
	@echo "- Verifying that the dependencies have expected content..."
	go mod verify
	@echo "- Checking for any unused/missing packages in go.mod..."
	go mod tidy
	@git diff --exit-code -- go.sum go.mod

licensecheck:
	@echo ">> checking license header"
	@licRes=$$(for file in $$(find . -type f -iname '*.go' ! -path './vendor/*') ; do \
               awk 'NR<=5' $$file | grep -Eq "(Copyright|generated|GENERATED)" || echo $$file; \
       done); \
       if [ -n "$${licRes}" ]; then \
               echo "license header checking failed:"; echo "$${licRes}"; \
               exit 1; \
       fi

lint: shellcheck licensecheck lint-markdown-format
	golangci-lint run

lint-fix: fix-markdown-format
	golangci-lint run --fix -v


doccheck: generate validate-template
	@echo "- Checking if the generated documentation is up to date..."
	@git diff --exit-code
	@echo "- Checking if the documentation is in sync with the code..."
	@grep -rhoE '\| kube_[^ |]+' docs/metrics/* --exclude=README.md | sed -E 's/\| //g' | sort -u > documented_metrics
	@find internal/store -type f -not -name '*_test.go' -exec sed -nE 's/.*"(kube_[^"]+)".*/\1/p' {} \; | sort -u > code_metrics
	@diff -u0 code_metrics documented_metrics || (echo "ERROR: Metrics with - are present in code but missing in documentation, metrics with + are documented but not found in code."; exit 1)
	@echo OK
	@rm -f code_metrics documented_metrics
	@echo "- Checking for orphan documentation files"
	@cd docs; for doc in $$(find metrics/* -name '*.md' | sed 's/.*\///'); do if [ "$$doc" != "README.md" ] && ! grep -q "$$doc" *.md; then echo "ERROR: No link to documentation file $${doc} detected"; exit 1; fi; done
	@echo OK

# build produces the release artifact via goreleaser, matching what ships in the
# container image. build-local produces a binary for OS/ARCH; the docs generation
# and the release-binaries workflow use it, the latter passing the version
# information below.
build:
	GOOS=linux GOARCH=$(ARCH) K8S_CLIENT_VERSION=$(CLIENT_GO_VERSION) goreleaser build --single-target --clean --snapshot

build-local:
	GOOS=$(OS) GOARCH=$(ARCH) CGO_ENABLED=0 go build -ldflags "-s -w -X ${PKG}/version.Version=${TAG} -X ${PKG}/version.Revision=${GIT_COMMIT} -X ${PKG}/version.Branch=${BRANCH} -X ${PKG}/version.BuildUser=${USER}@${HOST} -X ${PKG}/version.BuildDate=${BUILD_DATE} -X ${KSM_MODULE}/pkg/app.ClientGoVersion=${CLIENT_GO_VERSION}" -o kube-state-metrics .

test-unit:
	GOOS=$(shell uname -s | tr A-Z a-z) GOARCH=$(ARCH) $(TESTENVVAR) go test --race $(FLAGS) $(PKGS)

test-rules:
	${PROMTOOL_CLI} test rules tests/rules/alerts-test.yaml

# Regenerates the golden list of STABLE metrics. Run this when you
# intentionally add, remove, or rename a STABLE metric, then commit the
# updated golden file.
update-stable-metrics:
	hack/update-stable-metrics.sh

# Verifies that the golden list of STABLE metrics is up to date. Runs in CI.
verify-stable-metrics:
	hack/verify-stable-metrics.sh

shellcheck:
	${DOCKER_CLI} run -v "${PWD}:/mnt" koalaman/shellcheck:stable $(shell find . -type f -name "*.sh" -not -path "*vendor*")

lint-markdown-format:
	${DOCKER_CLI} run -v "${PWD}:/workdir" davidanson/markdownlint-cli2:v${MARKDOWNLINT_CLI2_VERSION} --config .markdownlint-cli2.jsonc

fix-markdown-format:
	${DOCKER_CLI} run -v "${PWD}:/workdir" davidanson/markdownlint-cli2:v${MARKDOWNLINT_CLI2_VERSION} --fix --config .markdownlint-cli2.jsonc

generate-template:
	${GOMPLATE_CLI} -d config=./data.yaml --file README.md.tpl > README.md

validate-template: generate-template
	git diff --no-ext-diff --quiet --exit-code README.md

# Runs benchmark tests on the current git ref and the previous release tag and compares
# the two.
test-benchmark-compare:
	$(MAKE) test-benchmark-compare-main test-benchmark-compare-release
	
test-benchmark-compare-main:
	@git fetch origin main
	./tests/compare_benchmarks.sh main 6

test-benchmark-compare-release:
	@git fetch --tags origin
	./tests/compare_benchmarks.sh $$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*' --exclude '*-*' HEAD^) 6

all: all-container

# Container build and push using goreleaser / ko

# Build release artifacts with the Go version in .go-version, as the Docker
# build did with golang:$(GO_VERSION), rather than whatever go.mod resolves to.
build container push: export GOTOOLCHAIN = go$(GO_VERSION)
build container push: export BUILD_USER = $(USER)@$(HOST)
# Snapshots only build the image for the host architecture (or ARCH).
container: export KO_PLATFORM = linux/$(ARCH)$(if $(filter arm,$(ARCH)),/v7)

all-container: container

container:
	K8S_CLIENT_VERSION=$(CLIENT_GO_VERSION) goreleaser release --snapshot --clean --skip=archive,announce,publish

# Pushes the container images only. Cloud Build has no GITHUB_TOKEN, so the
# changelog, which `use: github` builds from the GitHub API, is skipped (needs
# goreleaser >= v2.20.0); the release binaries are attached to the GitHub release
# by the release-binaries workflow.
# Only pin the tag for goreleaser when TAG is a release tag. A push to a branch
# sets TAG to the branch name (e.g. main), which goreleaser would reject, so the
# images are tagged with it via IMAGE_TAG and the check that HEAD is tagged is skipped.
GORELEASER_TAG_ENV = $(if $(filter v%,$(TAG)),GORELEASER_CURRENT_TAG=$(TAG),IMAGE_TAG=$(TAG))
GORELEASER_PUSH_SKIP = announce,archive,changelog$(if $(filter v%,$(TAG)),,$(comma)validate)

push:
	GORELEASER_SKIP_GITHUB_RELEASE=true $(GORELEASER_TAG_ENV) K8S_CLIENT_VERSION=$(CLIENT_GO_VERSION) goreleaser release --clean --skip=$(GORELEASER_PUSH_SKIP)

clean:
	rm -rf dist kube-state-metrics
	git clean -Xfd .

e2e:
	./tests/e2e.sh

generate: build-local generate-template
	@echo ">> generating docs"
	@./scripts/generate-help-text.sh
	${GOMPLATE_CLI} --file docs/developer/cli-arguments.md.tpl > docs/developer/cli-arguments.md

validate-manifests: examples
	@git diff --exit-code

mixin: examples/prometheus-alerting-rules/alerts.yaml

examples/prometheus-alerting-rules/alerts.yaml: jsonnet $(shell find jsonnet | grep ".libsonnet") scripts/mixin.jsonnet scripts/vendor
	mkdir -p examples/prometheus-alerting-rules
	${JSONNET_CLI}  -J scripts/vendor scripts/mixin.jsonnet | ${GOJQ_CLI} --yaml-output > examples/prometheus-alerting-rules/alerts.yaml

examples: examples/standard examples/autosharding examples/daemonsetsharding examples/deploymentsharding mixin

examples/standard: jsonnet $(shell find jsonnet | grep ".libsonnet") scripts/standard.jsonnet scripts/vendor
	mkdir -p examples/standard
	${JSONNET_CLI} -J scripts/vendor -m examples/standard --ext-str version="$(VERSION)" scripts/standard.jsonnet | xargs -I{} sh -c 'cat {} | ${GOJQ_CLI} --yaml-output > `echo {} | sed "s/\(.\)\([A-Z]\)/\1-\2/g" | tr "[:upper:]" "[:lower:]"`.yaml' -- {}
	find examples -type f ! -name '*.yaml' -delete

examples/autosharding: jsonnet $(shell find jsonnet | grep ".libsonnet") scripts/autosharding.jsonnet scripts/vendor
	mkdir -p examples/autosharding
	${JSONNET_CLI} -J scripts/vendor -m examples/autosharding --ext-str version="$(VERSION)" scripts/autosharding.jsonnet | xargs -I{} sh -c 'cat {} | ${GOJQ_CLI} --yaml-output > `echo {} | sed "s/\(.\)\([A-Z]\)/\1-\2/g" | tr "[:upper:]" "[:lower:]"`.yaml' -- {}
	find examples -type f ! -name '*.yaml' -delete

examples/daemonsetsharding: jsonnet $(shell find jsonnet | grep ".libsonnet") scripts/daemonsetsharding.jsonnet scripts/vendor
	mkdir -p examples/daemonsetsharding
	${JSONNET_CLI} -J scripts/vendor -m examples/daemonsetsharding --ext-str version="$(VERSION)" scripts/daemonsetsharding.jsonnet | xargs -I{} sh -c 'cat {} | ${GOJQ_CLI} --yaml-output > `echo {} | sed "s/\(.\)\([A-Z]\)/\1-\2/g" | tr "[:upper:]" "[:lower:]"`.yaml' -- {}
	find examples -type f ! -name '*.yaml' -delete

examples/deploymentsharding: jsonnet $(shell find jsonnet | grep ".libsonnet") scripts/deploymentsharding.jsonnet scripts/vendor
	mkdir -p examples/deploymentsharding
	${JSONNET_CLI} -J scripts/vendor -m examples/deploymentsharding --ext-str version="$(VERSION)" scripts/deploymentsharding.jsonnet | xargs -I{} sh -c 'cat {} | ${GOJQ_CLI} --yaml-output > `echo {} | sed "s/\(.\)\([A-Z]\)/\1-\2/g" | tr "[:upper:]" "[:lower:]"`.yaml' -- {}
	find examples -type f ! -name '*.yaml' -delete

scripts/vendor: scripts/jsonnetfile.json scripts/jsonnetfile.lock.json
	cd scripts && ${JB_CLI} install

install-promtool:
	@echo Installing promtool
	@wget -qO- "https://github.com/prometheus/prometheus/releases/download/v${PROMETHEUS_VERSION}/prometheus-${PROMETHEUS_VERSION}.${OS}-${ARCH}.tar.gz" |\
	tar xvz --strip-components=1 prometheus-${PROMETHEUS_VERSION}.${OS}-${ARCH}/promtool

# The archive is checked against the release's checksums.txt before it is
# unpacked. The archive name is matched exactly: checksums.txt also lists
# .sbom.json files whose names start with it.
install-goreleaser:
	@echo Installing goreleaser v${GORELEASER_VERSION} to ${GORELEASER_INSTALL_DIR}
	@set -e; \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	base="https://github.com/goreleaser/goreleaser/releases/download/v${GORELEASER_VERSION}"; \
	tarball="goreleaser_${GORELEASER_OS}_${GORELEASER_ARCH}.tar.gz"; \
	curl -sSfL -o "$$tmp/$$tarball" "$$base/$$tarball"; \
	curl -sSfL -o "$$tmp/checksums.txt" "$$base/checksums.txt"; \
	awk -v f="$$tarball" '$$2 == f' "$$tmp/checksums.txt" > "$$tmp/expected.txt"; \
	test "$$(wc -l < "$$tmp/expected.txt")" -eq 1 || { echo "no checksum for $$tarball" >&2; exit 1; }; \
	(cd "$$tmp" && ${SHA256SUM} -c expected.txt); \
	tar xzf "$$tmp/$$tarball" -C ${GORELEASER_INSTALL_DIR} goreleaser

.PHONY: all build build-local all-container container push test-unit test-rules test-benchmark-compare update-stable-metrics verify-stable-metrics clean e2e validate-modules shellcheck licensecheck lint lint-fix generate generate-template validate-template install-promtool install-goreleaser
