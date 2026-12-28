package nodeclass

import (
	"context"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
)

type hungAPI struct {
	scwapi.API
}

func (hungAPI) GetSecurityGroup(ctx context.Context, _ *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAHungCloudCallEndsAtTheCheckTimeout(t *testing.T) {
	if CheckTimeout <= 0 || CheckTimeout > 30*time.Second {
		t.Fatalf("CheckTimeout = %v, want a bound under 30 s", CheckTimeout)
	}
	nc := &v1alpha1.ScalewayNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "hung", Generation: 1},
		Spec: v1alpha1.ScalewayNodeClassSpec{
			Zone:             "fr-par-1",
			Image:            "ubuntu_noble",
			SecurityGroupID:  "11111111-1111-4111-8111-111111111111",
			PrivateNetworkID: "66666666-6666-4666-8666-666666666666",
			RootVolume:       v1alpha1.RootVolume{SizeGB: 30},
			Bootstrap:        v1alpha1.Bootstrap{Type: v1alpha1.BootstrapKubeadm},
		},
	}
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nc).WithStatusSubresource(&v1alpha1.ScalewayNodeClass{}).Build()
	c := NewController(kube, hungAPI{}, clocktesting.NewFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)), "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f")
	if c.timeout != CheckTimeout {
		t.Fatalf("NewController timeout = %v, want CheckTimeout", c.timeout)
	}
	c.timeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	began := time.Now()
	if _, err := c.Reconcile(ctx, nc.DeepCopy()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("Reconcile with a hung cloud took %v; the call must end at the check timeout", took)
	}
	latest := &v1alpha1.ScalewayNodeClass{}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
		t.Fatalf("read back: %v", err)
	}
	cond := latest.StatusConditions().Get(status.ConditionReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonCloudUnreachable {
		t.Fatalf("Ready = %+v, want False with reason CloudUnreachable", cond)
	}
}
