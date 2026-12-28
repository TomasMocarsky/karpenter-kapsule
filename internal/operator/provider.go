package operator

import (
	"context"
	"fmt"
	"os"

	"github.com/awslabs/operatorpkg/controller"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"sigs.k8s.io/controller-runtime/pkg/log"
	corecloud "sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/cloudprovider"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/coreext"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
)

const namespaceEnv = "SYSTEM_NAMESPACE"

func (o *Operator) Provider(ctx context.Context) (corecloud.CloudProvider, []controller.Controller, error) {
	if o.Options.Backend != options.BackendKapsule {
		return cloudprovider.New(o.GetClient(), o.API, o.EventRecorder), ProviderControllers(o.GetClient(), o.API, o.Clock, o.Options.ProjectID), nil
	}
	api := kapsuleapi.New(o.Client, scw.Region(o.Options.Region), o.Options.ClusterID)
	pod, err := os.Hostname()
	if err != nil {
		return nil, nil, fmt.Errorf("read this pod's name: %w", err)
	}
	startCtx, cancel := context.WithTimeout(ctx, IdentityTimeout)
	defer cancel()
	if err := kapsule.Prove(startCtx, o.GetAPIReader(), api, o.Options.ProjectID, os.Getenv(namespaceEnv), pod); err != nil {
		return nil, nil, fmt.Errorf("prove that this is the right cluster: %w", err)
	}
	provider, own := o.kapsule(api)
	if err := provider.LoadCatalog(startCtx, o.GetAPIReader()); err != nil {
		log.FromContext(ctx).Info("the server types are not loaded yet", "reason", err.Error())
	}
	return provider, own, nil
}

func (o *Operator) kapsule(api kapsuleapi.API) (*kapsule.Provider, []controller.Controller) {
	coreext.Register()
	provider := kapsule.NewProvider(kapsule.Config{
		Kube:      o.GetClient(),
		API:       api,
		Instances: o.API,
		Catalog:   catalog.New(o.API, o.Clock, catalog.NewUnavailable(o.Clock)),
		Recorder:  o.EventRecorder,
		Clock:     o.Clock,
		Identity:  o.Identity,
		ClusterID: o.Options.ClusterID,
		ProjectID: o.Options.ProjectID,
	})
	return provider, []controller.Controller{
		kapsule.NewCatalogController(provider),
		kapsule.NewClassController(provider, o.GetClient()),
		kapsule.NewCleaner(provider, o.GetAPIReader(), o.GetClient()),
	}
}
