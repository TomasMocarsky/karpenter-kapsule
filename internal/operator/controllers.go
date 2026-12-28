package operator

import (
	"context"
	"fmt"

	"github.com/awslabs/operatorpkg/controller"
	"github.com/awslabs/operatorpkg/option"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/metrics"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/overlay"
	corecontrollers "sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeoverlay"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/state/prediction"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/bootstrap"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/nodeclass"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
)

type NewControllersFunc func(
	ctx context.Context,
	mgr manager.Manager,
	clk clock.Clock,
	kubeClient client.Client,
	recorder events.Recorder,
	cloudProvider cloudprovider.CloudProvider,
	overlayUndecoratedCloudProvider cloudprovider.CloudProvider,
	cluster *state.Cluster,
	instanceTypeStore *nodeoverlay.InstanceTypeStore,
	predictionStore *prediction.Store,
	opts ...option.Function[corecontrollers.ControllerOptions],
) []controller.Controller

type Deps struct {
	Manager       manager.Manager
	Clock         clock.Clock
	Kube          client.Client
	Recorder      events.Recorder
	InstanceTypes *nodeoverlay.InstanceTypeStore
	Predictions   *prediction.Store
}

func Controllers(ctx context.Context, provider cloudprovider.CloudProvider, deps Deps, build NewControllersFunc) ([]controller.Controller, error) {
	undecorated := metrics.Decorate(provider)
	overlaid := overlay.Decorate(undecorated, deps.Kube, deps.InstanceTypes)
	repairPolicies, err := health.NewRepairPolicyMatcher(ctx, overlaid)
	if err != nil {
		return nil, fmt.Errorf("build the repair policy matcher: %w", err)
	}
	cluster := state.NewCluster(deps.Clock, deps.Kube, overlaid, state.WithRepairPolicyMatcher(repairPolicies))
	return build(ctx, deps.Manager, deps.Clock, deps.Kube, deps.Recorder, overlaid, undecorated, cluster, deps.InstanceTypes, deps.Predictions), nil
}

func ProviderControllers(kube client.Client, api scwapi.API, clk clock.Clock, project string) []controller.Controller {
	return []controller.Controller{
		nodeclass.NewController(kube, api, clk, project),
		bootstrap.NewController(kube),
	}
}
