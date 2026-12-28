package chart_test

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/karpenter/pkg/apis"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/yaml"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

const (
	namespace = "karpenter"
	digest    = "sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a"
	project   = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"
	cluster   = "3e1c5a52-0b1d-4f0e-8c55-6a1f2b3c4d5e"
)

func values() map[string]string {
	return map[string]string{
		"image.repository":     "registry.example.org/karpenter-kapsule",
		"image.digest":         digest,
		"credentialsSecret":    "karpenter-key",
		"settings.clusterName": "prod",
		"settings.clusterID":   cluster,
		"settings.region":      "fr-par",
		"settings.projectID":   project,
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	root, err := testenv.ModuleRoot()
	if err != nil {
		t.Fatalf("module root: %v", err)
	}
	return root
}

func helm(t *testing.T, chart string, args ...string) ([]byte, error) {
	t.Helper()
	bin := os.Getenv("HELM")
	if bin == "" {
		bin = filepath.Join(moduleRoot(t), "bin", "helm")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("helm not found: run make helm or set HELM: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), bin, append([]string{"template", "karpenter", chart, "--namespace", namespace, "--kube-version", "1.36.0"}, args...)...)
	home := t.TempDir()
	cmd.Env = []string{"HOME=" + home, "XDG_CACHE_HOME=" + home, "XDG_CONFIG_HOME=" + home, "XDG_DATA_HOME=" + home}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out, fmt.Errorf("%w: %s", err, exit.Stderr)
	}
	return out, err
}

func render(t *testing.T, set map[string]string) ([]*unstructured.Unstructured, error) {
	t.Helper()
	var args []string
	for key, value := range set {
		args = append(args, "--set", key+"="+value)
	}
	out, err := helm(t, filepath.Join(moduleRoot(t), "chart"), args...)
	if err != nil {
		return nil, err
	}
	return documents(t, out), nil
}

func documents(t *testing.T, data []byte) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for {
		raw, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("split the documents: %v", err)
		}
		u := &unstructured.Unstructured{}
		if err := yaml.UnmarshalStrict(raw, &u.Object); err != nil {
			t.Fatalf("decode: %v\n%s", err, raw)
		}
		if len(u.Object) > 0 {
			out = append(out, u)
		}
	}
}

func rendered(t *testing.T, set map[string]string) []*unstructured.Unstructured {
	t.Helper()
	docs, err := render(t, set)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return docs
}

func find[T any](t *testing.T, docs []*unstructured.Unstructured, kind string) *T {
	t.Helper()
	var found []*T
	for _, doc := range docs {
		if doc.GetKind() != kind {
			continue
		}
		obj := new(T)
		if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(doc.Object, obj, true); err != nil {
			t.Fatalf("decode %s %s: %v", kind, doc.GetName(), err)
		}
		found = append(found, obj)
	}
	if len(found) != 1 {
		t.Fatalf("the chart has %d objects of kind %s, want one", len(found), kind)
	}
	return found[0]
}

func with(change map[string]string) map[string]string {
	set := values()
	for key, value := range change {
		set[key] = value
	}
	return set
}

func TestTheControllerNeverRunsOnItsOwnNodes(t *testing.T) {
	pod := find[appsv1.Deployment](t, rendered(t, values()), "Deployment").Spec.Template.Spec
	want := []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "karpenter.sh/nodepool", Operator: corev1.NodeSelectorOpDoesNotExist}}}}
	if got := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms; !reflect.DeepEqual(got, want) {
		t.Errorf("node affinity = %+v, want %+v", got, want)
	}
	if _, err := render(t, with(map[string]string{"affinity.nodeAffinity": "null"})); err == nil {
		t.Error("a value can change the affinity")
	}
}

func TestTwoCopiesSurviveTheLossOfANode(t *testing.T) {
	docs := rendered(t, values())
	deployment := find[appsv1.Deployment](t, docs, "Deployment")
	labels := deployment.Spec.Template.Labels
	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 2 || !reflect.DeepEqual(deployment.Spec.Selector.MatchLabels, labels) {
		t.Errorf("replicas %v with selector %v on pods %v, want two selected copies", deployment.Spec.Replicas, deployment.Spec.Selector, labels)
	}
	apart := deployment.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(apart) != 1 || apart[0].TopologyKey != corev1.LabelHostname || !reflect.DeepEqual(apart[0].LabelSelector.MatchLabels, labels) {
		t.Errorf("pod anti-affinity = %+v, want one node per copy", apart)
	}
	if update := deployment.Spec.Strategy.RollingUpdate; update.MaxSurge.IntValue() != 0 || update.MaxUnavailable.IntValue() != 1 {
		t.Errorf("rolling update = %+v: an extra copy finds no free node on a pool of two", update)
	}
	budget := find[policyv1.PodDisruptionBudget](t, docs, "PodDisruptionBudget")
	if budget.Spec.MaxUnavailable == nil || budget.Spec.MaxUnavailable.IntValue() != 1 || budget.Spec.MinAvailable != nil || !reflect.DeepEqual(budget.Spec.Selector.MatchLabels, labels) {
		t.Errorf("disruption budget = %+v, want at most one copy down", budget.Spec)
	}
}

func TestThePodIsLockedDown(t *testing.T) {
	pod := find[appsv1.Deployment](t, rendered(t, values()), "Deployment").Spec.Template.Spec
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || pod.HostNetwork || pod.HostPID || pod.HostIPC {
		t.Fatalf("pod = %+v, want one container and nothing of the host", pod)
	}
	c := pod.Containers[0]
	if s := pod.SecurityContext; s.RunAsNonRoot == nil || !*s.RunAsNonRoot || s.RunAsUser == nil || *s.RunAsUser == 0 || s.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod security context = %+v", s)
	}
	if s := c.SecurityContext; s.Privileged != nil || s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation || s.ReadOnlyRootFilesystem == nil || !*s.ReadOnlyRootFilesystem ||
		!slices.Equal(s.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(s.Capabilities.Add) != 0 {
		t.Errorf("container security context = %+v", s)
	}
	if c.Image != "registry.example.org/karpenter-kapsule@"+digest {
		t.Errorf("image = %s, want it by digest", c.Image)
	}
}

func TestTheKeyIsMountedAsTwoFilesAndNowhereElse(t *testing.T) {
	pod := find[appsv1.Deployment](t, rendered(t, values()), "Deployment").Spec.Template.Spec
	mode := int32(0o440)
	want := []corev1.Volume{{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: "karpenter-key", DefaultMode: &mode,
		Items: []corev1.KeyToPath{{Key: "SCW_ACCESS_KEY", Path: "SCW_ACCESS_KEY"}, {Key: "SCW_SECRET_KEY", Path: "SCW_SECRET_KEY"}},
	}}}}
	if !reflect.DeepEqual(pod.Volumes, want) {
		t.Errorf("volumes = %+v, want %+v", pod.Volumes, want)
	}
	c := pod.Containers[0]
	if mounts := []corev1.VolumeMount{{Name: "credentials", MountPath: "/etc/scaleway", ReadOnly: true}}; !reflect.DeepEqual(c.VolumeMounts, mounts) {
		t.Errorf("mounts = %+v, want %+v", c.VolumeMounts, mounts)
	}
	if len(c.EnvFrom) != 0 {
		t.Errorf("envFrom = %+v, want none", c.EnvFrom)
	}
	for _, env := range c.Env {
		if strings.HasPrefix(env.Name, "SCW_") || (env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil) {
			t.Errorf("environment variable %s can carry a key", env.Name)
		}
	}
}

func TestTheControllerAcceptsTheArgumentsOfTheChart(t *testing.T) {
	for _, name := range []string{"CLUSTER_NAME", "SCW_DEBUG", "SCALEWAY_FEATURE_GATES", "SCALEWAY_PROJECT_ID"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
	args := find[appsv1.Deployment](t, rendered(t, with(map[string]string{"settings.logLevel": "debug"})), "Deployment").Spec.Template.Spec.Containers[0].Args
	set := &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("controller", flag.ContinueOnError)}
	set.SetOutput(io.Discard)
	core, provider := &coreoptions.Options{}, &options.Options{}
	core.AddFlags(set)
	provider.AddFlags(set)
	if err := provider.Parse(set, args...); err != nil {
		t.Fatalf("the controller refuses %q: %v", args, err)
	}
	want := options.Options{ClusterName: "prod", ProjectID: project, Backend: options.BackendKapsule, ClusterID: cluster, Region: "fr-par", CredentialsDir: "/etc/scaleway"}
	if !reflect.DeepEqual(*provider, want) || core.LogLevel != "debug" {
		t.Fatalf("the controller reads %+v and log level %s, want %+v and debug", *provider, core.LogLevel, want)
	}
}

func TestNodeRepairIsOffUnlessTheUserAsksForIt(t *testing.T) {
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		set := values()
		if value != "" {
			set = with(map[string]string{"settings.featureGates.nodeRepair": value})
		}
		flags := &coreoptions.FlagSet{FlagSet: flag.NewFlagSet("controller", flag.ContinueOnError)}
		flags.SetOutput(io.Discard)
		core := &coreoptions.Options{}
		core.AddFlags(flags)
		(&options.Options{}).AddFlags(flags)
		args := find[appsv1.Deployment](t, rendered(t, set), "Deployment").Spec.Template.Spec.Containers[0].Args
		if err := core.Parse(flags, args...); err != nil {
			t.Fatalf("Karpenter refuses %q: %v", args, err)
		}
		if core.FeatureGates.NodeRepair != want || !core.FeatureGates.ReservedCapacity {
			t.Errorf("value %q gives the switches %+v, want NodeRepair %t and the others untouched", value, core.FeatureGates, want)
		}
	}
}

func TestOnlyTheNamedNamespaceReadsTheMetrics(t *testing.T) {
	policy := find[networkingv1.NetworkPolicy](t, rendered(t, values()), "NetworkPolicy")
	if len(policy.Spec.Ingress) != 0 || !slices.Equal(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Errorf("policy without a namespace = %+v, want everything closed", policy.Spec)
	}
	docs := rendered(t, with(map[string]string{"metrics.allowedNamespace": "monitoring"}))
	policy = find[networkingv1.NetworkPolicy](t, docs, "NetworkPolicy")
	labels := find[appsv1.Deployment](t, docs, "Deployment").Spec.Template.Labels
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].From) != 1 || len(policy.Spec.Ingress[0].Ports) != 1 || !reflect.DeepEqual(policy.Spec.PodSelector.MatchLabels, labels) {
		t.Fatalf("policy = %+v, want one source and one port", policy.Spec)
	}
	from, port := policy.Spec.Ingress[0].From[0], policy.Spec.Ingress[0].Ports[0].Port.IntValue()
	if from.NamespaceSelector == nil || !reflect.DeepEqual(from.NamespaceSelector.MatchLabels, map[string]string{corev1.LabelMetadataName: "monitoring"}) || from.IPBlock != nil || port != 8080 {
		t.Errorf("policy lets %+v in on port %d, want the namespace monitoring on 8080", from, port)
	}
}

func TestBadValuesAreRefused(t *testing.T) {
	cases := map[string]map[string]string{
		"no key Secret":             {"credentialsSecret": ""},
		"no image":                  {"image.repository": ""},
		"unknown pull policy":       {"image.pullPolicy": "Sometimes"},
		"no memory limit":           {"resources.limits.memory": "null"},
		"another service account":   {"serviceAccount.name": "other"},
		"another selector":          {`podLabels.app\.kubernetes\.io/name`: "other"},
		"a label of the chart":      {`additionalLabels.helm\.sh/chart`: "other"},
		"a looser pod":              {"securityContext.privileged": "true"},
		"metrics nobody may read":   {"metrics.serviceMonitor.enabled": "true"},
		"short digest":              {"image.digest": "sha256:3e9f"},
		"no cluster name":           {"settings.clusterName": ""},
		"cluster ID with a region":  {"settings.clusterID": "fr-par/" + cluster},
		"no cluster ID":             {"settings.clusterID": ""},
		"a zone as region":          {"settings.region": "fr-par-1"},
		"project ID in upper case":  {"settings.projectID": strings.ToUpper(project)},
		"a pool limit":              {"settings.maxPools": "20"},
		"no copies":                 {"replicas": "0"},
		"unknown log level":         {"settings.logLevel": "loud"},
		"misspelled setting":        {"settings.clusterId": cluster},
		"unknown switch":            {"settings.featureGates.nodeRepairs": "true"},
		"a switch that is a word":   {"settings.featureGates.nodeRepair": "maybe"},
		"key in the values":         {"credentials.secretKey": "x"},
		"extra environment":         {"controller.env[0].name": "SCW_DEBUG"},
		"argument through the name": {"settings.clusterName": "prod --region=nl-ams"},
		"namespace is a pattern":    {"metrics.allowedNamespace": "*"},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := render(t, with(change)); err == nil {
				t.Fatalf("the chart accepts %v", change)
			}
		})
	}
}

func TestTheChartCarriesTheDefinitionsOfThisVersion(t *testing.T) {
	root := moduleRoot(t)
	ours, err := os.ReadFile(filepath.Join(root, "config", "crd", "bases", "autoscaling.pepecloud.io_kapsulenodeclasses.yaml"))
	if err != nil {
		t.Fatalf("read our CRD: %v", err)
	}
	want := map[string][]byte{
		"autoscaling.pepecloud.io_kapsulenodeclasses.yaml": ours,
		"karpenter.sh_nodepools.yaml":                      apis.NodePoolCRD,
		"karpenter.sh_nodeclaims.yaml":                     apis.NodeClaimCRD,
		"karpenter.sh_nodeoverlays.yaml":                   apis.NodeOverlayCRD,
		"autoscaling.x-k8s.io_capacitybuffers.yaml":        apis.CapacityBufferCRD,
	}
	entries, err := os.ReadDir(filepath.Join(root, "chart", "crds"))
	if err != nil || len(entries) != len(want) {
		t.Fatalf("chart/crds has %d files, %v; want %d", len(entries), err, len(want))
	}
	for _, entry := range entries {
		got, err := os.ReadFile(filepath.Join(root, "chart", "crds", entry.Name()))
		kept := "\n  annotations:\n    argocd.argoproj.io/sync-options: Prune=false,Delete=false\n"
		source := strings.Replace(string(want[entry.Name()]), "\n  annotations:\n", kept, 1)
		if err != nil || !strings.Contains(source, kept) || string(got) != source {
			t.Errorf("chart/crds/%s differs from its source (%v): run make chart-crds", entry.Name(), err)
		}
	}
}

func TestTheControllerUsesTheDNSOfTheCluster(t *testing.T) {
	d := find[appsv1.Deployment](t, rendered(t, values()), "Deployment")
	if got := d.Spec.Template.Spec.DNSPolicy; got != corev1.DNSClusterFirst {
		t.Errorf("dnsPolicy = %q; on Kapsule pods cannot reach the name server of the node", got)
	}
}

func TestTheChartAndTheReadmeNameTheCoreVersion(t *testing.T) {
	root := moduleRoot(t)
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(data)
	}
	core := regexp.MustCompile(`sigs\.k8s\.io/karpenter v(\S+)`).FindStringSubmatch(read("go.mod"))
	if core == nil {
		t.Fatal("go.mod does not name the core")
	}
	for name, want := range map[string]string{"chart/Chart.yaml": "Karpenter core " + core[1], "README.md": "| `0.1.0` | 1.31 or newer | " + core[1] + " |"} {
		if !strings.Contains(read(name), want) {
			t.Errorf("%s does not say %q", name, want)
		}
	}
}
