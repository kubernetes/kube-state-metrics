/*
Copyright 2026 The Kubernetes Authors All rights reserved.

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

package metricshandler

import (
	"slices"
	"strings"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"

	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
)

// This file implements the semconv mode: the objects of the kinds the
// OpenTelemetry semantic conventions for Kubernetes cover are exported with a
// resource each, and their families under the conventions' names where those
// define one. docs/design/otlp-semantic-conventions.md has the mapping.

// semconvKind describes how the objects of a kind are identified.
type semconvKind struct {
	// otel is the kind as the conventions name it, e.g. "pod" in
	// k8s.pod.name.
	otel string
	// nameLabel is the label that carries the object's name.
	nameLabel string
	// family is the prefix of the kind's families, e.g. "kube_pod".
	family string
	// labelAttrs is set for the kinds the conventions define
	// k8s.<kind>.label.<key> and k8s.<kind>.annotation.<key> for.
	labelAttrs bool
	// containers is set for pods, whose container-level lines go to a
	// resource per container.
	containers bool
	// infoAttrs lists the labels of info families that describe the object
	// and the resource attributes they become, by family. It is a slice so
	// that the attributes come in the same order on every export.
	infoAttrs map[string][]semconvInfoAttr

	// Derived from the above by init.
	nameKey, uidKey                              string
	labelsFamily, annotationsFamily, ownerFamily string
	labelPrefix, annotationPrefix                string
}

// semconvInfoAttr is a label of an info family that becomes a resource
// attribute.
type semconvInfoAttr struct {
	label, attr string
}

// semconvKinds maps the resource names of the writers to their kinds.
var semconvKinds = map[string]*semconvKind{
	"pods": {otel: "pod", nameLabel: "pod", family: "kube_pod", labelAttrs: true, containers: true,
		infoAttrs: map[string][]semconvInfoAttr{"kube_pod_info": {{"node", "k8s.node.name"}, {"pod_ip", "k8s.pod.ip"}}}},
	"nodes":                    {otel: "node", nameLabel: "node", family: "kube_node", labelAttrs: true},
	"namespaces":               {otel: "namespace", nameLabel: "namespace", family: "kube_namespace", labelAttrs: true},
	"deployments":              {otel: "deployment", nameLabel: "deployment", family: "kube_deployment", labelAttrs: true},
	"replicasets":              {otel: "replicaset", nameLabel: "replicaset", family: "kube_replicaset", labelAttrs: true},
	"replicationcontrollers":   {otel: "replicationcontroller", nameLabel: "replicationcontroller", family: "kube_replicationcontroller"},
	"statefulsets":             {otel: "statefulset", nameLabel: "statefulset", family: "kube_statefulset", labelAttrs: true},
	"daemonsets":               {otel: "daemonset", nameLabel: "daemonset", family: "kube_daemonset", labelAttrs: true},
	"jobs":                     {otel: "job", nameLabel: "job_name", family: "kube_job", labelAttrs: true},
	"cronjobs":                 {otel: "cronjob", nameLabel: "cronjob", family: "kube_cronjob", labelAttrs: true},
	"horizontalpodautoscalers": {otel: "hpa", nameLabel: "horizontalpodautoscaler", family: "kube_horizontalpodautoscaler"},
	"resourcequotas":           {otel: "resourcequota", nameLabel: "resourcequota", family: "kube_resourcequota"},
	"persistentvolumeclaims":   {otel: "persistentvolumeclaim", nameLabel: "persistentvolumeclaim", family: "kube_persistentvolumeclaim", labelAttrs: true},
	"persistentvolumes":        {otel: "persistentvolume", nameLabel: "persistentvolume", family: "kube_persistentvolume", labelAttrs: true},
	"services":                 {otel: "service", nameLabel: "service", family: "kube_service", labelAttrs: true},
}

func init() {
	for _, k := range semconvKinds {
		// A namespace's name is k8s.namespace.name, which every namespaced
		// object carries anyway.
		if k.otel != "namespace" {
			k.nameKey = "k8s." + k.otel + ".name"
		}
		k.uidKey = "k8s." + k.otel + ".uid"
		k.ownerFamily = k.family + "_owner"
		if k.labelAttrs {
			k.labelsFamily, k.annotationsFamily = k.family+"_labels", k.family+"_annotations"
			k.labelPrefix, k.annotationPrefix = "k8s."+k.otel+".label.", "k8s."+k.otel+".annotation."
		}
	}
}

// semconvOwnerKinds maps the owner kinds kube_<kind>_owner reports to the kinds
// the conventions name, for the k8s.<kind>.name attribute of the owner.
var semconvOwnerKinds = map[string]string{
	"Deployment":            "deployment",
	"ReplicaSet":            "replicaset",
	"ReplicationController": "replicationcontroller",
	"StatefulSet":           "statefulset",
	"DaemonSet":             "daemonset",
	"Job":                   "job",
	"CronJob":               "cronjob",
}

// semconvContainerReasons are the container status reasons the conventions
// list, with whether kube-state-metrics reports them as a waiting reason or
// a terminated one. Every container reports each reason whose family is
// exported, 0 unless it is the current one.
var semconvContainerReasons = []struct {
	reason  string
	waiting bool
}{
	{"ContainerCreating", true}, {"CrashLoopBackOff", true}, {"CreateContainerConfigError", true},
	{"ErrImagePull", true}, {"ImagePullBackOff", true},
	{"Completed", false}, {"ContainerCannotRun", false}, {"Error", false}, {"OOMKilled", false},
}

// semconvLine is a parsed line of an object's families.
type semconvLine struct {
	name string
	help string
	kind otlpKind
	// rule maps the line to the conventions' metrics; nil passes it
	// through.
	rule   semconvRule
	labels []otlpLabel
	value  float64
	// group is 0 for a line of the object itself, and i+1 for one of its
	// i-th container.
	group int
}

func (l *semconvLine) label(key string) string {
	for _, lb := range l.labels {
		if lb.key == key {
			return lb.value
		}
	}
	return ""
}

// semconvPoint is a data point of a mapped metric, collected for a resource
// before it is added, so that lines mapping to the same point combine.
type semconvPoint struct {
	desc   *otlpMetricDesc
	labels []otlpLabel
	value  float64
}

// semconvWalk exports the objects of the kinds the conventions cover.
type semconvWalk struct {
	b *otlpBatcher
	// base is the resource of kube-state-metrics, without the k8s.*
	// attributes that describe its own pod: each object's resource
	// describes the object.
	base []*commonpb.KeyValue

	// Set per writer: the kind of its objects, the rule of each of its
	// families, and whether they include the sources of zero-valued
	// defaults. The reasons are indexed by whether the container is an
	// init container, as their families can be denylisted apart.
	kind              *semconvKind
	rules             []semconvRule
	waitingReasons    [2]bool
	terminatedReasons [2]bool
	lbIngress         bool

	// lines holds the lines of the object being exported, labelBuf their
	// labels, and containers the names of its containers.
	lines      []semconvLine
	labelBuf   []otlpLabel
	containers []string
	// points holds the mapped data points of the open resource, and
	// pointLabels their labels.
	points      []semconvPoint
	pointLabels []otlpLabel
	// scratch is reused to build the labels of a data point.
	scratch []otlpLabel
}

func newSemconvWalk(b *otlpBatcher) *semconvWalk {
	w := &semconvWalk{b: b}
	for _, kv := range b.resource {
		if !strings.HasPrefix(kv.Key, "k8s.") || kv.Key == "k8s.cluster.name" || kv.Key == "k8s.cluster.uid" {
			w.base = append(w.base, kv)
		}
	}
	return w
}

// writer exports the objects of one writer, and reports whether the export has
// to stop.
func (w *semconvWalk) writer(kind *semconvKind, mw *metricsstore.MetricsWriter) (stop bool) {
	families := mw.Families()
	w.kind = kind
	w.rules = w.rules[:0]
	w.waitingReasons, w.terminatedReasons, w.lbIngress = [2]bool{}, [2]bool{}, false
	for _, f := range families {
		w.rules = append(w.rules, semconvRules[f.Name])
		switch f.Name {
		case "kube_pod_container_status_waiting_reason":
			w.waitingReasons[0] = true
		case "kube_pod_init_container_status_waiting_reason":
			w.waitingReasons[1] = true
		case "kube_pod_container_status_terminated_reason":
			w.terminatedReasons[0] = true
		case "kube_pod_init_container_status_terminated_reason":
			w.terminatedReasons[1] = true
		case "kube_service_status_load_balancer_ingress":
			w.lbIngress = true
		}
	}
	mw.RangeObjects(func(rendered [][]byte) {
		if !stop {
			stop = w.object(families, rendered)
		}
	})
	return stop
}

// object exports one object from its rendered families, and reports whether
// the export has to stop.
func (w *semconvWalk) object(families []metricsstore.FamilyMetadata, rendered [][]byte) (stop bool) {
	w.resetLines()
	for i, family := range families {
		if i >= len(rendered) {
			break
		}
		kind, ok := otlpKindOf(family.Type)
		if !ok {
			continue
		}
		w.b.addLines(rendered[i], func(name []byte, labels []otlpLabel, value float64) bool {
			n, rule := family.Name, w.rules[i]
			if string(name) != n {
				n = string(name)
				rule = semconvRules[n]
			}
			w.addLine(n, family.Help, kind, rule, labels, value)
			return false
		})
	}
	return w.exportLines()
}

// resetLines drops the lines of the previous object.
func (w *semconvWalk) resetLines() {
	w.lines, w.labelBuf, w.containers = w.lines[:0], w.labelBuf[:0], w.containers[:0]
}

// addLine records a line of the object being exported. labels is copied.
func (w *semconvWalk) addLine(name, help string, kind otlpKind, rule semconvRule, labels []otlpLabel, value float64) {
	start := len(w.labelBuf)
	w.labelBuf = append(w.labelBuf, labels...)
	l := semconvLine{name: name, help: help, kind: kind, rule: rule, labels: w.labelBuf[start:len(w.labelBuf):len(w.labelBuf)], value: value}
	// Only pods have containers; other kinds' container labels, e.g. an
	// HPA's target container, are ordinary attributes.
	if c := l.label("container"); c != "" && w.kind.containers {
		l.group = slices.Index(w.containers, c) + 1
		if l.group == 0 {
			w.containers = append(w.containers, c)
			l.group = len(w.containers)
		}
	}
	w.lines = append(w.lines, l)
}

// exportLines exports the object whose lines addLine recorded: its own
// resource, then one per container. It reports whether the export has to
// stop.
func (w *semconvWalk) exportLines() (stop bool) {
	if len(w.lines) == 0 {
		return false
	}

	attrs := w.objectAttributes()
	// The object's own lines, then those of each of its containers.
	slices.SortStableFunc(w.lines, func(a, b semconvLine) int { return a.group - b.group })
	lines := w.lines
	for group := 0; group <= len(w.containers); group++ {
		n := 0
		for n < len(lines) && lines[n].group == group {
			n++
		}
		resourceAttrs, container := attrs, ""
		if group > 0 {
			container = w.containers[group-1]
			resourceAttrs = w.b.attrs.slice(len(attrs) + 1)
			copy(resourceAttrs, attrs)
			resourceAttrs[len(attrs)] = w.b.kv("k8s.container.name", container)
		}
		if w.resource(resourceAttrs, container, lines[:n]) {
			return true
		}
		lines = lines[n:]
	}
	return false
}

// objectAttributes returns the attributes of the object's resource: those of
// kube-state-metrics itself, the object's identity, its labels and
// annotations, and what its info and owner families tell.
func (w *semconvWalk) objectAttributes() []*commonpb.KeyValue {
	b, k := w.b, w.kind
	attrs := make([]*commonpb.KeyValue, 0, len(w.base)+8)
	attrs = append(attrs, w.base...)
	var namespace, name, uid string
	for i := range w.lines {
		l := &w.lines[i]
		if name == "" {
			name = l.label(k.nameLabel)
		}
		if namespace == "" {
			namespace = l.label("namespace")
		}
		if uid == "" {
			uid = l.label("uid")
		}
	}
	if namespace != "" {
		attrs = append(attrs, b.kv("k8s.namespace.name", namespace))
	}
	if name != "" && k.nameKey != "" {
		attrs = append(attrs, b.kv(k.nameKey, name))
	}
	if uid != "" {
		attrs = append(attrs, b.kv(k.uidKey, uid))
	}

	for i := range w.lines {
		l := &w.lines[i]
		switch l.name {
		case "":
		case k.labelsFamily:
			attrs = w.prefixedAttrs(attrs, l, "label_", k.labelPrefix)
		case k.annotationsFamily:
			attrs = w.prefixedAttrs(attrs, l, "annotation_", k.annotationPrefix)
		case k.ownerFamily:
			if owner, ok := semconvOwnerKinds[l.label("owner_kind")]; ok {
				if n := l.label("owner_name"); n != "" && n != "<none>" {
					attrs = append(attrs, b.kv("k8s."+owner+".name", n))
				}
			}
		default:
			for _, a := range k.infoAttrs[l.name] {
				if v := l.label(a.label); v != "" {
					attrs = append(attrs, b.kv(a.attr, v))
				}
			}
		}
	}
	return attrs
}

// prefixedAttrs appends the labels of a _labels or _annotations line as
// attributes, with labelPrefix replaced by attrPrefix.
func (w *semconvWalk) prefixedAttrs(attrs []*commonpb.KeyValue, l *semconvLine, labelPrefix, attrPrefix string) []*commonpb.KeyValue {
	for _, lb := range l.labels {
		if key, ok := strings.CutPrefix(lb.key, labelPrefix); ok {
			attrs = append(attrs, w.b.kv(w.b.intern(attrPrefix, key), lb.value))
		}
	}
	return attrs
}

// resource exports the lines of the object, or of one of its containers, to a
// resource with the given attributes, and reports whether the export has to
// stop.
func (w *semconvWalk) resource(attrs []*commonpb.KeyValue, container string, lines []semconvLine) (stop bool) {
	b, k := w.b, w.kind
	b.openResource(attrs, otlpSchemaURL)
	w.points, w.pointLabels = w.points[:0], w.pointLabels[:0]
	w.defaults(container, lines)

	for i := range lines {
		l := &lines[i]
		if l.name == k.labelsFamily || l.name == k.annotationsFamily {
			// These went into the resource's attributes in full.
			continue
		}
		if l.rule != nil && l.rule(w, l) {
			continue
		}
		if b.addPoint(otlpMetricDesc{name: l.name, help: l.help, kind: l.kind}, w.passThroughLabels(l), l.value) {
			return true
		}
	}
	for _, p := range w.points {
		if b.addPoint(*p.desc, p.labels, p.value) {
			return true
		}
	}
	return false
}

// defaults records the zero-valued points the conventions want reported even
// when kube-state-metrics has no line for them, so that a value that clears
// goes to 0 rather than disappearing. Each is only reported when the family
// it comes from is exported.
func (w *semconvWalk) defaults(container string, lines []semconvLine) {
	if container != "" {
		// An init container's lines come from the init container families,
		// and a container name is unique across both kinds within a pod.
		init := 0
		if slices.ContainsFunc(lines, func(l semconvLine) bool { return strings.HasPrefix(l.name, "kube_pod_init_container_") }) {
			init = 1
		}
		for _, r := range semconvContainerReasons {
			if r.waiting && w.waitingReasons[init] || !r.waiting && w.terminatedReasons[init] {
				w.point(&descContainerStatusReason, "k8s.container.status.reason", r.reason)
			}
		}
		return
	}
	if w.lbIngress {
		// Only services of type LoadBalancer have the metric.
		for i := range lines {
			if lines[i].name == "kube_service_spec_type" && lines[i].label("type") == "LoadBalancer" {
				w.point(&descServiceLoadBalancerIngressCount)
			}
		}
	}
}

// passThroughLabels returns the labels of a line without those its resource
// carries.
func (w *semconvWalk) passThroughLabels(l *semconvLine) []otlpLabel {
	k := w.kind
	info := k.infoAttrs[l.name]
	w.scratch = w.scratch[:0]
	for _, lb := range l.labels {
		switch lb.key {
		case "namespace", "uid", k.nameLabel:
			continue
		case "container":
			if k.containers {
				continue
			}
		}
		if slices.ContainsFunc(info, func(a semconvInfoAttr) bool { return a.label == lb.key }) {
			continue
		}
		w.scratch = append(w.scratch, lb)
	}
	return w.scratch
}

// point returns the mapped data point of a metric and attributes, recording
// a zero-valued one if there is none yet.
func (w *semconvWalk) point(desc *otlpMetricDesc, kv ...string) *semconvPoint {
	for i := range w.points {
		if p := &w.points[i]; p.desc == desc && sameLabels(p.labels, kv) {
			return p
		}
	}
	start := len(w.pointLabels)
	for i := 0; i+1 < len(kv); i += 2 {
		w.pointLabels = append(w.pointLabels, otlpLabel{kv[i], kv[i+1]})
	}
	w.points = append(w.points, semconvPoint{desc: desc, labels: w.pointLabels[start:len(w.pointLabels):len(w.pointLabels)]})
	return &w.points[len(w.points)-1]
}

// sameLabels reports whether labels are the alternating keys and values kv.
func sameLabels(labels []otlpLabel, kv []string) bool {
	if len(labels)*2 != len(kv) {
		return false
	}
	for j, lb := range labels {
		if lb.key != kv[2*j] || lb.value != kv[2*j+1] {
			return false
		}
	}
	return true
}

// A semconvRule maps a line to data points of the conventions' metrics, and
// reports whether it did; a line it does not map is passed through.
type semconvRule func(w *semconvWalk, l *semconvLine) bool

// rename maps a family to a metric, with the line's value and no attributes.
func rename(desc *otlpMetricDesc) semconvRule {
	return func(w *semconvWalk, l *semconvLine) bool {
		w.point(desc).value = l.value
		return true
	}
}

// enum maps a family with one line per value of a label to a metric with the
// value as an attribute.
func enum(desc *otlpMetricDesc, label, attr string) semconvRule {
	return func(w *semconvWalk, l *semconvLine) bool {
		w.point(desc, attr, l.label(label)).value = l.value
		return true
	}
}

// containerState maps one of the families that report a container in a
// state to the state metric.
func containerState(state string) semconvRule {
	return func(w *semconvWalk, l *semconvLine) bool {
		w.point(&descContainerStatusState, "k8s.container.status.state", state).value = l.value
		return true
	}
}

// byResource maps a family with a resource label to a metric per resource;
// lines for other resources are passed through.
func byResource(descs map[string]*otlpMetricDesc) semconvRule {
	return func(w *semconvWalk, l *semconvLine) bool {
		desc, ok := descs[l.label("resource")]
		if ok {
			w.point(desc).value = l.value
		}
		return ok
	}
}

// containerResource maps the request or limit families of containers.
func containerResource(cpu, memory, ephemeralStorage, storage *otlpMetricDesc) semconvRule {
	return byResource(map[string]*otlpMetricDesc{
		"cpu":               cpu,
		"memory":            memory,
		"ephemeral_storage": ephemeralStorage,
		"storage":           storage,
	})
}

// jobFailed maps the count of failed pods. kube_job_status_failed carries it
// only while no known failure reason applies; with one, its lines tell which
// reason applies instead, 0 or 1, and are passed through.
func jobFailed(w *semconvWalk, l *semconvLine) bool {
	if l.label("reason") != "" {
		return false
	}
	w.point(&descJobPodFailed).value = l.value
	return true
}

// hpaTargetMetric maps the CPU target of an HPA. kube-state-metrics does not
// tell a Resource metric named cpu from a custom one of that name, but only
// Resource and ContainerResource metrics take a Utilization target, and none
// takes a Value one, so those lines are passed through.
func hpaTargetMetric(w *semconvWalk, l *semconvLine) bool {
	if l.label("metric_name") != "cpu" {
		return false
	}
	var desc *otlpMetricDesc
	switch l.label("metric_target_type") {
	case "utilization":
		desc = &descHPATargetCPUAverageUtilization
	case "average":
		desc = &descHPATargetCPUAverageValue
	default:
		return false
	}
	if c := l.label("container"); c != "" {
		w.point(desc, "k8s.hpa.metric.type", "ContainerResource", "k8s.container.name", c).value = l.value
	} else {
		w.point(desc, "k8s.hpa.metric.type", "Resource").value = l.value
	}
	return true
}

// semconvQuotas maps the resources of a quota to its hard and used metrics.
// A resource without "requests." or "limits." counts as a request.
var semconvQuotas = map[string][2]*otlpMetricDesc{
	"limits.cpu":                 {&descQuotaCPULimitHard, &descQuotaCPULimitUsed},
	"requests.cpu":               {&descQuotaCPURequestHard, &descQuotaCPURequestUsed},
	"limits.memory":              {&descQuotaMemoryLimitHard, &descQuotaMemoryLimitUsed},
	"requests.memory":            {&descQuotaMemoryRequestHard, &descQuotaMemoryRequestUsed},
	"limits.ephemeral-storage":   {&descQuotaEphemeralStorageLimitHard, &descQuotaEphemeralStorageLimitUsed},
	"requests.ephemeral-storage": {&descQuotaEphemeralStorageRequestHard, &descQuotaEphemeralStorageRequestUsed},
	"requests.storage":           {&descQuotaStorageRequestHard, &descQuotaStorageRequestUsed},
	"persistentvolumeclaims":     {&descQuotaPVCCountHard, &descQuotaPVCCountUsed},
}

// semconvQuotaObjects are the object counts a quota can limit besides
// count/<resource>.
var semconvQuotaObjects = map[string]bool{
	"pods": true, "services": true, "services.loadbalancers": true, "services.nodeports": true,
	"configmaps": true, "secrets": true, "replicationcontrollers": true, "resourcequotas": true,
}

// resourceQuota maps the hard and used amounts of a resource quota. Quotas
// the conventions have no metric for, e.g. of extended resources, are passed
// through.
func resourceQuota(w *semconvWalk, l *semconvLine) bool {
	used := 0
	if l.label("type") == "used" {
		used = 1
	}
	resource := l.label("resource")
	if class, rest, ok := strings.Cut(resource, ".storageclass.storage.k8s.io/"); ok {
		descs, ok := semconvQuotas[rest]
		if ok {
			w.point(descs[used], "k8s.storageclass.name", class).value = l.value
		}
		return ok
	}
	// A quota may set both a resource and its "requests." form, which map to
	// the same metric. The "requests." form is mapped, and the other passed
	// through, whichever comes first.
	if !strings.HasPrefix(resource, "requests.") && !strings.HasPrefix(resource, "limits.") && w.quotaHas(l, "requests."+resource) {
		return false
	}
	if size, ok := strings.CutPrefix(strings.TrimPrefix(resource, "requests."), "hugepages-"); ok {
		// kube-state-metrics reports huge pages in bytes, the metric
		// counts pages.
		page, err := apiresource.ParseQuantity(size)
		if err != nil || page.Sign() <= 0 {
			return false
		}
		w.point([2]*otlpMetricDesc{&descQuotaHugepageCountRequestHard, &descQuotaHugepageCountRequestUsed}[used], "k8s.hugepage.size", size).value = l.value / page.AsApproximateFloat64()
		return true
	}
	descs, ok := semconvQuotas[resource]
	if !ok {
		descs, ok = semconvQuotas["requests."+resource]
	}
	switch {
	case ok:
		w.point(descs[used]).value = l.value
	case strings.HasPrefix(resource, "count/") || semconvQuotaObjects[resource]:
		w.point([2]*otlpMetricDesc{&descQuotaObjectCountHard, &descQuotaObjectCountUsed}[used], "k8s.resourcequota.resource_name", resource).value = l.value
	default:
		return false
	}
	return true
}

// quotaHas reports whether the quota of l also has a line of the same type for
// resource.
func (w *semconvWalk) quotaHas(l *semconvLine, resource string) bool {
	typ := l.label("type")
	for i := range w.lines {
		if o := &w.lines[i]; o.name == l.name && o.label("resource") == resource && o.label("type") == typ {
			return true
		}
	}
	return false
}

func udc(name, unit, help string) otlpMetricDesc {
	return otlpMetricDesc{name: name, unit: unit, help: help, kind: otlpUpDownCounter}
}

func gauge(name, unit, help string) otlpMetricDesc {
	return otlpMetricDesc{name: name, unit: unit, help: help, kind: otlpGauge}
}

// The metrics of the conventions kube-state-metrics has a source for.
var (
	descPodStatusPhase  = udc("k8s.pod.status.phase", "{pod}", "Describes number of K8s Pods that are currently in a given phase.")
	descPodStatusReason = udc("k8s.pod.status.reason", "{pod}", "Describes the number of K8s Pods that are currently in a state for a given reason.")

	descContainerStatusState          = udc("k8s.container.status.state", "{container}", "Describes the number of K8s containers that are currently in a given state.")
	descContainerStatusReason         = udc("k8s.container.status.reason", "{container}", "Describes the number of K8s containers that are currently in a state for a given reason.")
	descContainerReady                = udc("k8s.container.ready", "{container}", "Indicates whether the container is currently marked as ready to accept traffic, based on its readiness probe (1 = ready, 0 = not ready).")
	descContainerRestartCount         = udc("k8s.container.restart.count", "{restart}", "Describes how many times the container has restarted (since the last counter reset).")
	descContainerCPURequest           = udc("k8s.container.cpu.request.desired", "{cpu}", "CPU resource requested as defined by the container spec.")
	descContainerCPULimit             = udc("k8s.container.cpu.limit.desired", "{cpu}", "Maximum CPU resource limit set for the container as defined by the container spec.")
	descContainerMemoryRequest        = udc("k8s.container.memory.request.desired", "By", "Memory resource requested as defined by the container spec.")
	descContainerMemoryLimit          = udc("k8s.container.memory.limit.desired", "By", "Maximum memory resource limit set for the container as defined by the container spec.")
	descContainerEphemeralStorageReq  = udc("k8s.container.ephemeral_storage.request", "By", "Container ephemeral storage request.")
	descContainerEphemeralStorageLim  = udc("k8s.container.ephemeral_storage.limit", "By", "Maximum ephemeral storage resource limit set for the container.")
	descContainerStorageRequest       = udc("k8s.container.storage.request", "By", "Storage resource requested for the container.")
	descContainerStorageLimit         = udc("k8s.container.storage.limit", "By", "Maximum storage resource limit set for the container.")
	descNodeCPUAllocatable            = udc("k8s.node.cpu.allocatable", "{cpu}", "Amount of cpu allocatable on the node.")
	descNodeMemoryAllocatable         = udc("k8s.node.memory.allocatable", "By", "Amount of memory allocatable on the node.")
	descNodeEphemeralStorageAllocatab = udc("k8s.node.ephemeral_storage.allocatable", "By", "Amount of ephemeral-storage allocatable on the node.")
	descNodePodAllocatable            = udc("k8s.node.pod.allocatable", "{pod}", "Amount of pods allocatable on the node.")
	descNodeConditionStatus           = udc("k8s.node.condition.status", "{node}", "Describes the condition of a particular Node.")
	descNamespacePhase                = udc("k8s.namespace.phase", "{namespace}", "Describes number of K8s namespaces that are currently in a given phase.")

	descDeploymentPodDesired      = udc("k8s.deployment.pod.desired", "{pod}", "Number of desired replica pods in this deployment.")
	descDeploymentPodAvailable    = udc("k8s.deployment.pod.available", "{pod}", "Total number of available replica pods (ready for at least minReadySeconds) targeted by this deployment.")
	descReplicaSetPodDesired      = udc("k8s.replicaset.pod.desired", "{pod}", "Number of desired replica pods in this replicaset.")
	descRCPodDesired              = udc("k8s.replicationcontroller.pod.desired", "{pod}", "Number of desired replica pods in this replication controller.")
	descRCPodAvailable            = udc("k8s.replicationcontroller.pod.available", "{pod}", "Total number of available replica pods (ready for at least minReadySeconds) targeted by this replication controller.")
	descStatefulSetPodDesired     = udc("k8s.statefulset.pod.desired", "{pod}", "Number of desired replica pods in this statefulset.")
	descStatefulSetPodReady       = udc("k8s.statefulset.pod.ready", "{pod}", "The number of replica pods created for this statefulset with a Ready Condition.")
	descStatefulSetPodCurrent     = udc("k8s.statefulset.pod.current", "{pod}", "The number of replica pods created by the statefulset controller from the statefulset version indicated by currentRevision.")
	descStatefulSetPodUpdated     = udc("k8s.statefulset.pod.updated", "{pod}", "Number of replica pods created by the statefulset controller from the statefulset version indicated by updateRevision.")
	descStatefulSetPodAvailable   = udc("k8s.statefulset.pod.available", "{pod}", "Total number of available replica pods (ready for at least minReadySeconds) targeted by this statefulset.")
	descDaemonSetCurrentScheduled = udc("k8s.daemonset.node.current_scheduled", "{node}", "Number of nodes that are running at least 1 daemon pod and are supposed to run the daemon pod.")
	descDaemonSetDesiredScheduled = udc("k8s.daemonset.node.desired_scheduled", "{node}", "Number of nodes that should be running the daemon pod (including nodes currently running the daemon pod).")
	descDaemonSetMisscheduled     = udc("k8s.daemonset.node.misscheduled", "{node}", "Number of nodes that are running the daemon pod, but are not supposed to run the daemon pod.")
	descDaemonSetReady            = udc("k8s.daemonset.node.ready", "{node}", "Number of nodes that should be running the daemon pod and have one or more of the daemon pod running and ready.")
	descJobPodActive              = udc("k8s.job.pod.active", "{pod}", "The number of pending and actively running pods for a job.")
	descJobPodFailed              = udc("k8s.job.pod.failed", "{pod}", "The number of pods which reached phase Failed for a job.")
	descJobPodSuccessful          = udc("k8s.job.pod.successful", "{pod}", "The number of pods which reached phase Succeeded for a job.")
	descJobPodDesiredSuccessful   = udc("k8s.job.pod.desired_successful", "{pod}", "The desired number of successfully finished pods the job should be run with.")
	descJobPodMaxParallel         = udc("k8s.job.pod.max_parallel", "{pod}", "The max desired number of pods the job should run at any given time.")
	descCronJobJobActive          = udc("k8s.cronjob.job.active", "{job}", "The number of actively running jobs for a cronjob.")

	descHPAPodDesired                  = udc("k8s.hpa.pod.desired", "{pod}", "Desired number of replica pods managed by this horizontal pod autoscaler, as last calculated by the autoscaler.")
	descHPAPodCurrent                  = udc("k8s.hpa.pod.current", "{pod}", "Current number of replica pods managed by this horizontal pod autoscaler, as last seen by the autoscaler.")
	descHPAPodMax                      = udc("k8s.hpa.pod.max", "{pod}", "The upper limit for the number of replica pods to which the autoscaler can scale up.")
	descHPAPodMin                      = udc("k8s.hpa.pod.min", "{pod}", "The lower limit for the number of replica pods to which the autoscaler can scale down.")
	descHPATargetCPUAverageUtilization = gauge("k8s.hpa.metric.target.cpu.average_utilization", "1", "Target average utilization, in percentage, for CPU resource in HPA config.")
	descHPATargetCPUAverageValue       = gauge("k8s.hpa.metric.target.cpu.average_value", "{cpu}", "Target average value for CPU resource in HPA config.")

	descQuotaCPULimitHard                = udc("k8s.resourcequota.cpu.limit.hard", "{cpu}", "The CPU limits in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaCPULimitUsed                = udc("k8s.resourcequota.cpu.limit.used", "{cpu}", "The CPU limits in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaCPURequestHard              = udc("k8s.resourcequota.cpu.request.hard", "{cpu}", "The CPU requests in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaCPURequestUsed              = udc("k8s.resourcequota.cpu.request.used", "{cpu}", "The CPU requests in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaMemoryLimitHard             = udc("k8s.resourcequota.memory.limit.hard", "By", "The memory limits in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaMemoryLimitUsed             = udc("k8s.resourcequota.memory.limit.used", "By", "The memory limits in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaMemoryRequestHard           = udc("k8s.resourcequota.memory.request.hard", "By", "The memory requests in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaMemoryRequestUsed           = udc("k8s.resourcequota.memory.request.used", "By", "The memory requests in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaEphemeralStorageLimitHard   = udc("k8s.resourcequota.ephemeral_storage.limit.hard", "By", "The sum of local ephemeral storage limits in the namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaEphemeralStorageLimitUsed   = udc("k8s.resourcequota.ephemeral_storage.limit.used", "By", "The sum of local ephemeral storage limits in the namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaEphemeralStorageRequestHard = udc("k8s.resourcequota.ephemeral_storage.request.hard", "By", "The sum of local ephemeral storage requests in the namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaEphemeralStorageRequestUsed = udc("k8s.resourcequota.ephemeral_storage.request.used", "By", "The sum of local ephemeral storage requests in the namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaStorageRequestHard          = udc("k8s.resourcequota.storage.request.hard", "By", "The storage requests in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaStorageRequestUsed          = udc("k8s.resourcequota.storage.request.used", "By", "The storage requests in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaPVCCountHard                = udc("k8s.resourcequota.persistentvolumeclaim_count.hard", "{persistentvolumeclaim}", "The total number of PersistentVolumeClaims that can exist in the namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaPVCCountUsed                = udc("k8s.resourcequota.persistentvolumeclaim_count.used", "{persistentvolumeclaim}", "The total number of PersistentVolumeClaims that can exist in the namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaHugepageCountRequestHard    = udc("k8s.resourcequota.hugepage_count.request.hard", "{hugepage}", "The huge page requests in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaHugepageCountRequestUsed    = udc("k8s.resourcequota.hugepage_count.request.used", "{hugepage}", "The huge page requests in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")
	descQuotaObjectCountHard             = udc("k8s.resourcequota.object_count.hard", "{object}", "The object count limits in a specific namespace. The value represents the configured quota limit of the resource in the namespace.")
	descQuotaObjectCountUsed             = udc("k8s.resourcequota.object_count.used", "{object}", "The object count limits in a specific namespace. The value represents the current observed total usage of the resource in the namespace.")

	descPVCStatusPhase    = udc("k8s.persistentvolumeclaim.status.phase", "{persistentvolumeclaim}", "The current phase of the persistent volume claim.")
	descPVCStorageRequest = udc("k8s.persistentvolumeclaim.storage.request", "By", "The storage requested by the persistent volume claim.")
	descPVStatusPhase     = udc("k8s.persistentvolume.status.phase", "{persistentvolume}", "The current phase of the persistent volume.")
	descPVStorageCapacity = udc("k8s.persistentvolume.storage.capacity", "By", "The storage capacity of the persistent volume.")

	descServiceLoadBalancerIngressCount = gauge("k8s.service.load_balancer.ingress.count", "{ingress}", "Number of load balancer ingress points (external IPs/hostnames) assigned to the service.")
)

// semconvRules maps the families the conventions have a metric for.
var semconvRules map[string]semconvRule

func init() {
	semconvRules = map[string]semconvRule{
		"kube_pod_status_phase":  enum(&descPodStatusPhase, "phase", "k8s.pod.status.phase"),
		"kube_pod_status_reason": enum(&descPodStatusReason, "reason", "k8s.pod.status.reason"),

		"kube_node_status_allocatable": byResource(map[string]*otlpMetricDesc{
			"cpu":               &descNodeCPUAllocatable,
			"memory":            &descNodeMemoryAllocatable,
			"ephemeral_storage": &descNodeEphemeralStorageAllocatab,
			"pods":              &descNodePodAllocatable,
		}),
		"kube_node_status_condition": func(w *semconvWalk, l *semconvLine) bool {
			w.point(&descNodeConditionStatus, "k8s.node.condition.type", l.label("condition"), "k8s.node.condition.status", l.label("status")).value = l.value
			return true
		},

		"kube_namespace_status_phase": func(w *semconvWalk, l *semconvLine) bool {
			w.point(&descNamespacePhase, "k8s.namespace.phase", strings.ToLower(l.label("phase"))).value = l.value
			return true
		},

		"kube_deployment_spec_replicas":                        rename(&descDeploymentPodDesired),
		"kube_deployment_status_replicas_available":            rename(&descDeploymentPodAvailable),
		"kube_replicaset_spec_replicas":                        rename(&descReplicaSetPodDesired),
		"kube_replicationcontroller_spec_replicas":             rename(&descRCPodDesired),
		"kube_replicationcontroller_status_available_replicas": rename(&descRCPodAvailable),
		"kube_statefulset_replicas":                            rename(&descStatefulSetPodDesired),
		"kube_statefulset_status_replicas_ready":               rename(&descStatefulSetPodReady),
		"kube_statefulset_status_replicas_current":             rename(&descStatefulSetPodCurrent),
		"kube_statefulset_status_replicas_updated":             rename(&descStatefulSetPodUpdated),
		"kube_statefulset_status_replicas_available":           rename(&descStatefulSetPodAvailable),
		"kube_daemonset_status_current_number_scheduled":       rename(&descDaemonSetCurrentScheduled),
		"kube_daemonset_status_desired_number_scheduled":       rename(&descDaemonSetDesiredScheduled),
		"kube_daemonset_status_number_misscheduled":            rename(&descDaemonSetMisscheduled),
		"kube_daemonset_status_number_ready":                   rename(&descDaemonSetReady),
		"kube_job_status_active":                               rename(&descJobPodActive),
		"kube_job_status_failed":                               jobFailed,
		"kube_job_status_succeeded":                            rename(&descJobPodSuccessful),
		"kube_job_spec_completions":                            rename(&descJobPodDesiredSuccessful),
		"kube_job_spec_parallelism":                            rename(&descJobPodMaxParallel),
		"kube_cronjob_status_active":                           rename(&descCronJobJobActive),

		"kube_horizontalpodautoscaler_status_desired_replicas": rename(&descHPAPodDesired),
		"kube_horizontalpodautoscaler_status_current_replicas": rename(&descHPAPodCurrent),
		"kube_horizontalpodautoscaler_spec_max_replicas":       rename(&descHPAPodMax),
		"kube_horizontalpodautoscaler_spec_min_replicas":       rename(&descHPAPodMin),
		"kube_horizontalpodautoscaler_spec_target_metric":      hpaTargetMetric,

		"kube_resourcequota": resourceQuota,

		"kube_persistentvolumeclaim_status_phase":                    enum(&descPVCStatusPhase, "phase", "k8s.persistentvolumeclaim.status.phase"),
		"kube_persistentvolumeclaim_resource_requests_storage_bytes": rename(&descPVCStorageRequest),
		"kube_persistentvolume_status_phase":                         enum(&descPVStatusPhase, "phase", "k8s.persistentvolume.status.phase"),
		"kube_persistentvolume_capacity_bytes":                       rename(&descPVStorageCapacity),

		"kube_service_status_load_balancer_ingress": func(w *semconvWalk, l *semconvLine) bool {
			w.point(&descServiceLoadBalancerIngressCount).value += l.value
			return true
		},
	}

	// Containers and init containers map alike; their names are unique
	// within a pod.
	for _, prefix := range []string{"kube_pod_container_", "kube_pod_init_container_"} {
		semconvRules[prefix+"status_running"] = containerState("running")
		semconvRules[prefix+"status_waiting"] = containerState("waiting")
		semconvRules[prefix+"status_terminated"] = containerState("terminated")
		semconvRules[prefix+"status_waiting_reason"] = enum(&descContainerStatusReason, "reason", "k8s.container.status.reason")
		semconvRules[prefix+"status_terminated_reason"] = enum(&descContainerStatusReason, "reason", "k8s.container.status.reason")
		semconvRules[prefix+"status_ready"] = rename(&descContainerReady)
		semconvRules[prefix+"status_restarts_total"] = rename(&descContainerRestartCount)
		semconvRules[prefix+"resource_requests"] = containerResource(&descContainerCPURequest, &descContainerMemoryRequest, &descContainerEphemeralStorageReq, &descContainerStorageRequest)
		semconvRules[prefix+"resource_limits"] = containerResource(&descContainerCPULimit, &descContainerMemoryLimit, &descContainerEphemeralStorageLim, &descContainerStorageLimit)
	}
}
