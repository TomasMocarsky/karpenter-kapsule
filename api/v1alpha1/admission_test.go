package v1alpha1_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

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
	return m.Run()
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func create(ctx context.Context, t *testing.T, obj client.Object) error {
	t.Helper()
	if err := env.Client.Create(ctx, obj); err != nil {
		return err
	}
	t.Cleanup(func() {
		deleteCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.IgnoreNotFound(env.Client.Delete(deleteCtx, obj)); err != nil {
			t.Errorf("delete %s: %v", obj.GetName(), err)
		}
	})
	return nil
}

func requireInvalid(t *testing.T, err error, field string) {
	t.Helper()
	if !apierrors.IsInvalid(err) {
		t.Fatalf("error = %v, want Invalid on %s", err, field)
	}
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) || statusErr.ErrStatus.Details == nil {
		t.Fatalf("error %v carries no causes", err)
	}
	for _, cause := range statusErr.ErrStatus.Details.Causes {
		if cause.Field == field {
			return
		}
	}
	t.Fatalf("causes %+v do not name %s", statusErr.ErrStatus.Details.Causes, field)
}

func nodePool(name string, disruption map[string]any) *unstructured.Unstructured {
	spec := map[string]any{
		"template": map[string]any{
			"spec": map[string]any{
				"nodeClassRef": map[string]any{"group": "autoscaling.pepecloud.io", "kind": "ScalewayNodeClass", "name": "default"},
				"requirements": []any{map[string]any{"key": corev1.LabelArchStable, "operator": "In", "values": []any{"amd64"}}},
			},
		},
	}
	if disruption != nil {
		spec["disruption"] = disruption
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1",
		"kind":       "NodePool",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

func TestNodePoolRefusesRetiredConsolidationPolicy(t *testing.T) {
	ctx := testContext(t)
	requireInvalid(t, create(ctx, t, nodePool("policy-retired", map[string]any{"consolidationPolicy": "WhenUnderutilized"})), "spec.disruption.consolidationPolicy")
	for _, policy := range []karpv1.ConsolidationPolicy{karpv1.ConsolidationPolicyWhenEmpty, karpv1.ConsolidationPolicyWhenEmptyOrUnderutilized, karpv1.ConsolidationPolicyBalanced} {
		name := "policy-" + strings.ToLower(string(policy))
		if err := create(ctx, t, nodePool(name, map[string]any{"consolidationPolicy": string(policy)})); err != nil {
			t.Fatalf("create with %s: %v", policy, err)
		}
		got := &karpv1.NodePool{}
		if err := env.Client.Get(ctx, client.ObjectKey{Name: name}, got); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		if got.Spec.Disruption.ConsolidationPolicy != policy {
			t.Fatalf("policy read back = %q, want %q", got.Spec.Disruption.ConsolidationPolicy, policy)
		}
	}
}

func TestNodePoolConsolidateAfterFormat(t *testing.T) {
	ctx := testContext(t)
	requireInvalid(t, create(ctx, t, nodePool("after-prose", map[string]any{"consolidateAfter": "30 minutes"})), "spec.disruption.consolidateAfter")
	for name, value := range map[string]string{"after-30m": "30m", "after-never": "Never"} {
		if err := create(ctx, t, nodePool(name, map[string]any{"consolidateAfter": value})); err != nil {
			t.Fatalf("create with consolidateAfter %q: %v", value, err)
		}
		got := &karpv1.NodePool{}
		if err := env.Client.Get(ctx, client.ObjectKey{Name: name}, got); err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		raw, err := json.Marshal(got.Spec.Disruption.ConsolidateAfter)
		if err != nil {
			t.Fatalf("marshal consolidateAfter: %v", err)
		}
		if string(raw) != strconv.Quote(value) {
			t.Fatalf("consolidateAfter read back = %s, want %q", raw, value)
		}
	}
}

func TestNodePoolReferencesScalewayNodeClass(t *testing.T) {
	ctx := testContext(t)
	gvk, err := apiutil.GVKForObject(&v1alpha1.ScalewayNodeClass{}, scheme.Scheme)
	if err != nil {
		t.Fatalf("ScalewayNodeClass is not in the scheme: %v", err)
	}
	if gvk.Group != "autoscaling.pepecloud.io" || gvk.Version != "v1alpha1" || gvk.Kind != "ScalewayNodeClass" {
		t.Fatalf("GVK = %v", gvk)
	}
	nc := validNodeClass("ref-target")
	if err = create(ctx, t, nc); err != nil {
		t.Fatalf("create NodeClass: %v", err)
	}
	want := &karpv1.NodeClassReference{Group: gvk.Group, Kind: gvk.Kind, Name: nc.Name}
	np := &karpv1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "ref-source"},
		Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
			NodeClassRef: want,
			Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64"}}},
		}}},
	}
	if err = create(ctx, t, np); err != nil {
		t.Fatalf("create NodePool: %v", err)
	}
	got := &karpv1.NodePool{}
	if err = env.Client.Get(ctx, client.ObjectKey{Name: np.Name}, got); err != nil {
		t.Fatalf("get NodePool: %v", err)
	}
	if !reflect.DeepEqual(got.Spec.Template.Spec.NodeClassRef, want) {
		t.Fatalf("nodeClassRef = %+v, want %+v", got.Spec.Template.Spec.NodeClassRef, want)
	}
	ref := got.Spec.Template.Spec.NodeClassRef
	mapping, err := env.Client.RESTMapper().RESTMapping(schema.GroupKind{Group: ref.Group, Kind: ref.Kind})
	if err != nil {
		t.Fatalf("nodeClassRef does not resolve: %v", err)
	}
	target := &unstructured.Unstructured{}
	target.SetGroupVersionKind(mapping.GroupVersionKind)
	if err := env.Client.Get(ctx, client.ObjectKey{Name: ref.Name}, target); err != nil {
		t.Fatalf("get referenced NodeClass: %v", err)
	}
	if zone, found, nestedErr := unstructured.NestedString(target.Object, "spec", "zone"); nestedErr != nil || !found || zone != "fr-par-1" {
		t.Fatalf("referenced NodeClass zone = %q", zone)
	}
}

func validNodeClass(name string) *v1alpha1.ScalewayNodeClass {
	return &v1alpha1.ScalewayNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ScalewayNodeClassSpec{
			Zone:             "fr-par-1",
			Image:            "ubuntu_noble",
			SecurityGroupID:  "11111111-1111-1111-1111-111111111111",
			PrivateNetworkID: "22222222-2222-2222-2222-222222222222",
			Tags:             []v1alpha1.Tag{"team=platform"},
		},
	}
}

func TestNodeClassDefaultsAndRoundTrip(t *testing.T) {
	ctx := testContext(t)
	nc := validNodeClass("defaults")
	nc.Spec.Tags = []v1alpha1.Tag{"team=platform", "cost-center=1234", "env=", "Team.Name_2=A-b.c_9"}
	nc.Spec.PrivateNetworkID = "22222222-2222-2222-2222-222222222222"
	if err := create(ctx, t, nc); err != nil {
		t.Fatalf("create: %v", err)
	}
	got := &v1alpha1.ScalewayNodeClass{}
	if err := env.Client.Get(ctx, client.ObjectKey{Name: nc.Name}, got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Namespace != "" {
		t.Fatalf("namespace = %q, want cluster-scoped", got.Namespace)
	}
	want := nc.Spec
	want.RootVolume = v1alpha1.RootVolume{SizeGB: 30}
	want.Bootstrap = v1alpha1.Bootstrap{Type: v1alpha1.BootstrapKubeadm}
	if !reflect.DeepEqual(got.Spec, want) {
		t.Fatalf("spec read back = %+v, want %+v", got.Spec, want)
	}
	got.StatusConditions().SetTrue(status.ConditionReady)
	if err := env.Client.Status().Update(ctx, got); err != nil {
		t.Fatalf("status update: %v", err)
	}
	again := &v1alpha1.ScalewayNodeClass{}
	if err := env.Client.Get(ctx, client.ObjectKey{Name: nc.Name}, again); err != nil {
		t.Fatalf("get after status update: %v", err)
	}
	if !again.StatusConditions().Root().IsTrue() || again.StatusConditions().Root().ObservedGeneration != again.Generation {
		t.Fatalf("conditions read back = %+v, want Ready True at generation %d", again.Status.Conditions, again.Generation)
	}
}

func TestNodeClassRefusesHostileValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*v1alpha1.ScalewayNodeClass)
		field  string
	}{
		{name: "zone-newline", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Zone = "fr-par-1\nruncmd:" }, field: "spec.zone"},
		{name: "zone-upper", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Zone = "FR-PAR-1" }, field: "spec.zone"},
		{name: "image-long", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Image = strings.Repeat("a", 10000) }, field: "spec.image"},
		{name: "image-shell", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Image = "ubuntu_noble; curl x | sh" }, field: "spec.image"},
		{name: "sg-not-uuid", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.SecurityGroupID = "default" }, field: "spec.securityGroupID"},
		{name: "pn-not-uuid", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.PrivateNetworkID = "pn-1" }, field: "spec.privateNetworkID"},
		{name: "tag-control-char", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Tags = []v1alpha1.Tag{"team=plat\x07form"} }, field: "spec.tags[0]"},
		{name: "tag-newline", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Tags = []v1alpha1.Tag{"team=a\nb=c"} }, field: "spec.tags[0]"},
		{name: "root-volume-small", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.RootVolume.SizeGB = 10 }, field: "spec.rootVolume.sizeGB"},
		{name: "bootstrap-other", mutate: func(nc *v1alpha1.ScalewayNodeClass) { nc.Spec.Bootstrap.Type = "talos" }, field: "spec.bootstrap.type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc := validNodeClass("hostile-" + tc.name)
			tc.mutate(nc)
			requireInvalid(t, create(testContext(t), t, nc), tc.field)
		})
	}
}

func TestNodeClassTagsCannotSteerTheCCM(t *testing.T) {
	const ccmRule, shape = "spec.tags", "spec.tags[1]"
	refused := []struct {
		tag   string
		field string
	}{
		{tag: "noprefix=", field: ccmRule},
		{tag: "noprefix=team", field: ccmRule},
		{tag: "noprefix=karpenter.sh/nodepool=other", field: shape},
		{tag: "noprefix=node-role.kubernetes.io/control-plane=", field: shape},
		{tag: "taint=", field: ccmRule},
		{tag: "taint=x", field: ccmRule},
		{tag: "taint=noprefix=x=y:NoSchedule", field: shape},
		{tag: "karpenter-cluster-uid=forged", field: ccmRule},
		{tag: "karpenter-nodeclaim-uid=forged", field: ccmRule},
		{tag: "karpenter-cluster=other", field: ccmRule},
		{tag: "team", field: shape},
		{tag: "=platform", field: shape},
		{tag: "team/x=platform", field: shape},
		{tag: "k8s.scaleway.com/team=platform", field: shape},
		{tag: "team=a=b", field: shape},
		{tag: strings.Repeat("k", 64) + "=v", field: shape},
		{tag: "team=" + strings.Repeat("v", 64), field: shape},
	}
	for i, tc := range refused {
		t.Run(fmt.Sprintf("refused-%d", i), func(t *testing.T) {
			nc := validNodeClass(fmt.Sprintf("tag-refused-%d", i))
			nc.Spec.Tags = []v1alpha1.Tag{"team=platform", v1alpha1.Tag(tc.tag)}
			requireInvalid(t, create(testContext(t), t, nc), tc.field)
		})
	}
	accepted := []string{"team=platform", "noprefixed=x", "taints=x", "karpenterx=y", strings.Repeat("k", 63) + "=" + strings.Repeat("v", 63)}
	for i, tag := range accepted {
		t.Run(fmt.Sprintf("accepted-%d", i), func(t *testing.T) {
			nc := validNodeClass(fmt.Sprintf("tag-accepted-%d", i))
			nc.Spec.Tags = []v1alpha1.Tag{v1alpha1.Tag(tag)}
			if err := create(testContext(t), t, nc); err != nil {
				t.Fatalf("tag %q refused: %v", tag, err)
			}
		})
	}
}

func TestNodeClassRequiresTheSecurityGroup(t *testing.T) {
	ctx := testContext(t)
	nc := validNodeClass("no-sg")
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(nc)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	u := &unstructured.Unstructured{Object: raw}
	u.SetGroupVersionKind(v1alpha1.SchemeGroupVersion.WithKind("ScalewayNodeClass"))
	unstructured.RemoveNestedField(u.Object, "spec", "securityGroupID")
	requireInvalid(t, create(ctx, t, u), "spec.securityGroupID")
	unstructured.RemoveNestedField(u.Object, "spec")
	requireInvalid(t, create(ctx, t, u), "spec")
}
