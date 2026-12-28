package kapsule_test

import (
	"context"
	"slices"
	"strings"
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
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
)

type altered struct {
	*cloud
	pool func(*k8s.Pool) *k8s.Pool
	node func(*k8s.Node) *k8s.Node
}

func (a *altered) ListPools(ctx context.Context) ([]*k8s.Pool, error) {
	all, err := a.cloud.ListPools(ctx)
	var out []*k8s.Pool
	for _, pool := range all {
		if pool.ID != systemID {
			pool = a.pool(pool)
		}
		if pool != nil {
			out = append(out, pool)
		}
	}
	return out, err
}

func (a *altered) ListNodes(ctx context.Context) ([]*k8s.Node, error) {
	all, err := a.cloud.ListNodes(ctx)
	var out []*k8s.Node
	for _, node := range all {
		copied := *node
		found := &copied
		if node.PoolID != systemID {
			found = a.node(found)
		}
		if found != nil {
			out = append(out, found)
		}
	}
	return out, err
}

func (w *world) alter(pool func(*k8s.Pool) *k8s.Pool, node func(*k8s.Node) *k8s.Node) {
	if pool == nil {
		pool = func(p *k8s.Pool) *k8s.Pool { return p }
	}
	if node == nil {
		node = func(n *k8s.Node) *k8s.Node { return n }
	}
	config := w.Config
	config.API = &altered{cloud: w.cloud, pool: pool, node: node}
	w.Provider = kapsule.NewProvider(config)
	w.cleaner = kapsule.NewCleaner(w.Provider, w.kube, w.kube)
}

func (w *world) likeCore(t *testing.T, nc *karpv1.NodeClaim) (*karpv1.NodeClaim, error) {
	t.Helper()
	var last error
	for pause := time.Second; time.Since(nc.CreationTimestamp.Time) < 5*time.Minute; pause = min(2*pause, time.Minute) {
		got, err := w.Create(t.Context(), nc)
		if err == nil || cloudprovider.IsInsufficientCapacityError(err) {
			return got, err
		}
		last = err
		time.Sleep(pause)
	}
	return nil, last
}

func only(nc *karpv1.NodeClaim, name string) *karpv1.NodeClaim {
	nc.Spec.Requirements = []karpv1.NodeSelectorRequirementWithMinValues{{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{name}}}
	return nc
}

func (w *world) ready(t *testing.T, nc *karpv1.NodeClaim) {
	t.Helper()
	for _, condition := range []string{karpv1.ConditionTypeLaunched, karpv1.ConditionTypeRegistered, karpv1.ConditionTypeInitialized} {
		nc.StatusConditions().SetTrue(condition)
	}
	w.add(t, nc)
}

func (w *world) exists(t *testing.T, nc *karpv1.NodeClaim) bool {
	t.Helper()
	err := w.kube.Get(t.Context(), client.ObjectKeyFromObject(nc), &karpv1.NodeClaim{})
	if client.IgnoreNotFound(err) != nil {
		t.Fatalf("read the claim: %v", err)
	}
	return err == nil
}

func TestALaunchThatAlwaysFailsIsOrderedLessAndLess(t *testing.T) {
	young := func(p *k8s.Pool) bool { return time.Since(*p.CreatedAt) < 30*time.Second }
	for name, tc := range map[string]struct {
		pool func(*k8s.Pool) *k8s.Pool
		node func(*k8s.Node) *k8s.Node
	}{
		"pool deleted while it starts": {func(p *k8s.Pool) *k8s.Pool {
			if !young(p) {
				p.Status = k8s.PoolStatusDeleting
			}
			return p
		}, nil},
		"name changed while it starts": {func(p *k8s.Pool) *k8s.Pool {
			if !young(p) {
				p.ClusterID = "other"
			}
			return p
		}, nil},
		"server ID of another zone": {nil, func(n *k8s.Node) *k8s.Node {
			n.ProviderID = strings.Replace(n.ProviderID, "pl-waw-1", "pl-waw-2", 1)
			return n
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				w.alter(tc.pool, tc.node)
				for n, start := 1, time.Now(); time.Since(start) < 24*time.Hour; n++ {
					if _, err := w.likeCore(t, numbered(n)); err == nil {
						t.Fatal("the launch worked")
					}
					w.cloud.pools, w.cloud.nodes = w.cloud.pools[:1], w.cloud.nodes[:1]
					time.Sleep(10 * time.Second)
				}
				if got := len(w.cloud.requests); got < 5 || got > 20 {
					t.Errorf("%d servers were ordered in a day, want at most 20", got)
				}
				if !slices.Contains(w.recorder.reasons, "LaunchFailed") {
					t.Errorf("events = %q, want LaunchFailed", w.recorder.reasons)
				}
			})
		})
	}
}

func TestReplacedTagsDoNotLoseThePool(t *testing.T) {
	for name, claimed := range map[string]bool{"with its claim": true, "without a claim": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				retagged := func(p *k8s.Pool) *k8s.Pool {
					if time.Since(*p.CreatedAt) > 10*time.Second {
						for _, stored := range w.cloud.pools[1:] {
							stored.Tags = []string{"cost=ops"}
						}
						p.Tags = []string{"cost=ops"}
					}
					return p
				}
				w.alter(retagged, nil)
				nc := claim()
				w.launch(t, nc)
				if !claimed {
					w.clean(t, 2)
				} else {
					w.ready(t, nc)
					w.add(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1", Labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true"}}})
					w.clean(t, 70)
					if len(w.cloud.deleted) != 0 || !slices.Contains(w.recorder.reasons, "PoolChanged") {
						t.Fatalf("deleted %q, events %q; want the pool kept and an event", w.cloud.deleted, w.recorder.reasons)
					}
					if err := w.Delete(t.Context(), nc); err != nil {
						t.Fatalf("Delete: %v", err)
					}
				}
				if !slices.Equal(w.cloud.deleted, []string{"pool-1"}) {
					t.Fatalf("deleted %q, want pool-1", w.cloud.deleted)
				}
			})
		})
	}
}

func TestTheTagsOfAnotherClusterAreRespectedAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.launch(t, claim())
		w.cloud.pools[1].Tags = nil
		w.alter(nil, nil)
		w.clean(t, 30)
		if len(w.cloud.deleted) != 0 {
			t.Fatalf("deleted %q without any proof", w.cloud.deleted)
		}
	})
}

func TestOneListWithoutThePoolDoesNotEndTheLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		reads := 0
		w.alter(func(p *k8s.Pool) *k8s.Pool {
			reads++
			if reads == 3 {
				return nil
			}
			return p
		}, nil)
		w.launch(t, claim())
		if reads < 4 || len(w.cloud.requests) != 1 {
			t.Fatalf("%d reads and %d orders, want the launch to go on after the third read", reads, len(w.cloud.requests))
		}
	})
}

func TestAListWithoutAnyPoolIsAnError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.cloud.pools = nil
		if got, err := w.List(t.Context()); err == nil {
			t.Fatalf("List = %v, want an error: a cluster always has a pool", got)
		}
	})
}

func TestAfterABadServerAnotherTypeIsTried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.neverJoins(t, numbered(1))
		w.launch(t, numbered(2))
		w.launch(t, only(numbered(3), "DEV1-M"))
		time.Sleep(3 * time.Hour)
		w.launch(t, numbered(4))
		var got []string
		for _, req := range w.cloud.requests {
			got = append(got, req.NodeType)
		}
		if want := []string{"DEV1-M", "DEV1-L", "DEV1-M", "DEV1-M"}; !slices.Equal(got, want) {
			t.Fatalf("ordered %q, want %q", got, want)
		}
	})
}

func TestGoodNodesDoNotHideABadType(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		bad, sawOnlyBadPaused := 0, false
		for n, start := 1, time.Now(); time.Since(start) < 24*time.Hour; n++ {
			nc := only(numbered(n), "DEV1-M")
			if _, err := w.Create(t.Context(), nc); err == nil {
				bad++
				w.cloud.settle()
				time.Sleep(15 * time.Minute)
				if err := w.Delete(t.Context(), nc); err != nil {
					t.Fatalf("Delete: %v", err)
				}
			}
			time.Sleep(time.Minute)
			good := only(numbered(100000+n), "DEV1-L")
			if _, err := w.Create(t.Context(), good); err == nil {
				w.cloud.settle()
				w.ready(t, good)
				w.clean(t, 1)
				if err := w.kube.Delete(t.Context(), good); err != nil {
					t.Fatalf("delete the good claim: %v", err)
				}
			}
			w.cloud.pools, w.cloud.nodes = w.cloud.pools[:1], w.cloud.nodes[:1]
			listed, err := w.GetInstanceTypes(t.Context(), pool())
			if err != nil {
				t.Fatalf("GetInstanceTypes: %v", err)
			}
			free := map[string]bool{}
			for _, it := range listed {
				free[it.Name] = len(it.Offerings.Available()) > 0
			}
			sawOnlyBadPaused = sawOnlyBadPaused || !free["DEV1-M"] && free["DEV1-L"]
		}
		if bad < 5 || bad > 20 || !sawOnlyBadPaused {
			t.Errorf("%d bad servers in a day, only the bad type paused: %t; want at most 20 and true", bad, sawOnlyBadPaused)
		}
	})
}

func TestAServerThatNeverJoinsIsRemovedAfterTwentyMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		w.cloud.pools[1].Status = k8s.PoolStatusScaling
		time.Sleep(15*time.Minute - time.Since(nc.CreationTimestamp.Time))
		for len(w.cloud.deleted) == 0 && time.Since(nc.CreationTimestamp.Time) < time.Hour {
			if err := w.Delete(t.Context(), nc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			time.Sleep(5 * time.Second)
		}
		if took := time.Since(nc.CreationTimestamp.Time); took < 19*time.Minute || took > 21*time.Minute {
			t.Errorf("the server was removed after %s, want 20 minutes", took)
		}
	})
}

func TestAClaimThatWasDeletedEarlyIsNoBadServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		w.cloud.pools[1].Status = k8s.PoolStatusScaling
		now := metav1.Now()
		nc.DeletionTimestamp = &now
		for time.Since(nc.CreationTimestamp.Time) < 30*time.Minute {
			if err := w.Delete(t.Context(), nc); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			time.Sleep(time.Minute)
		}
		if slices.Contains(w.recorder.reasons, "ServerNotJoined") || !slices.Equal(w.cloud.deleted[:1], []string{"pool-1"}) {
			t.Errorf("events = %q, deleted %q", w.recorder.reasons, w.cloud.deleted)
		}
	})
}

func TestPoolsThatCannotGoDoNotBlockTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		for n := range 8 {
			w.launch(t, numbered(n))
		}
		for _, pool := range w.cloud.pools[1:7] {
			pool.Size = 2
		}
		w.clean(t, 3)
		if want := []string{"pool-7", "pool-8"}; !slices.Equal(w.cloud.deleted, want) {
			t.Fatalf("deleted %q, want %q", w.cloud.deleted, want)
		}
	})
}

func TestOnlyFivePoolsAreDeletedPerPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		for n := range 8 {
			w.launch(t, numbered(n))
		}
		w.clean(t, 2)
		if len(w.cloud.deleted) != 5 {
			t.Fatalf("deleted %q in the first pass that may delete, want 5", w.cloud.deleted)
		}
	})
}

func TestANodeThatKapsuleDoesNotListIsNotLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		hidden := false
		w.alter(nil, func(n *k8s.Node) *k8s.Node {
			if hidden {
				return nil
			}
			return n
		})
		nc := claim()
		w.launch(t, nc)
		w.add(t, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-pool-1", Labels: map[string]string{karpv1.NodeRegisteredLabelKey: "true", "k8s.scaleway.com/pool": "pool-1"}},
			Spec:       corev1.NodeSpec{ProviderID: nc.Status.ProviderID},
		})
		hidden = true
		w.clean(t, 30)
		if len(w.cloud.deleted) != 0 || !slices.Contains(w.recorder.reasons, "NoNodeClaim") {
			t.Fatalf("deleted %q, events %q; want the node kept and an event", w.cloud.deleted, w.recorder.reasons)
		}
	})
}

func TestAnExtraNodeDoesNotEndTheClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		nc.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
		w.add(t, nc)
		now := time.Now()
		extra := &k8s.Node{ID: "extra", PoolID: "pool-1", Name: "extra", Status: k8s.NodeStatusCreationError, ProviderID: "scaleway://instance/pl-waw-1/88888888-0000-4000-8000-000000000000", CreatedAt: &now}
		w.cloud.nodes = slices.Insert(w.cloud.nodes, 1, extra)
		w.clean(t, 2)
		if !w.exists(t, nc) {
			t.Fatal("the claim was ended because of a node that is not its own")
		}
	})
}

func TestOnlyAUsableNodeLiftsThePause(t *testing.T) {
	for name, usable := range map[string]bool{"registered": false, "initialized": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				good := numbered(50)
				w.launch(t, good)
				w.cloud.createErr = &scw.ResponseError{StatusCode: 400}
				for n := range 3 {
					if _, err := w.Create(t.Context(), numbered(n)); err == nil {
						t.Fatal("Create worked")
					}
				}
				w.cloud.createErr = nil
				time.Sleep(time.Second)
				good.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
				if usable {
					good.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
				}
				w.add(t, good)
				if _, err := w.cleaner.Reconcile(t.Context()); err != nil {
					t.Fatalf("cleaner: %v", err)
				}
				if _, err := w.Create(t.Context(), numbered(9)); (err == nil) != usable {
					t.Errorf("Create = %v, want it to work: %t", err, usable)
				}
			})
		})
	}
}

func TestAPoolOfTheUserMayStartWithKarpenter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.cloud.pools[0].Name = "karpenter-system"
		nc := claim()
		w.launch(t, nc)
		if err := w.Delete(t.Context(), nc); err != nil || !slices.Equal(w.cloud.deleted, []string{"pool-1"}) {
			t.Fatalf("Delete = %v, deleted %q; want pool-1", err, w.cloud.deleted)
		}
	})
}

func TestAPauseIsReportedOnTheClass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		look := func() bool {
			if _, err := w.GetInstanceTypes(t.Context(), pool()); err != nil {
				t.Fatalf("GetInstanceTypes: %v", err)
			}
			return slices.Contains(w.recorder.reasons, "CreationPaused")
		}
		if look() {
			t.Fatal("a pause is reported although there is none")
		}
		for n := range 3 {
			w.neverJoins(t, numbered(n))
		}
		if !look() {
			t.Fatalf("events = %q, want CreationPaused", w.recorder.reasons)
		}
	})
}

func TestEveryKindOfBadLaunchCounts(t *testing.T) {
	for name, set := range map[string]func(*world){
		"no clear answer":   func(w *world) { w.cloud.createErr = &scw.ResponseError{StatusCode: 500} },
		"no server in time": func(w *world) { w.cloud.bootTime = time.Hour },
		"creation error":    func(w *world) { w.cloud.failure = "no" },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				set(w)
				for n := range 3 {
					if _, err := w.Create(t.Context(), only(numbered(n), []string{"DEV1-M", "DEV1-L", "PRO2-S"}[n])); err == nil {
						t.Fatal("Create worked")
					}
				}
				before := len(w.cloud.requests)
				if _, err := w.Create(t.Context(), numbered(9)); !cloudprovider.IsInsufficientCapacityError(err) || !strings.Contains(err.Error(), "paused") {
					t.Errorf("Create = %v, want a pause", err)
				}
				if before != 3 || len(w.cloud.requests) != before {
					t.Errorf("%d orders and then %d, want 3 and no more", before, len(w.cloud.requests))
				}
			})
		})
	}
}

func TestTheSecondPoolOfAClaimIsDeleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		w.add(t, nc)
		older := *w.cloud.pools[1]
		before := older.CreatedAt.Add(-time.Minute)
		older.ID, older.CreatedAt = "older", &before
		w.cloud.pools = append(w.cloud.pools, &older)
		w.clean(t, 3)
		if !slices.Equal(w.cloud.deleted, []string{"older"}) {
			t.Fatalf("deleted %q, want only the pool without the server of the claim", w.cloud.deleted)
		}
	})
}

type mute struct{ *cloud }

func (mute) GetServer(context.Context, *instance.GetServerRequest) (*instance.GetServerResponse, error) {
	return &instance.GetServerResponse{}, nil
}

func TestAnAnswerWithoutAServerDoesNotMeanGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		config := w.Config
		config.Instances = mute{w.cloud}
		w.Provider = kapsule.NewProvider(config)
		if _, err := w.Get(t.Context(), nc.Status.ProviderID); err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
			t.Errorf("Get = %v, want an error that does not say the server is gone", err)
		}
		w.cloud.pools, w.cloud.nodes = w.cloud.pools[:1], w.cloud.nodes[:1]
		if err := w.Delete(t.Context(), nc); err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
			t.Errorf("Delete = %v, want an error that does not say the server is gone", err)
		}
	})
}
