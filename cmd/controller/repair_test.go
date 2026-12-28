package main

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func report(ctx context.Context, t *testing.T, name string, status corev1.ConditionStatus) {
	t.Helper()
	node := &corev1.Node{}
	if err := env.Client.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
		t.Fatalf("read node %s: %v", name, err)
	}
	at := metav1.NewTime(time.Now().Add(-time.Hour))
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, Reason: "Test", LastTransitionTime: at, LastHeartbeatTime: at}}
	if err := env.Client.Status().Update(ctx, node); err != nil {
		t.Fatalf("report node %s as %s: %v", name, status, err)
	}
}

func TestWithRepairOnAYoungLostNodeIsLeftAlone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	app := pod(metav1.NamespaceDefault, "app", "", "2")
	cloud, c := beginWith(ctx, t, []string{"settings.featureGates.nodeRepair=true"}, []client.Object{teamClass("default", 50), nodePool()}, app)
	defer func() { c.stop(t) }()
	create(ctx, t, app)
	claims := &karpv1.NodeClaimList{}
	wait(ctx, t, &c, cloud, "the pod on an initialized node", func() bool {
		return env.Client.Get(ctx, client.ObjectKeyFromObject(app), app) == nil && app.Spec.NodeName != "" &&
			env.Client.List(ctx, claims) == nil && len(claims.Items) == 1 && claims.Items[0].StatusConditions().Get(karpv1.ConditionTypeInitialized).IsTrue()
	})

	report(ctx, t, app.Spec.NodeName, corev1.ConditionUnknown)
	time.Sleep(30 * time.Second)
	cloud.mu.Lock()
	if len(cloud.created) != 1 || len(cloud.deleted) != 0 {
		t.Errorf("%d pools were requested and %q deleted, want nothing before 30 minutes", len(cloud.created), cloud.deleted)
	}
	cloud.mu.Unlock()

	report(ctx, t, app.Spec.NodeName, corev1.ConditionTrue)
	if err := env.Client.Delete(ctx, app, client.GracePeriodSeconds(0)); err != nil {
		t.Fatalf("remove the pod: %v", err)
	}
	wait(ctx, t, &c, cloud, "only the system pool", func() bool {
		return len(cloud.pools) == 1 && env.Client.List(ctx, claims) == nil && len(claims.Items) == 0
	})
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.created) != 1 || len(cloud.unknown)+len(cloud.problems) > 0 {
		t.Errorf("created %d pools, unexpected calls %q, problems %v", len(cloud.created), cloud.unknown, cloud.problems)
	}
}
