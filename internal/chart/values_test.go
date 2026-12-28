package chart_test

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func leaves(prefix string, value any, into map[string]bool) {
	if m, ok := value.(map[string]any); ok && len(m) > 0 {
		for key, child := range m {
			leaves(prefix+"."+key, child, into)
		}
		return
	}
	into[prefix[1:]] = true
}

func TestEveryValueChangesTheChart(t *testing.T) {
	const monitored = `metrics={"allowedNamespace":"monitoring","serviceMonitor":{"enabled":true}}`
	changes := map[string]string{
		"replicas":                         `replicas=3`,
		"image.repository":                 `image.repository="registry.example.org/other"`,
		"image.tag":                        `image.tag="other"`,
		"image.digest":                     `image.digest="` + digest + `"`,
		"image.pullPolicy":                 `image.pullPolicy="Always"`,
		"imagePullSecrets":                 `imagePullSecrets=[{"name":"other"}]`,
		"credentialsSecret":                `credentialsSecret="other"`,
		"settings.clusterName":             `settings.clusterName="other"`,
		"settings.clusterID":               `settings.clusterID="` + project + `"`,
		"settings.region":                  `settings.region="nl-ams"`,
		"settings.projectID":               `settings.projectID="` + cluster + `"`,
		"settings.logLevel":                `settings.logLevel="error"`,
		"settings.featureGates.nodeRepair": `settings.featureGates.nodeRepair=true`,
		"resources.requests.cpu":           `resources.requests.cpu="2"`,
		"resources.requests.memory":        `resources.requests.memory="2Gi"`,
		"resources.limits.memory":          `resources.limits.memory="2Gi"`,
		"serviceAccount.annotations":       `serviceAccount.annotations={"a":"b"}`,
		"additionalLabels":                 `additionalLabels={"a":"b"}`,
		"podLabels":                        `podLabels={"a":"b"}`,
		"podAnnotations":                   `podAnnotations={"a":"b"}`,
		"priorityClassName":                `priorityClassName="other"`,
		"nodeSelector.kubernetes.io/os":    `nodeSelector={"a":"b"}`,
		"tolerations":                      `tolerations=[]`,
		"topologySpreadConstraints":        `topologySpreadConstraints=[]`,
		"metrics.allowedNamespace":         `metrics.allowedNamespace="monitoring"`,
		"metrics.serviceMonitor.enabled":   monitored,
		"metrics.serviceMonitor.additionalLabels": `metrics={"allowedNamespace":"monitoring","serviceMonitor":` +
			`{"enabled":true,"additionalLabels":{"a":"b"}}}`,
	}
	chart := filepath.Join(moduleRoot(t), "chart")
	data, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		t.Fatalf("read the values: %v", err)
	}
	var defaults map[string]any
	if err := yaml.UnmarshalStrict(data, &defaults); err != nil {
		t.Fatalf("decode the values: %v", err)
	}
	found := map[string]bool{}
	leaves("", defaults, found)
	if got, want := slices.Sorted(maps.Keys(found)), slices.Sorted(maps.Keys(changes)); !slices.Equal(got, want) {
		t.Fatalf("values.yaml has %q, this test knows %q", got, want)
	}
	var required []string
	for key, value := range values() {
		if key != "image.repository" && key != "image.digest" {
			required = append(required, "--set-json", key+`="`+value+`"`)
		}
	}
	draw := func(change string) []byte {
		out, err := helm(t, chart, append(slices.Clone(required), "--set-json", change)...)
		if err != nil {
			t.Errorf("the chart refuses %s: %v", change, err)
		}
		return out
	}
	plain := draw(`replicas=2`)
	before := map[string][]byte{
		"metrics.serviceMonitor.enabled":          draw(changes["metrics.allowedNamespace"]),
		"metrics.serviceMonitor.additionalLabels": draw(monitored),
	}
	for key, change := range changes {
		old, ok := before[key]
		if !ok {
			old = plain
		}
		if bytes.Equal(draw(change), old) {
			t.Errorf("%s changes nothing", key)
		}
	}
}

func TestTheImageFollowsTheChart(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(moduleRoot(t), "chart", "Chart.yaml"))
	if err != nil {
		t.Fatalf("read the chart: %v", err)
	}
	var chart struct {
		AppVersion string `json:"appVersion"`
	}
	if err := yaml.Unmarshal(data, &chart); err != nil || chart.AppVersion == "" {
		t.Fatalf("appVersion = %q, %v", chart.AppVersion, err)
	}
	const ours = "docker.io/pepecloud/karpenter-kapsule"
	for name, c := range map[string]struct{ tag, digest, want string }{
		"nothing": {"", "", ours + ":" + chart.AppVersion},
		"tag":     {"dev", "", ours + ":dev"},
		"digest":  {"", digest, ours + "@" + digest},
		"both":    {"dev", digest, ours + "@" + digest},
	} {
		set := with(map[string]string{"image.tag": c.tag, "image.digest": c.digest})
		delete(set, "image.repository")
		if got := find[appsv1.Deployment](t, rendered(t, set), "Deployment").Spec.Template.Spec.Containers[0].Image; got != c.want {
			t.Errorf("%s: image = %s, want %s", name, got, c.want)
		}
	}
}

func TestLabelsOfTheUserKeepTheSelector(t *testing.T) {
	docs := rendered(t, with(map[string]string{
		"additionalLabels.team": "a", "podLabels.color": "b", "metrics.allowedNamespace": "monitoring", "metrics.serviceMonitor.enabled": "true",
	}))
	for _, doc := range docs {
		if doc.GetLabels()["team"] != "a" {
			t.Errorf("%s %s has no label of the user", doc.GetKind(), doc.GetName())
		}
	}
	d := find[appsv1.Deployment](t, docs, "Deployment")
	plain := find[appsv1.Deployment](t, rendered(t, values()), "Deployment").Spec.Selector
	if !reflect.DeepEqual(d.Spec.Selector, plain) || d.Spec.Template.Labels["color"] != "b" {
		t.Errorf("selector %v on pods %v, want the selector %v", d.Spec.Selector, d.Spec.Template.Labels, plain)
	}
	for key, value := range plain.MatchLabels {
		if d.Spec.Template.Labels[key] != value {
			t.Errorf("the pods lost the label %s", key)
		}
	}
}

func TestTheCopiesPreferDifferentZones(t *testing.T) {
	d := find[appsv1.Deployment](t, rendered(t, values()), "Deployment")
	want := []corev1.TopologySpreadConstraint{{
		MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.ScheduleAnyway,
		LabelSelector: &metav1.LabelSelector{MatchLabels: d.Spec.Selector.MatchLabels},
	}}
	if got := d.Spec.Template.Spec.TopologySpreadConstraints; !reflect.DeepEqual(got, want) {
		t.Errorf("spread = %+v, want %+v", got, want)
	}
}

func TestPrometheusFindsTheMetrics(t *testing.T) {
	docs := rendered(t, with(map[string]string{
		"metrics.allowedNamespace": "monitoring", "metrics.serviceMonitor.enabled": "true", "metrics.serviceMonitor.additionalLabels.release": "prometheus",
	}))
	service := find[corev1.Service](t, docs, "Service")
	i := slices.IndexFunc(docs, func(u *unstructured.Unstructured) bool { return u.GetKind() == "ServiceMonitor" })
	if i < 0 || docs[i].GetLabels()["release"] != "prometheus" {
		t.Fatal("no ServiceMonitor with the label of the user")
	}
	selected, _, err := unstructured.NestedStringMap(docs[i].Object, "spec", "selector", "matchLabels")
	if err != nil || len(selected) == 0 {
		t.Fatalf("selector = %v, %v", selected, err)
	}
	for key, value := range selected {
		if service.Labels[key] != value {
			t.Errorf("the Service has no label %s=%s", key, value)
		}
	}
	endpoints, _, err := unstructured.NestedSlice(docs[i].Object, "spec", "endpoints")
	if err != nil || len(endpoints) != 1 || !reflect.DeepEqual(endpoints[0], map[string]any{"port": service.Spec.Ports[0].Name}) {
		t.Errorf("endpoints = %v, %v; want the port %s", endpoints, err, service.Spec.Ports[0].Name)
	}
}

func TestAdminsOfTheClusterManageKarpenter(t *testing.T) {
	docs := rendered(t, values())
	i := slices.IndexFunc(docs, func(u *unstructured.Unstructured) bool { return u.GetName() == "karpenter-kapsule-admin" })
	if i < 0 {
		t.Fatal("the chart has no role for admins")
	}
	role := find[rbacv1.ClusterRole](t, docs[i:i+1], "ClusterRole")
	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"karpenter.sh"}, Resources: []string{"nodepools"}, Verbs: all},
		{APIGroups: []string{"autoscaling.pepecloud.io"}, Resources: []string{"kapsulenodeclasses"}, Verbs: all},
		{APIGroups: []string{"karpenter.sh"}, Resources: []string{"nodeclaims"}, Verbs: []string{"get", "list", "watch", "delete"}},
	}
	if role.Labels["rbac.authorization.k8s.io/aggregate-to-admin"] != "true" || !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("role = %+v, want %+v", role, want)
	}
}
