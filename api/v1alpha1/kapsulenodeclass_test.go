package v1alpha1_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/awslabs/operatorpkg/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
)

var _ status.Object = &v1alpha1.KapsuleNodeClass{}

const securityGroup = "11111111-1111-4111-8111-111111111111"

func kapsuleClass(name string) *v1alpha1.KapsuleNodeClass {
	return &v1alpha1.KapsuleNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.KapsuleNodeClassSpec{Zones: []v1alpha1.KapsuleZone{{Name: "fr-par-1", SecurityGroupID: securityGroup}}},
	}
}

func TestKapsuleNodeClassDefaultsAndRoundTrip(t *testing.T) {
	ctx := testContext(t)
	nc := kapsuleClass("kapsule-defaults")
	if err := create(ctx, t, nc); err != nil {
		t.Fatalf("create: %v", err)
	}
	got := &v1alpha1.KapsuleNodeClass{}
	if err := env.Client.Get(ctx, client.ObjectKey{Name: nc.Name}, got); err != nil {
		t.Fatalf("get: %v", err)
	}
	want := v1alpha1.KapsuleNodeClassSpec{
		Zones:      []v1alpha1.KapsuleZone{{Name: "fr-par-1", SecurityGroupID: securityGroup}},
		RootVolume: v1alpha1.KapsuleRootVolume{Type: "sbs_5k", SizeGB: 50},
	}
	if !reflect.DeepEqual(got.Spec, want) || got.Namespace != "" {
		t.Fatalf("read back %+v in namespace %q, want %+v cluster-wide", got.Spec, got.Namespace, want)
	}
	if ready := got.StatusConditions().Root(); ready.Type != status.ConditionReady || !ready.IsUnknown() {
		t.Fatalf("a new class is %+v, want Ready Unknown", ready)
	}
	got.StatusConditions().SetTrue(status.ConditionReady)
	if err := env.Client.Status().Update(ctx, got); err != nil {
		t.Fatalf("status update: %v", err)
	}
	if err := env.Client.Get(ctx, client.ObjectKey{Name: nc.Name}, nc); err != nil || !nc.StatusConditions().Root().IsTrue() {
		t.Fatalf("read back %+v, %v; want Ready True", nc.Status.Conditions, err)
	}
}

func TestKapsuleNodeClassRules(t *testing.T) {
	type spec = v1alpha1.KapsuleNodeClassSpec
	zones := func(names ...string) func(*spec) {
		return func(s *spec) {
			s.Zones = nil
			for _, name := range names {
				s.Zones = append(s.Zones, v1alpha1.KapsuleZone{Name: name, SecurityGroupID: securityGroup})
			}
		}
	}
	tag := func(tag string) func(*spec) { return func(s *spec) { s.Tags = []v1alpha1.Tag{v1alpha1.Tag(tag)} } }
	cases := []struct {
		name   string
		mutate func(*spec)
		field  string
	}{
		{name: "three zones", mutate: zones("fr-par-1", "fr-par-2", "fr-par-3")},
		{name: "no zone", mutate: func(s *spec) { s.Zones = []v1alpha1.KapsuleZone{} }, field: "spec.zones"},
		{name: "four zones", mutate: zones("fr-par-1", "fr-par-2", "fr-par-3", "fr-par-4"), field: "spec.zones"},
		{name: "a zone twice", mutate: zones("fr-par-1", "fr-par-1"), field: "spec.zones[1]"},
		{name: "a region as zone", mutate: zones("fr-par"), field: "spec.zones[0].name"},
		{name: "no security group", mutate: func(s *spec) { s.Zones[0].SecurityGroupID = "" }, field: "spec.zones[0].securityGroupID"},
		{name: "security group with its zone", mutate: func(s *spec) { s.Zones[0].SecurityGroupID = "fr-par-1/" + securityGroup }, field: "spec.zones[0].securityGroupID"},
		{name: "faster volume", mutate: func(s *spec) { s.RootVolume.Type = "sbs_15k" }},
		{name: "local volume", mutate: func(s *spec) { s.RootVolume.Type = "l_ssd" }, field: "spec.rootVolume.type"},
		{name: "volume of 20", mutate: func(s *spec) { s.RootVolume.SizeGB = 20 }},
		{name: "volume of 19", mutate: func(s *spec) { s.RootVolume.SizeGB = 19 }, field: "spec.rootVolume.sizeGB"},
		{name: "volume of 10001", mutate: func(s *spec) { s.RootVolume.SizeGB = 10001 }, field: "spec.rootVolume.sizeGB"},
		{name: "team tag", mutate: tag("team=platform")},
		{name: "33 tags", mutate: func(s *spec) { s.Tags = tags(33) }, field: "spec.tags"},
		{name: "label tag", mutate: tag("noprefix=x"), field: "spec.tags"},
		{name: "taint tag", mutate: tag("taint=x"), field: "spec.tags"},
		{name: "ownership tag", mutate: tag("karpenter-cluster-uid=forged"), field: "spec.tags"},
		{name: "login key tag", mutate: tag("AUTHORIZED_KEY=x"), field: "spec.tags"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc := kapsuleClass(fmt.Sprintf("kapsule-rule-%d", i))
			tc.mutate(&nc.Spec)
			err := create(testContext(t), t, nc)
			if tc.field != "" {
				requireInvalid(t, err, tc.field)
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
	if err := create(testContext(t), t, kapsuleClass(strings.Repeat("n", 64))); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "63 characters") {
		t.Fatalf("a name of 64 characters gave %v, want Invalid", err)
	}
}

func TestKapsuleNodeClassHasNoFieldKapsuleIgnores(t *testing.T) {
	for _, field := range []string{"image", "userData", "kubeletArgs", "privateNetworkID", "clusterID"} {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "autoscaling.pepecloud.io/v1alpha1",
			"kind":       "KapsuleNodeClass",
			"metadata":   map[string]any{"name": "kapsule-extra"},
			"spec":       map[string]any{"zones": []any{map[string]any{"name": "fr-par-1", "securityGroupID": securityGroup}}, field: "x"},
		}}
		err := client.WithFieldValidation(env.Client, metav1.FieldValidationStrict).Create(testContext(t), u, client.DryRunAll)
		if err == nil || !strings.Contains(err.Error(), "unknown field \"spec."+field+"\"") {
			t.Errorf("spec.%s gave %v, want an unknown field error", field, err)
		}
	}
}
