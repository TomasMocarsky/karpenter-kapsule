package main

import (
	"os"

	"sigs.k8s.io/controller-runtime/pkg/log"
	corecontrollers "sigs.k8s.io/karpenter/pkg/controllers"
	coreoperator "sigs.k8s.io/karpenter/pkg/operator"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator"
)

func main() {
	ctx, op, err := operator.NewOperator(coreoperator.NewOperator())
	if err != nil {
		log.FromContext(ctx).Error(err, "start the Scaleway operator")
		os.Exit(1)
	}
	provider, own, err := op.Provider(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "start the node provider")
		os.Exit(1)
	}
	controllers, err := operator.Controllers(ctx, provider, operator.Deps{
		Manager:       op.Manager,
		Clock:         op.Clock,
		Kube:          op.GetClient(),
		Recorder:      op.EventRecorder,
		InstanceTypes: op.InstanceTypeStore,
		Predictions:   op.PredictionStore,
	}, corecontrollers.NewControllers)
	if err != nil {
		log.FromContext(ctx).Error(err, "build the controllers")
		os.Exit(1)
	}
	controllers = append(controllers, own...)
	op.WithControllers(ctx, controllers...).Start(ctx)
}
