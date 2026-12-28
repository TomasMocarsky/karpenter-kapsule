package v1alpha1_test

import (
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/userdata"
)

func tags(n int) []v1alpha1.Tag {
	out := make([]v1alpha1.Tag, n)
	for i := range out {
		out[i] = v1alpha1.Tag(fmt.Sprintf("k%d=v", i))
	}
	return out
}

func TestTheAPIServerAndValidateClassAgree(t *testing.T) {
	const upper = "A1B2C3D4-E5F6-4A7B-8C9D-0E1F2A3B4C5D"
	type spec = v1alpha1.ScalewayNodeClassSpec
	cases := []struct {
		name   string
		mutate func(*spec)
		ok     bool
	}{
		{"as is", func(*spec) {}, true},
		{"public IPv4", func(s *spec) { s.PublicIP = true }, false},
		{"no private network", func(s *spec) { s.PrivateNetworkID = "" }, false},
		{"private network not a UUID", func(s *spec) { s.PrivateNetworkID = "pn-1" }, false},
		{"private network in upper case", func(s *spec) { s.PrivateNetworkID = upper }, false},
		{"no security group", func(s *spec) { s.SecurityGroupID = "" }, false},
		{"security group in upper case", func(s *spec) { s.SecurityGroupID = upper }, false},
		{"no zone", func(s *spec) { s.Zone = "" }, false},
		{"zone with a tail", func(s *spec) { s.Zone = "fr-par-1\n" }, false},
		{"zone 0", func(s *spec) { s.Zone = "fr-par-0" }, false},
		{"other zone", func(s *spec) { s.Zone = "pl-waw-3" }, true},
		{"image UUID", func(s *spec) { s.Image = strings.ToLower(upper) }, true},
		{"image UUID in upper case", func(s *spec) { s.Image = upper }, false},
		{"longest image label", func(s *spec) { s.Image = strings.Repeat("a", 64) }, true},
		{"image label too long", func(s *spec) { s.Image = strings.Repeat("a", 65) }, false},
		{"image label with a path", func(s *spec) { s.Image = "ubuntu/noble" }, false},
		{"volume size not set", func(s *spec) { s.RootVolume.SizeGB = 0 }, true},
		{"volume below 20", func(s *spec) { s.RootVolume.SizeGB = 19 }, false},
		{"volume of 20", func(s *spec) { s.RootVolume.SizeGB = 20 }, true},
		{"volume of 10000", func(s *spec) { s.RootVolume.SizeGB = 10000 }, true},
		{"volume over 10000", func(s *spec) { s.RootVolume.SizeGB = 10001 }, false},
		{"bootstrap not set", func(s *spec) { s.Bootstrap.Type = "" }, true},
		{"other bootstrap", func(s *spec) { s.Bootstrap.Type = "talos" }, false},
		{"no tags", func(s *spec) { s.Tags = nil }, true},
		{"32 tags", func(s *spec) { s.Tags = tags(32) }, true},
		{"33 tags", func(s *spec) { s.Tags = tags(33) }, false},
		{"tag without a value", func(s *spec) { s.Tags = []v1alpha1.Tag{"env="} }, true},
		{"tag without a key", func(s *spec) { s.Tags = []v1alpha1.Tag{"=v"} }, false},
		{"longest tag", func(s *spec) {
			s.Tags = []v1alpha1.Tag{v1alpha1.Tag(strings.Repeat("k", 63) + "=" + strings.Repeat("v", 63))}
		}, true},
		{"tag key too long", func(s *spec) { s.Tags = []v1alpha1.Tag{v1alpha1.Tag(strings.Repeat("k", 64) + "=v")} }, false},
		{"raw label tag", func(s *spec) { s.Tags = []v1alpha1.Tag{"team=platform", "noprefix=x"} }, false},
		{"taint tag", func(s *spec) { s.Tags = []v1alpha1.Tag{"taint=x"} }, false},
		{"ownership tag", func(s *spec) { s.Tags = []v1alpha1.Tag{"karpenter-cluster-uid=forged"} }, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nc := validNodeClass(fmt.Sprintf("parity-%d", i))
			tc.mutate(&nc.Spec)
			sent := nc.Spec
			admission := env.Client.Create(testContext(t), nc, client.DryRunAll)
			if admission != nil && !apierrors.IsInvalid(admission) {
				t.Fatalf("create: %v", admission)
			}
			if admission == nil {
				sent = nc.Spec
			}
			if check := userdata.ValidateClass(sent); (admission == nil) != tc.ok || (check == nil) != tc.ok {
				t.Fatalf("API server: %v\nValidateClass: %v\nwant both to accept: %v", admission, check, tc.ok)
			}
		})
	}
}

func TestNodeClassNeedsAPrivateNetworkAndNoPublicIP(t *testing.T) {
	ctx := testContext(t)
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(validNodeClass("no-pn"))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	u := &unstructured.Unstructured{Object: raw}
	u.SetGroupVersionKind(v1alpha1.SchemeGroupVersion.WithKind("ScalewayNodeClass"))
	unstructured.RemoveNestedField(u.Object, "spec", "privateNetworkID")
	requireInvalid(t, create(ctx, t, u), "spec.privateNetworkID")

	public := validNodeClass("public")
	public.Spec.PublicIP = true
	requireInvalid(t, create(ctx, t, public), "spec.publicIP")

	nc := validNodeClass("private")
	if err := create(ctx, t, nc); err != nil {
		t.Fatalf("create: %v", err)
	}
	nc.Spec.PublicIP = true
	requireInvalid(t, env.Client.Update(ctx, nc), "spec.publicIP")
}

func TestNodeClassNameFitsALabelValue(t *testing.T) {
	ctx := testContext(t)
	if err := create(ctx, t, validNodeClass(strings.Repeat("n", 63))); err != nil {
		t.Fatalf("a name of 63 characters refused: %v", err)
	}
	if err := create(ctx, t, validNodeClass(strings.Repeat("n", 64))); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "63 characters") {
		t.Fatalf("a name of 64 characters gave %v, want Invalid: the node's nodeclass tag would be dropped", err)
	}
}
