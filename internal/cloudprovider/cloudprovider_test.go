package cloudprovider_test

import (
	"context"
	"errors"
	"testing"

	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/cloudprovider"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi/fake"
)

var _ corecloudprovider.CloudProvider = (*cloudprovider.CloudProvider)(nil)

var ctx = context.Background()

func newProvider() (*cloudprovider.CloudProvider, *fake.Cloud) {
	cloud := fake.New(nil)
	return cloudprovider.New(nil, cloud, nil), cloud
}

func TestNameIsScaleway(t *testing.T) {
	p, _ := newProvider()
	if got := p.Name(); got != "scaleway" {
		t.Fatalf("Name() = %q, want scaleway", got)
	}
}

func TestIsDriftedReportsNoDrift(t *testing.T) {
	p, cloud := newProvider()
	reason, err := p.IsDrifted(ctx, &karpv1.NodeClaim{})
	if reason != "" || err != nil || len(cloud.Calls()) != 0 {
		t.Fatalf("IsDrifted = %q, %v after %d calls; want no reason, no error, no call", reason, err, len(cloud.Calls()))
	}
}

func TestRebootIsNotImplemented(t *testing.T) {
	p, cloud := newProvider()
	err := p.Reboot(ctx, &karpv1.NodeClaim{}, "operation-1")
	if !corecloudprovider.IsNodeRebootNotImplementedError(err) || len(cloud.Calls()) != 0 {
		t.Fatalf("Reboot = %v after %d calls; want core's not-implemented error and no call", err, len(cloud.Calls()))
	}
}

func TestRepairPoliciesAreNil(t *testing.T) {
	p, _ := newProvider()
	if got := p.RepairPolicies(); got != nil {
		t.Fatalf("RepairPolicies() = %#v, want nil", got)
	}
}

func TestSupportedNodeClassIsScalewayNodeClass(t *testing.T) {
	p, _ := newProvider()
	classes := p.GetSupportedNodeClasses()
	if len(classes) != 1 {
		t.Fatalf("GetSupportedNodeClasses() = %d classes, want 1", len(classes))
	}
	if _, ok := classes[0].(*v1alpha1.ScalewayNodeClass); !ok {
		t.Fatalf("supported class is %T, want *v1alpha1.ScalewayNodeClass", classes[0])
	}
	gvk, err := apiutil.GVKForObject(classes[0], scheme.Scheme)
	if err != nil || gvk != v1alpha1.SchemeGroupVersion.WithKind("ScalewayNodeClass") {
		t.Fatalf("supported class GVK = %v, %v", gvk, err)
	}
}

func TestUnbuiltMethodsSayNotImplementedAndTouchNothing(t *testing.T) {
	p, cloud := newProvider()
	nc := &karpv1.NodeClaim{}
	calls := map[string]func() (bool, error){
		"Create": func() (bool, error) {
			out, err := p.Create(ctx, nc)
			return out == nil, err
		},
		"Delete": func() (bool, error) {
			return true, p.Delete(ctx, nc)
		},
		"Get": func() (bool, error) {
			out, err := p.Get(ctx, "scaleway://instance/fr-par-1/0b8c1b8e-3a6d-4f6e-9c1a-2d4e6f8a0b1c")
			return out == nil, err
		},
		"List": func() (bool, error) {
			out, err := p.List(ctx)
			return out == nil, err
		},
		"GetInstanceTypes": func() (bool, error) {
			out, err := p.GetInstanceTypes(ctx, &karpv1.NodePool{})
			return out == nil, err
		},
	}
	for method, call := range calls {
		empty, err := call()
		var notImplemented *cloudprovider.NotImplementedError
		if !errors.As(err, &notImplemented) || notImplemented.Method != method || !empty {
			t.Errorf("%s = empty %v, %v; want no result and a NotImplementedError naming it", method, empty, err)
		}
		var createErr *corecloudprovider.CreateError
		if corecloudprovider.IsNodeClaimNotFoundError(err) || corecloudprovider.IsInsufficientCapacityError(err) ||
			corecloudprovider.IsNodeClassNotReadyError(err) || corecloudprovider.IsNodeRebootNotImplementedError(err) || errors.As(err, &createErr) {
			t.Errorf("%s error %v is one core acts on", method, err)
		}
	}
	if n := len(cloud.Calls()); n != 0 {
		t.Fatalf("the unbuilt methods made %d Scaleway calls", n)
	}
}
