package nodeclass

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/userdata"
)

const (
	Interval                     = time.Minute
	CheckTimeout                 = 10 * time.Second
	ReasonInvalidField           = "InvalidField"
	ReasonSecurityGroupNotFound  = "SecurityGroupNotFound"
	ReasonSecurityGroupIsDefault = "SecurityGroupIsZoneDefault"
	ReasonSecurityGroupIsForeign = "SecurityGroupInOtherProject"
	ReasonUnauthorized           = "Unauthorized"
	ReasonCloudUnreachable       = "CloudUnreachable"
	controllerName               = "scalewaynodeclass.readiness"
)

type Controller struct {
	kube    client.Client
	api     scwapi.API
	clock   clock.Clock
	project string
	timeout time.Duration
}

func NewController(kube client.Client, api scwapi.API, clk clock.Clock, project string) *Controller {
	return &Controller{kube: kube, api: api, clock: clk, project: project, timeout: CheckTimeout}
}

func (c *Controller) Reconcile(ctx context.Context, nc *v1alpha1.ScalewayNodeClass) (reconcile.Result, error) {
	stored := nc.DeepCopy()
	reason, message := c.check(ctx, nc)
	conditions := nc.StatusConditions(status.WithClock(c.clock))
	if reason == "" {
		conditions.SetTrue(status.ConditionReady)
	} else {
		conditions.SetFalse(status.ConditionReady, reason, message)
	}
	if !equality.Semantic.DeepEqual(stored.Status, nc.Status) {
		err := c.kube.Status().Patch(ctx, nc, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("write the Ready condition of NodeClass %s: %w", nc.Name, err)
		}
	}
	return reconcile.Result{RequeueAfter: Interval}, nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	err := builder.ControllerManagedBy(m).
		Named(controllerName).
		For(&v1alpha1.ScalewayNodeClass{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
	if err != nil {
		return fmt.Errorf("register the NodeClass readiness controller: %w", err)
	}
	return nil
}

func (c *Controller) check(ctx context.Context, nc *v1alpha1.ScalewayNodeClass) (reason, message string) {
	if err := userdata.ValidateClass(nc.Spec); err != nil {
		return ReasonInvalidField, err.Error()
	}
	id, zone := string(nc.Spec.SecurityGroupID), nc.Spec.Zone
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.api.GetSecurityGroup(callCtx, &instance.GetSecurityGroupRequest{Zone: scw.Zone(zone), SecurityGroupID: id})
	switch {
	case notFound(err):
		return ReasonSecurityGroupNotFound, fmt.Sprintf("security group %s was not found in zone %s", id, zone)
	case unauthorized(err):
		log.FromContext(ctx).Error(err, "the Scaleway API refused the key", "nodeclass", nc.Name)
		return ReasonUnauthorized, fmt.Sprintf("the Scaleway API refused the key while reading security group %s", id)
	case err != nil:
		log.FromContext(ctx).Error(err, "the Scaleway API did not answer", "nodeclass", nc.Name)
		return ReasonCloudUnreachable, fmt.Sprintf("the Scaleway API did not answer a read of security group %s; the check runs again", id)
	case resp == nil || resp.SecurityGroup == nil:
		return ReasonCloudUnreachable, fmt.Sprintf("the Scaleway API answered a read of security group %s without the group", id)
	case resp.SecurityGroup.Project != c.project:
		return ReasonSecurityGroupIsForeign, fmt.Sprintf("security group %s of zone %s is not in the controller's Project %s", id, zone, c.project)
	case resp.SecurityGroup.ProjectDefault:
		return ReasonSecurityGroupIsDefault, fmt.Sprintf("security group %s is the default group of zone %s; name a group made for the nodes", id, zone)
	}
	return "", ""
}

func notFound(err error) bool {
	var missing *scw.ResourceNotFoundError
	var resp *scw.ResponseError
	return errors.As(err, &missing) || (errors.As(err, &resp) && resp.StatusCode == http.StatusNotFound)
}

func unauthorized(err error) bool {
	var denied *scw.PermissionsDeniedError
	var authn *scw.DeniedAuthenticationError
	var authnValue scw.DeniedAuthenticationError
	var resp *scw.ResponseError
	return errors.As(err, &denied) || errors.As(err, &authn) || errors.As(err, &authnValue) ||
		(errors.As(err, &resp) && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden))
}
