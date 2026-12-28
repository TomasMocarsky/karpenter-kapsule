package chart_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

const account = "system:serviceaccount:" + namespace + ":karpenter"

var env *testenv.Environment

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	e, err := testenv.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env = e
	defer func() {
		if stopErr := env.Stop(); stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()
	old := nodePool(breakARule)
	old.SetName("old")
	old.SetFinalizers([]string{"example.org/keep"})
	if err := env.Client.Create(context.Background(), old); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

func install(ctx context.Context, t *testing.T) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if err := client.IgnoreAlreadyExists(env.Client.Create(ctx, ns)); err != nil {
		t.Fatalf("create the namespace: %v", err)
	}
	strict := client.WithFieldValidation(env.Client, metav1.FieldValidationStrict)
	for _, doc := range rendered(t, values()) {
		if err := client.IgnoreAlreadyExists(strict.Create(ctx, doc)); err != nil {
			t.Fatalf("the API server refuses %s %s: %v", doc.GetKind(), doc.GetName(), err)
		}
	}
	for ctx.Err() == nil {
		if err := env.Client.Create(ctx, nodeClaim(), client.DryRunAll); refused(err, "only the Karpenter controller") {
			if err := env.Client.Create(ctx, nodePool(breakARule), client.DryRunAll); refused(err, "k8s.scaleway.com/") {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the admission rules never became active")
}

func refused(err error, reason string) bool {
	return (apierrors.IsForbidden(err) || apierrors.IsInvalid(err)) && strings.Contains(err.Error(), reason)
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func classRef() map[string]any {
	return map[string]any{"group": "autoscaling.pepecloud.io", "kind": "KapsuleNodeClass", "name": "default"}
}

func requirement(key string) map[string]any {
	return map[string]any{"key": key, "operator": "In", "values": []any{"x"}}
}

func nodePool(change func(spec map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{
		"limits": map[string]any{"cpu": "8"},
		"template": map[string]any{
			"metadata": map[string]any{},
			"spec":     map[string]any{"nodeClassRef": classRef(), "requirements": []any{requirement("example.org/team")}},
		},
	}
	if change != nil {
		change(spec)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "metadata": map[string]any{"name": "default"}, "spec": spec,
	}}
}

func breakARule(spec map[string]any) {
	spec["template"] = map[string]any{
		"metadata": map[string]any{},
		"spec":     map[string]any{"nodeClassRef": classRef(), "requirements": []any{requirement("k8s.scaleway.com/pool")}},
	}
}

func nodeClaim() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodeClaim", "metadata": map[string]any{"name": "claim"},
		"spec": map[string]any{"nodeClassRef": classRef(), "requirements": []any{requirement("example.org/team")}},
	}}
}

func TestNodePoolRules(t *testing.T) {
	ctx := testContext(t)
	install(ctx, t)
	template := func(spec map[string]any) map[string]any {
		inner, ok := spec["template"].(map[string]any)["spec"].(map[string]any)
		if !ok {
			t.Fatal("the sample NodePool has no template")
		}
		return inner
	}
	taint := []any{map[string]any{"key": "k8s.scaleway.com/x", "effect": "NoSchedule"}}
	cases := []struct {
		name, reason string
		change       func(spec map[string]any)
	}{
		{name: "as is"},
		{name: "memory limit only", change: func(s map[string]any) { s["limits"] = map[string]any{"memory": "64Gi"} }},
		{name: "no limits", change: func(s map[string]any) { delete(s, "limits") }},
		{name: "empty limits", change: func(s map[string]any) { s["limits"] = map[string]any{} }},
		{name: "another limit", change: func(s map[string]any) { s["limits"] = map[string]any{"example.org/gpu": "1"} }},
		{name: "another kind", reason: "KapsuleNodeClass", change: func(s map[string]any) {
			template(s)["nodeClassRef"] = map[string]any{"group": "autoscaling.pepecloud.io", "kind": "ScalewayNodeClass", "name": "default"}
		}},
		{name: "another group", reason: "KapsuleNodeClass", change: func(s map[string]any) {
			template(s)["nodeClassRef"] = map[string]any{"group": "example.org", "kind": "KapsuleNodeClass", "name": "default"}
		}},
		{name: "Scaleway requirement", reason: "k8s.scaleway.com/", change: func(s map[string]any) { template(s)["requirements"] = []any{requirement("k8s.scaleway.com/pool")} }},
		{name: "Scaleway taint", reason: "k8s.scaleway.com/", change: func(s map[string]any) { template(s)["taints"] = taint }},
		{name: "Scaleway startup taint", reason: "k8s.scaleway.com/", change: func(s map[string]any) { template(s)["startupTaints"] = taint }},
		{name: "Scaleway label", reason: "k8s.scaleway.com/", change: func(s map[string]any) {
			if err := unstructured.SetNestedField(s, "y", "template", "metadata", "labels", "k8s.scaleway.com/x"); err != nil {
				t.Fatalf("set the label: %v", err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := env.Client.Create(ctx, nodePool(tc.change), client.DryRunAll)
			if (tc.reason == "" && err != nil) || (tc.reason != "" && !refused(err, tc.reason)) {
				t.Fatalf("create = %v, want a refusal with %q", err, tc.reason)
			}
		})
	}
}

func TestAnOldNodePoolThatBreaksARuleCanStillBeRemoved(t *testing.T) {
	ctx := testContext(t)
	install(ctx, t)
	old := nodePool(nil)
	old.SetName("old")
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(old), old); err != nil {
		t.Fatalf("get: %v", err)
	}
	changed := old.DeepCopy()
	if err := unstructured.SetNestedField(changed.Object, int64(5), "spec", "weight"); err != nil {
		t.Fatalf("set the weight: %v", err)
	}
	if err := env.Client.Update(ctx, changed, client.DryRunAll); !refused(err, "k8s.scaleway.com/") {
		t.Errorf("a change of the spec gets %v, want a refusal", err)
	}
	if err := env.Client.Delete(ctx, old); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(old), old); err != nil {
		t.Fatalf("get while it is deleted: %v", err)
	}
	old.SetFinalizers(nil)
	if err := env.Client.Update(ctx, old); err != nil {
		t.Errorf("the finalizer cannot be removed: %v", err)
	}
}

func TestOnlyTheControllerCreatesNodeClaims(t *testing.T) {
	ctx := testContext(t)
	install(ctx, t)
	config := rest.CopyConfig(env.Config)
	config.Impersonate = rest.ImpersonationConfig{UserName: account, Groups: []string{"system:serviceaccounts", "system:authenticated"}}
	controller, err := client.New(config, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if err := controller.Create(ctx, nodeClaim(), client.DryRunAll); err != nil {
		t.Errorf("the controller cannot create a NodeClaim: %v", err)
	}
	if err := env.Client.Create(ctx, nodeClaim(), client.DryRunAll); !refused(err, "only the Karpenter controller") {
		t.Errorf("a cluster admin gets %v, want a refusal", err)
	}
}

func TestTheAccountReadsNoSecretsAndGrantsNoRights(t *testing.T) {
	ctx := testContext(t)
	install(ctx, t)
	cases := []struct {
		verb, group, resource, sub, namespace string
		allowed                               bool
	}{
		{verb: "create", group: "karpenter.sh", resource: "nodeclaims", allowed: true},
		{verb: "patch", group: "autoscaling.pepecloud.io", resource: "kapsulenodeclasses", sub: "status", allowed: true},
		{verb: "create", group: "coordination.k8s.io", resource: "leases", namespace: namespace, allowed: true},
		{verb: "patch", group: "autoscaling.pepecloud.io", resource: "kapsulenodeclasses"},
		{verb: "get", resource: "secrets"},
		{verb: "get", resource: "secrets", namespace: namespace},
		{verb: "create", resource: "secrets", namespace: "kube-system"},
		{verb: "create", resource: "pods"},
		{verb: "patch", resource: "pods"},
		{verb: "update", resource: "nodes"},
		{verb: "create", resource: "pods", sub: "exec"},
		{verb: "create", resource: "serviceaccounts", sub: "token"},
		{verb: "create", group: "rbac.authorization.k8s.io", resource: "clusterrolebindings"},
		{verb: "delete", group: "coordination.k8s.io", resource: "leases", namespace: "kube-system"},
		{verb: "update", group: "admissionregistration.k8s.io", resource: "validatingadmissionpolicies"},
	}
	for _, tc := range cases {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               account,
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: tc.verb, Group: tc.group, Resource: tc.resource, Subresource: tc.sub, Namespace: tc.namespace},
		}}
		if err := env.Client.Create(ctx, review); err != nil || review.Status.Allowed != tc.allowed {
			t.Errorf("%s %s/%s in %q: allowed %v, %v; want %v", tc.verb, tc.resource, tc.sub, tc.namespace, review.Status.Allowed, err, tc.allowed)
		}
	}
}

func rights(t *testing.T, docs []*unstructured.Unstructured, scope func(kind, name, ns string) string) []string {
	t.Helper()
	var out []string
	for _, doc := range docs {
		where := ""
		if doc.GetKind() == "ClusterRole" || doc.GetKind() == "Role" {
			where = scope(doc.GetKind(), doc.GetName(), doc.GetNamespace())
		}
		if where == "" {
			continue
		}
		role := &rbacv1.ClusterRole{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(doc.Object, role); err != nil {
			t.Fatalf("decode %s: %v", doc.GetName(), err)
		}
		for _, rule := range role.Rules {
			if len(rule.NonResourceURLs) > 0 {
				out = append(out, fmt.Sprintf("%s URLs %v %v", where, rule.NonResourceURLs, rule.Verbs))
			}
			names := rule.ResourceNames
			if len(names) == 0 {
				names = []string{"any"}
			}
			for _, group := range rule.APIGroups {
				for _, resource := range rule.Resources {
					for _, name := range names {
						for _, verb := range rule.Verbs {
							out = append(out, strings.Join([]string{where, group, resource, name, verb}, " "))
						}
					}
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestTheRightsAreThoseOfUpstreamKarpenterPlusOurOwnKind(t *testing.T) {
	dir, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/karpenter").Output()
	if err != nil {
		t.Fatalf("find the core module: %v", err)
	}
	out, err := helm(t, filepath.Join(strings.TrimSpace(string(dir)), "kwok", "charts"))
	if err != nil {
		t.Fatalf("render the upstream chart: %v", err)
	}
	upstream := rights(t, documents(t, out), func(kind, name, ns string) string {
		if kind == "ClusterRole" && !strings.HasSuffix(name, "-core") {
			return ""
		}
		return kind + ":" + ns
	})
	ours := rights(t, rendered(t, values()), func(kind, name, ns string) string {
		if name == "karpenter-kapsule-admin" {
			return ""
		}
		return kind + ":" + ns
	})
	if len(upstream) < 80 {
		t.Fatalf("found %d upstream rights, the comparison is broken", len(upstream))
	}
	leftOut := []string{
		"ClusterRole:  nodes any create",
		"ClusterRole:  nodes any update",
		"ClusterRole:  nodes/status any patch",
		"ClusterRole:  pods any patch",
		"ClusterRole:  pods any update",
		"ClusterRole: autoscaling.x-k8s.io capacitybuffers any patch",
		"ClusterRole: autoscaling.x-k8s.io capacitybuffers any update",
		"ClusterRole: autoscaling.x-k8s.io capacitybuffers/status any patch",
		"ClusterRole: autoscaling.x-k8s.io capacitybuffers/status any update",
		"Role:kube-system  services kube-dns get",
	}
	added := []string{
		"ClusterRole: autoscaling.pepecloud.io kapsulenodeclasses any get",
		"ClusterRole: autoscaling.pepecloud.io kapsulenodeclasses any list",
		"ClusterRole: autoscaling.pepecloud.io kapsulenodeclasses any watch",
		"ClusterRole: autoscaling.pepecloud.io kapsulenodeclasses/status any patch",
	}
	minus := func(a, b []string) []string {
		return slices.DeleteFunc(slices.Clone(a), func(s string) bool { return slices.Contains(b, s) })
	}
	if got := minus(upstream, ours); !slices.Equal(got, leftOut) {
		t.Errorf("upstream rights we lack = %q, want %q", got, leftOut)
	}
	if got := minus(ours, upstream); !slices.Equal(got, added) {
		t.Errorf("rights upstream does not have = %q, want %q", got, added)
	}
}

var yamlBlock = regexp.MustCompile("(?s)```yaml\n(.*?)```")

var placeholders = strings.NewReplacer(
	"YOUR_CLUSTER_NAME", "my-cluster",
	"YOUR_CLUSTER_ID", "11111111-1111-1111-1111-111111111111",
	"YOUR_PROJECT_ID", "22222222-2222-2222-2222-222222222222",
	"YOUR_SECURITY_GROUP_ID", "33333333-3333-3333-3333-333333333333",
	"YOUR_REGION", "fr-par",
	"YOUR_ZONE", "fr-par-1",
)

func filled(data []byte) []byte {
	return []byte(placeholders.Replace(string(data)))
}

func TestTheExamplesInTheDocsWork(t *testing.T) {
	ctx := testContext(t)
	install(ctx, t)
	var docs []byte
	for _, name := range []string{"docs/install.md", "README.md"} {
		data, err := os.ReadFile(filepath.Join(moduleRoot(t), name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		docs = append(docs, filled(data)...)
	}
	strict := client.WithFieldValidation(env.Client, metav1.FieldValidationStrict)
	seen := map[string]int{}
	for _, block := range yamlBlock.FindAllSubmatch(docs, -1) {
		if !strings.Contains(string(block[1]), "\nkind: ") {
			seen["values"]++
			path := filepath.Join(t.TempDir(), "values.yaml")
			if err := os.WriteFile(path, block[1], 0o600); err != nil {
				t.Fatalf("write the values: %v", err)
			}
			if _, err := helm(t, filepath.Join(moduleRoot(t), "chart"), "--values", path); err != nil {
				t.Errorf("the chart refuses the values of the docs: %v", err)
			}
			continue
		}
		for _, doc := range documents(t, block[1]) {
			seen[doc.GetKind()]++
			if err := strict.Create(ctx, doc, client.DryRunAll); err != nil {
				t.Errorf("the API server refuses the %s of the docs: %v", doc.GetKind(), err)
			}
		}
	}
	for kind, want := range map[string]int{"values": 1, "KapsuleNodeClass": 2, "NodePool": 2, "Deployment": 1} {
		if seen[kind] != want {
			t.Errorf("the docs have %d examples of %s, want %d", seen[kind], kind, want)
		}
	}
}

func TestTheSamplesAndTheClusterTestsAreAccepted(t *testing.T) {
	ctx := testContext(t)
	install(ctx, t)
	strict := client.WithFieldValidation(env.Client, metav1.FieldValidationStrict)
	for dir, want := range map[string]int{"samples": 3, "test/e2e": 9} {
		paths, err := filepath.Glob(filepath.Join(moduleRoot(t), dir, "*.yaml"))
		if err != nil {
			t.Fatalf("list %s: %v", dir, err)
		}
		if len(paths) != want {
			t.Errorf("%s has %d files, want %d", dir, len(paths), want)
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			for _, doc := range documents(t, filled(data)) {
				if doc.GetNamespace() != "" {
					doc.SetNamespace("default")
				}
				if err := strict.Create(ctx, doc, client.DryRunAll); err != nil {
					t.Errorf("%s: the API server refuses the %s: %v", path, doc.GetKind(), err)
				}
			}
		}
	}
}
