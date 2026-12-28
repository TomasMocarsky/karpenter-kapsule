package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	controllerName = "nodeclaim.bootstraptoken"
	conflictRetry  = time.Second
)

type Controller struct {
	kube client.Client
}

func NewController(kube client.Client) *Controller {
	return &Controller{kube: kube}
}

func (c *Controller) Reconcile(ctx context.Context, nc *karpv1.NodeClaim) (reconcile.Result, error) {
	id, ok := nc.Annotations[AnnotationTokenID]
	if !ok || (!registered(nc) && nc.DeletionTimestamp.IsZero()) {
		return reconcile.Result{}, nil
	}
	err := Delete(ctx, c.kube, id)
	if errors.Is(err, ErrInvalidTokenID) {
		log.FromContext(ctx).Info("dropped an invalid bootstrap token annotation", "nodeclaim", nc.Name)
	} else if err != nil {
		return reconcile.Result{}, err
	}
	before := nc.DeepCopy()
	delete(nc.Annotations, AnnotationTokenID)
	err = c.kube.Patch(ctx, nc, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return reconcile.Result{RequeueAfter: conflictRetry}, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("remove the bootstrap token annotation of NodeClaim %s: %w", nc.Name, err)
	}
	return reconcile.Result{}, nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	err := builder.ControllerManagedBy(m).
		Named(controllerName).
		For(&karpv1.NodeClaim{}, builder.WithPredicates(predicate.NewPredicateFuncs(hasToken))).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
	if err != nil {
		return fmt.Errorf("register the bootstrap token controller: %w", err)
	}
	return nil
}

func hasToken(obj client.Object) bool {
	_, ok := obj.GetAnnotations()[AnnotationTokenID]
	return ok
}

func registered(nc *karpv1.NodeClaim) bool {
	for _, cond := range nc.Status.Conditions {
		if cond.Type == karpv1.ConditionTypeRegistered {
			return cond.Status == metav1.ConditionTrue
		}
	}
	return false
}
