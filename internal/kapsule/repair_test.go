package kapsule_test

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/operator/options"
)

func TestABrokenNodeIsReplacedAfterHalfAnHour(t *testing.T) {
	w := newWorld(t, readyClass())
	ctx := options.ToContext(t.Context(), &options.Options{FeatureGates: options.FeatureGates{NodeRepair: true}})
	matcher, err := health.NewRepairPolicyMatcher(ctx, w.Provider)
	if err != nil {
		t.Fatalf("Karpenter refuses the rules: %v", err)
	}
	for status, broken := range map[corev1.ConditionStatus]bool{corev1.ConditionTrue: false, corev1.ConditionFalse: true, corev1.ConditionUnknown: true} {
		if got := matcher.Matches(corev1.NodeCondition{Type: corev1.NodeReady, Status: status, Reason: "AnyReason"}); got != broken {
			t.Errorf("a node with Ready=%s counts as broken: %t, want %t", status, got, broken)
		}
	}
	for _, rule := range w.RepairPolicies() {
		if rule.TolerationDuration != 30*time.Minute || rule.TerminationGracePeriod == nil || *rule.TerminationGracePeriod != 10*time.Minute || rule.Action != cloudprovider.ReplaceNode {
			t.Errorf("rule = %+v, want a replacement after 30 minutes and 10 minutes to empty the node", rule)
		}
	}
}

func TestAClaimEndsWhenItsPoolIsDeletedByHand(t *testing.T) {
	for name, tc := range map[string]struct {
		launched bool
		status   k8s.PoolStatus
		ends     bool
	}{
		"deleted by hand":        {launched: true, status: k8s.PoolStatusDeleting, ends: true},
		"still being created":    {status: k8s.PoolStatusDeleting},
		"a pool that is healthy": {launched: true, status: k8s.PoolStatusReady},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				nc := claim()
				w.launch(t, nc)
				if tc.launched {
					nc.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
					nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
				}
				w.add(t, nc)
				w.add(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1", Labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true"}}, Spec: corev1.NodeSpec{ProviderID: nc.Status.ProviderID}})
				w.cloud.pools[1].Status = tc.status
				w.clean(t, 1)
				err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(nc), &karpv1.NodeClaim{})
				if client.IgnoreNotFound(err) != nil {
					t.Fatalf("read the claim: %v", err)
				}
				if ended := err != nil; ended != tc.ends || slices.Contains(w.recorder.reasons, "PoolDeleted") != tc.ends {
					t.Errorf("ended = %t, events = %q, want ended = %t", ended, w.recorder.reasons, tc.ends)
				}
			})
		})
	}
}
