package kapsule_test

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
)

func numbered(n int) *karpv1.NodeClaim {
	nc := claim()
	nc.UID = types.UID(fmt.Sprintf("%08d-0000-4000-8000-000000000000", n))
	nc.Name = fmt.Sprintf("default-%d", n)
	return nc
}

func (w *world) neverJoins(t *testing.T, nc *karpv1.NodeClaim) {
	t.Helper()
	w.launch(t, nc)
	time.Sleep(15 * time.Minute)
	if err := w.Delete(t.Context(), nc); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestServersThatNeverJoinAreOrderedLessAndLess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		for n, start := 1, time.Now(); time.Since(start) < 24*time.Hour; n++ {
			nc := numbered(n)
			if _, err := w.Create(t.Context(), nc); err != nil {
				if !cloudprovider.IsInsufficientCapacityError(err) {
					t.Fatalf("Create = %v", err)
				}
				time.Sleep(time.Minute)
				continue
			}
			w.cloud.settle()
			time.Sleep(15 * time.Minute)
			if err := w.Delete(t.Context(), nc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			w.cloud.finishDeletes()
		}
		if got := len(w.cloud.requests); got < 5 || got > 20 {
			t.Errorf("%d servers were ordered in a day although none ever joined, want at most 20", got)
		}
		if !slices.Contains(w.recorder.reasons, "ServerNotJoined") {
			t.Errorf("events = %q, want ServerNotJoined", w.recorder.reasons)
		}
	})
}

func TestManyBadServersAtOnceCountAsOneRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		var round []*karpv1.NodeClaim
		for n := range 10 {
			round = append(round, numbered(n))
			w.launch(t, round[n])
		}
		time.Sleep(15 * time.Minute)
		for _, nc := range round {
			if err := w.Delete(t.Context(), nc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
		time.Sleep(61 * time.Second)
		w.launch(t, numbered(50))
	})
}

func TestAPausedClassDoesNotStopTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		other := readyClass()
		other.Name = "other"
		w := newWorld(t, readyClass(), other)
		for n := range 3 {
			w.neverJoins(t, numbered(n))
		}
		if _, err := w.Create(t.Context(), numbered(8)); !cloudprovider.IsInsufficientCapacityError(err) {
			t.Errorf("Create on the broken class = %v, want a pause", err)
		}
		nc := numbered(9)
		nc.Spec.NodeClassRef.Name = "other"
		w.launch(t, nc)
	})
}

func TestABadLaunchIsCountedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		var bad []*karpv1.NodeClaim
		for n := range 3 {
			bad = append(bad, numbered(n))
			w.launch(t, bad[n])
		}
		good := numbered(7)
		w.launch(t, good)
		time.Sleep(15 * time.Minute)
		for _, nc := range bad {
			if err := w.Delete(t.Context(), nc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
		time.Sleep(time.Second)
		good.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
		good.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
		w.add(t, good)
		w.add(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-4"}, Spec: corev1.NodeSpec{ProviderID: good.Status.ProviderID}})
		if _, err := w.cleaner.Reconcile(t.Context()); err != nil {
			t.Fatalf("cleaner: %v", err)
		}
		for _, nc := range bad {
			if err := w.Delete(t.Context(), nc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
		w.launch(t, numbered(9))
	})
}

func TestAServerWithoutClaimAndNodeIsRemovedAtAnyAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.launch(t, claim())
		time.Sleep(48 * time.Hour)
		w.clean(t, 9)
		if len(w.cloud.deleted) != 0 {
			t.Fatalf("deleted %q after 9 minutes, want a longer look at an old pool", w.cloud.deleted)
		}
		w.clean(t, 2)
		if !slices.Equal(w.cloud.deleted, []string{"pool-1"}) {
			t.Fatalf("deleted %q, want pool-1", w.cloud.deleted)
		}
	})
}

func TestANodeWithoutAClaimIsKeptAndReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.launch(t, claim())
		w.add(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1", Labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true"}}})
		w.clean(t, 30)
		if len(w.cloud.deleted) != 0 || !slices.Contains(w.recorder.reasons, "NoNodeClaim") {
			t.Fatalf("deleted %q, events %q; want the node kept and an event", w.cloud.deleted, w.recorder.reasons)
		}
	})
}

func TestAClaimWhoseNodeWasDeletedByHandIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
		w.add(t, nc)
		exists := func() bool {
			err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(nc), &karpv1.NodeClaim{})
			if client.IgnoreNotFound(err) != nil {
				t.Fatalf("read the claim: %v", err)
			}
			return err == nil
		}
		node := func() *corev1.Node {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1", Labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true"}}, Spec: corev1.NodeSpec{ProviderID: nc.Status.ProviderID}}
		}
		w.clean(t, 8)
		w.add(t, node())
		w.clean(t, 1)
		if err := w.kube.Delete(t.Context(), node()); err != nil {
			t.Fatal(err)
		}
		w.clean(t, 8)
		if !exists() {
			t.Fatal("the claim was ended although its node came back in between")
		}
		w.clean(t, 3)
		if exists() || !slices.Contains(w.recorder.reasons, "NodeMissing") {
			t.Fatalf("the claim without a node still exists or no event says why: %q", w.recorder.reasons)
		}
	})
}

func TestAPoolThatWasChangedByHandIsReported(t *testing.T) {
	for name, change := range map[string]func(*world){
		"larger":      func(w *world) { w.cloud.pools[1].Size = 2 },
		"autoscaling": func(w *world) { w.cloud.pools[1].Autoscaling = true },
		"unchanged":   func(*world) {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				nc := claim()
				w.launch(t, nc)
				w.add(t, nc)
				change(w)
				w.clean(t, 1)
				if got := slices.Contains(w.recorder.reasons, "PoolChanged"); got != (name != "unchanged") {
					t.Errorf("events = %q", w.recorder.reasons)
				}
			})
		})
	}
}

func TestARefusedKeyIsReportedOnTheClass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		class := readyClass()
		w := newWorld(t, class)
		c := kapsule.NewClassController(w.Provider, w.kube)
		check := func() {
			t.Helper()
			if err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(class), class); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Reconcile(t.Context(), class); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
		}
		check()
		if len(w.recorder.reasons) != 0 {
			t.Fatalf("a good class gives the events %q", w.recorder.reasons)
		}
		w.cloud.listErr = &scw.PermissionsDeniedError{}
		check()
		if !slices.Equal(w.recorder.reasons, []string{kapsule.ReasonKeyRefused}) {
			t.Fatalf("events = %q, want %s", w.recorder.reasons, kapsule.ReasonKeyRefused)
		}
	})
}
