package cloudprovider

import (
	"context"
	"fmt"

	"github.com/awslabs/operatorpkg/status"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
)

const providerName = "scaleway"

var _ cloudprovider.CloudProvider = (*CloudProvider)(nil)

type NotImplementedError struct {
	Method string
}

func (e *NotImplementedError) Error() string {
	return fmt.Sprintf("%s cloud provider: %s is not implemented yet", providerName, e.Method)
}

type CloudProvider struct {
	kube     client.Client
	api      scwapi.API
	recorder events.Recorder
}

func New(kube client.Client, api scwapi.API, recorder events.Recorder) *CloudProvider {
	return &CloudProvider{kube: kube, api: api, recorder: recorder}
}

func (c *CloudProvider) Create(context.Context, *karpv1.NodeClaim) (*karpv1.NodeClaim, error) {
	return nil, &NotImplementedError{Method: "Create"}
}

func (c *CloudProvider) Delete(context.Context, *karpv1.NodeClaim) error {
	return &NotImplementedError{Method: "Delete"}
}

func (c *CloudProvider) Get(context.Context, string) (*karpv1.NodeClaim, error) {
	return nil, &NotImplementedError{Method: "Get"}
}

func (c *CloudProvider) List(context.Context) ([]*karpv1.NodeClaim, error) {
	return nil, &NotImplementedError{Method: "List"}
}

func (c *CloudProvider) GetInstanceTypes(context.Context, *karpv1.NodePool) ([]*cloudprovider.InstanceType, error) {
	return nil, &NotImplementedError{Method: "GetInstanceTypes"}
}

func (c *CloudProvider) IsDrifted(context.Context, *karpv1.NodeClaim) (cloudprovider.DriftReason, error) {
	return "", nil
}

func (c *CloudProvider) Reboot(context.Context, *karpv1.NodeClaim, string) error {
	return cloudprovider.NewNodeRebootNotImplementedError()
}

func (c *CloudProvider) RepairPolicies() []cloudprovider.RepairPolicy {
	return nil
}

func (c *CloudProvider) Name() string {
	return providerName
}

func (c *CloudProvider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.ScalewayNodeClass{}}
}
