package kapsule_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
)

func same(t *testing.T, a, b any) bool {
	t.Helper()
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	if errX != nil || errY != nil {
		t.Fatalf("marshal: %v, %v", errX, errY)
	}
	return bytes.Equal(x, y)
}

func TestTheCleanerDeletesOnlyWhatNobodyUses(t *testing.T) {
	node := func(change func(*corev1.Node)) *corev1.Node {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: karpv1.UnregisteredTaintKey, Effect: corev1.TaintEffectNoExecute}}}}
		change(n)
		return n
	}
	for name, tc := range map[string]struct {
		prepare func(*testing.T, *world, *karpv1.NodeClaim)
		passes  int
		want    int
	}{
		"no claim, one pass": {func(*testing.T, *world, *karpv1.NodeClaim) {}, 1, 0},
		"no claim, two pass": {func(*testing.T, *world, *karpv1.NodeClaim) {}, 2, 1},
		"a claim":            {func(t *testing.T, w *world, nc *karpv1.NodeClaim) { w.add(t, nc) }, 5, 0},
		"node never joined":  {func(t *testing.T, w *world, _ *karpv1.NodeClaim) { w.add(t, node(func(*corev1.Node) {})) }, 2, 1},
		"node was registered": {func(t *testing.T, w *world, _ *karpv1.NodeClaim) {
			w.add(t, node(func(n *corev1.Node) { n.Labels = map[string]string{karpv1.NodeRegisteredLabelKey: "true"} }))
		}, 5, 0},
		"node lost its taint": {func(t *testing.T, w *world, _ *karpv1.NodeClaim) {
			w.add(t, node(func(n *corev1.Node) { n.Spec.Taints = nil }))
		}, 5, 0},
		"old with a server": {func(*testing.T, *world, *karpv1.NodeClaim) { time.Sleep(time.Hour) }, 5, 0},
		"being set up":      {func(_ *testing.T, w *world, _ *karpv1.NodeClaim) { w.cloud.pools[1].Status = k8s.PoolStatusScaling }, 15, 0},
		"set up forever":    {func(_ *testing.T, w *world, _ *karpv1.NodeClaim) { w.cloud.pools[1].Status = k8s.PoolStatusScaling }, 23, 1},
		"locked":            {func(_ *testing.T, w *world, _ *karpv1.NodeClaim) { w.cloud.pools[1].Status = k8s.PoolStatusLocked }, 5, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				nc := claim()
				w.launch(t, nc)
				tc.prepare(t, w, nc)
				w.clean(t, tc.passes)
				if len(w.cloud.deleted) != tc.want {
					t.Fatalf("deleted %q, want %d", w.cloud.deleted, tc.want)
				}
			})
		})
	}
}

func (w *world) add(t *testing.T, obj client.Object) {
	t.Helper()
	if err := w.kube.Create(t.Context(), obj); err != nil {
		t.Fatalf("create %T: %v", obj, err)
	}
}

func TestTheCleanerDeletesNothingWhenAListFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.launch(t, claim())
		w.clean(t, 1)
		w.cloud.listErr = errors.New("down")
		if _, err := w.cleaner.Reconcile(t.Context()); err == nil || len(w.cloud.deleted) != 0 {
			t.Fatalf("cleaner = %v, deleted %q", err, w.cloud.deleted)
		}
	})
}

func TestAClaimWhoseServerFailedIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		nc.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
		w.add(t, nc)
		w.clean(t, 1)
		if err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(nc), &karpv1.NodeClaim{}); err != nil {
			t.Fatalf("a healthy claim: %v", err)
		}
		w.cloud.nodes[1].Status = k8s.NodeStatusCreationError
		w.clean(t, 1)
		if err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(nc), &karpv1.NodeClaim{}); client.IgnoreNotFound(err) != nil || err == nil {
			t.Fatalf("a claim without a server is still there: %v", err)
		}
	})
}

func TestTheStartTaintIsRemovedAgainFromARegisteredNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
		w.add(t, nc)
		w.add(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1", Labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true"}},
			Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: karpv1.UnregisteredTaintKey, Effect: corev1.TaintEffectNoExecute}, {Key: "mine", Effect: corev1.TaintEffectNoSchedule}}}})
		w.clean(t, 1)
		got := &corev1.Node{}
		if err := w.kube.Get(t.Context(), client.ObjectKey{Name: "node-pool-1"}, got); err != nil || len(got.Spec.Taints) != 1 || got.Spec.Taints[0].Key != "mine" {
			t.Fatalf("taints = %v, %v; want only the user's", got.Spec.Taints, err)
		}
	})
}

func TestAClassIsReadyOnlyWhenNodesCanWork(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*world, *v1alpha1.KapsuleNodeClass)
		reason string
	}{
		"all good":              {func(*world, *v1alpha1.KapsuleNodeClass) {}, "Ready"},
		"another Project":       {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.cluster.ProjectID = "x" }, kapsule.ReasonCluster},
		"not a Kapsule cluster": {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.cluster.Type = "multicloud" }, kapsule.ReasonCluster},
		"cluster is deleted":    {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.cluster.Status = k8s.ClusterStatusDeleting }, kapsule.ReasonCluster},
		"no fixed pool":         {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.pools[0].Name = kapsule.PoolName(claimUID) }, kapsule.ReasonFixedPool},
		"no gateway":            {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.gateways = nil }, kapsule.ReasonNetwork},
		"public IP, no gateway": {func(w *world, c *v1alpha1.KapsuleNodeClass) { w.cloud.gateways, c.Spec.PublicIP = nil, true }, "Ready"},
		"public IP, open group": {func(w *world, c *v1alpha1.KapsuleNodeClass) {
			c.Spec.PublicIP = true
			w.cloud.group.InboundDefaultPolicy = instance.SecurityGroupPolicyAccept
		}, kapsule.ReasonSecurityGroup},
		"gateway without NAT":   {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.gateways[0].MasqueradeEnabled = false }, kapsule.ReasonNetwork},
		"gateway without route": {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.gateways[0].PushDefaultRoute = false }, kapsule.ReasonNetwork},
		"group open": {func(w *world, _ *v1alpha1.KapsuleNodeClass) {
			w.cloud.group.InboundDefaultPolicy = instance.SecurityGroupPolicyAccept
		}, kapsule.ReasonSecurityGroup},
		"group not stateful":     {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.group.Stateful = false }, kapsule.ReasonSecurityGroup},
		"group of another owner": {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.group.Project = "x" }, kapsule.ReasonSecurityGroup},
		"zone in another region": {func(_ *world, c *v1alpha1.KapsuleNodeClass) { c.Spec.Zones[0].Name = "fr-par-1" }, kapsule.ReasonSecurityGroup},
		"zone not loaded":        {func(_ *world, c *v1alpha1.KapsuleNodeClass) { c.Spec.Zones[0].Name = "pl-waw-2" }, kapsule.ReasonCatalog},
		"key refused":            {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.listErr = &scw.PermissionsDeniedError{} }, kapsule.ReasonKeyRefused},
		"no answer":              {func(w *world, _ *v1alpha1.KapsuleNodeClass) { w.cloud.listErr = errors.New("down") }, kapsule.ReasonUnreachable},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				class := readyClass()
				class.Status = v1alpha1.KapsuleNodeClassStatus{}
				w := newWorld(t)
				tc.change(w, class)
				w.add(t, class)
				if _, err := kapsule.NewClassController(w.Provider, w.kube).Reconcile(t.Context(), class); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				got := &v1alpha1.KapsuleNodeClass{}
				if err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(class), got); err != nil {
					t.Fatal(err)
				}
				if ready := got.StatusConditions().Get("Ready"); ready.Reason != tc.reason || ready.IsTrue() != (tc.reason == "Ready") {
					t.Fatalf("Ready = %+v, want reason %s", ready, tc.reason)
				}
			})
		})
	}
}

func TestAShortOutageKeepsAClassReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		class := readyClass()
		w := newWorld(t, class)
		c := kapsule.NewClassController(w.Provider, w.kube)
		ready := func() bool {
			got := &v1alpha1.KapsuleNodeClass{}
			if err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(class), got); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Reconcile(t.Context(), got); err != nil {
				t.Fatal(err)
			}
			return got.StatusConditions().Get("Ready").IsTrue()
		}
		if !ready() {
			t.Fatal("not ready at the start")
		}
		w.cloud.listErr = errors.New("down")
		time.Sleep(9 * time.Minute)
		if !ready() {
			t.Error("a 9 minute outage made the class not ready")
		}
		time.Sleep(time.Minute)
		if ready() {
			t.Error("the class is still ready after 10 minutes without an answer")
		}
	})
}

func TestTheControllerProvesItsCluster(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*world, *corev1.Node)
		want   error
	}{
		"right cluster":     {func(*world, *corev1.Node) {}, nil},
		"wrong cluster":     {func(_ *world, n *corev1.Node) { n.Spec.ProviderID = "scaleway://instance/pl-waw-1/other" }, kapsule.ErrWrongCluster},
		"no server ID":      {func(w *world, n *corev1.Node) { n.Spec.ProviderID, w.cloud.nodes[0].ProviderID = "", "" }, kapsule.ErrWrongCluster},
		"on a node it made": {func(_ *world, n *corev1.Node) { n.Labels = map[string]string{karpv1.NodePoolLabelKey: "x"} }, kapsule.ErrOwnNode},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}, Spec: corev1.NodeSpec{ProviderID: w.cloud.nodes[0].ProviderID}}
			w.cloud.bootTime = time.Hour
			tc.change(w, node)
			w.add(t, node)
			w.add(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "karpenter", Name: "karpenter-0"}, Spec: corev1.PodSpec{NodeName: "n"}})
			if err := kapsule.Prove(t.Context(), w.kube, w.cloud, project, "karpenter", "karpenter-0"); !errors.Is(err, tc.want) {
				t.Fatalf("Prove = %v, want %v", err, tc.want)
			}
			if err := kapsule.Prove(t.Context(), w.kube, w.cloud, "another", "karpenter", "karpenter-0"); err == nil {
				t.Error("a cluster of another Project is accepted")
			}
		})
	}
}

func TestAFailedZoneDoesNotStopTheOthersFromLoading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		class := readyClass()
		class.Spec.Zones = append([]v1alpha1.KapsuleZone{{Name: "pl-waw-3", SecurityGroupID: group}}, class.Spec.Zones...)
		w := newWorld(t, class)
		time.Sleep(time.Hour)
		if err := w.LoadCatalog(t.Context(), w.kube); err == nil {
			t.Error("the zone without prices is not reported")
		}
		if at, ok := w.Catalog.LastRefresh(waw); !ok || !at.Equal(time.Now()) {
			t.Errorf("%s was loaded at %v, want now", waw, at)
		}
	})
}
