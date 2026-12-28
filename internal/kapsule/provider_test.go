package kapsule_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
)

func (w *world) launch(t *testing.T, nc *karpv1.NodeClaim) *karpv1.NodeClaim {
	t.Helper()
	got, err := w.Create(t.Context(), nc)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	nc.Status.ProviderID = got.Status.ProviderID
	w.cloud.settle()
	return got
}

func (w *world) clean(t *testing.T, passes int) {
	t.Helper()
	for range passes {
		if _, err := w.cleaner.Reconcile(t.Context()); err != nil {
			t.Fatalf("cleaner: %v", err)
		}
		time.Sleep(time.Minute)
	}
}

func TestNeverTouchAPoolKarpenterDidNotCreate(t *testing.T) {
	good := func() *k8s.Pool {
		old := time.Now().Add(-10 * time.Minute)
		return &k8s.Pool{ID: "p", ClusterID: clusterID, Name: kapsule.PoolName(claimUID), Size: 1, Status: k8s.PoolStatusReady, Zone: waw, CreatedAt: &old,
			Tags: []string{"karpenter-cluster-uid=" + string(identity.ClusterUID), "karpenter-nodeclaim-uid=" + string(claimUID)}}
	}
	cases := map[string]func(*world, *k8s.Pool){
		"no tags":             func(_ *world, p *k8s.Pool) { p.Tags = nil },
		"another cluster tag": func(_ *world, p *k8s.Pool) { p.Tags[0] = "karpenter-cluster-uid=dddddddd-dddd-4ddd-8ddd-dddddddddddd" },
		"two cluster tags":    func(_ *world, p *k8s.Pool) { p.Tags = append(p.Tags, "karpenter-cluster-uid=other") },
		"another claim tag": func(_ *world, p *k8s.Pool) {
			p.Tags[1] = "karpenter-nodeclaim-uid=dddddddd-dddd-4ddd-8ddd-dddddddddddd"
		},
		"another name":    func(_ *world, p *k8s.Pool) { p.Name = "database" },
		"another cluster": func(_ *world, p *k8s.Pool) { p.ClusterID = "other" },
		"made larger":     func(_ *world, p *k8s.Pool) { p.Size = 2 },
		"the last pool":   func(w *world, _ *k8s.Pool) { w.cloud.pools = w.cloud.pools[1:] },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				pool := good()
				w.cloud.pools = append(w.cloud.pools, pool)
				change(w, pool)
				nc := claim()
				nc.Status.ProviderID = w.cloud.nodes[0].ProviderID
				if err := w.Delete(t.Context(), nc); cloudprovider.IsNodeClaimNotFoundError(err) {
					t.Errorf("Delete = %v although the server exists", err)
				}
				w.clean(t, 4)
				if len(w.cloud.deleted) != 0 {
					t.Fatalf("deleted %q", w.cloud.deleted)
				}
			})
		})
	}
	t.Run("the same pool without a change is deleted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, readyClass())
			w.cloud.pools = append(w.cloud.pools, good())
			w.clean(t, 2)
			if !slices.Equal(w.cloud.deleted, []string{"p"}) {
				t.Fatalf("deleted %q, want p", w.cloud.deleted)
			}
		})
	})
}

func TestCreateMakesOnePoolAndReturnsItsServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		got := w.launch(t, nc)
		if got.Status.ProviderID != w.cloud.nodes[1].ProviderID || got.Status.ProviderID == "" {
			t.Errorf("provider ID = %q", got.Status.ProviderID)
		}
		for key, want := range map[string]string{corev1.LabelInstanceTypeStable: "DEV1-M", corev1.LabelTopologyZone: "pl-waw-1", corev1.LabelTopologyRegion: "pl-waw", corev1.LabelArchStable: "amd64", corev1.LabelOSStable: "linux", karpv1.CapacityTypeLabelKey: "on-demand"} {
			if got.Labels[key] != want {
				t.Errorf("label %s = %q, want %q", key, got.Labels[key], want)
			}
		}
		if free := got.Status.Allocatable; free.Memory().Value() <= 0 || free.Memory().Value() > 2852596<<10 {
			t.Errorf("allocatable memory = %s; a real DEV1-M has 2852596Ki", free.Memory())
		}
		size := scw.Size(50) * scw.GB
		want := k8s.CreatePoolRequest{
			Name: "karpenter-" + string(claimUID), Zone: waw, NodeType: "DEV1-M", Size: 1, ContainerRuntime: k8s.RuntimeContainerd,
			Tags: []string{
				"karpenter-cluster=sandbox", "karpenter-cluster-uid=" + string(identity.ClusterUID), "karpenter-nodeclaim=default-x",
				"karpenter-nodeclaim-uid=" + string(claimUID), "karpenter-nodepool=default", "karpenter-nodeclass=default", "team=ops",
			},
			StartupTaints:    []*k8s.CoreV1Taint{{Key: "karpenter.sh/unregistered", Effect: k8s.CoreV1TaintEffectNoExecute}},
			RootVolumeType:   k8s.PoolVolumeTypeSbs5k,
			RootVolumeSize:   &size,
			PublicIPDisabled: true, SecurityGroupID: scw.StringPtr(group),
			UpgradePolicy:             &k8s.CreatePoolRequestUpgradePolicy{MaxUnavailable: scw.Uint32Ptr(1), MaxSurge: scw.Uint32Ptr(0)},
			MaxTerminationGracePeriod: &scw.Duration{Seconds: 900},
		}
		if len(w.cloud.requests) != 1 || !same(t, w.cloud.requests[0], &want) {
			t.Errorf("requests = %+v, want one: %+v", w.cloud.requests, want)
		}
	})
}

func TestARepeatedCreateAdoptsThePool(t *testing.T) {
	for name, lose := range map[string]func(*world){
		"the answer was lost": func(w *world) { w.cloud.createErr, w.cloud.lostReply = context.DeadlineExceeded, true },
		"it was cut off":      func(w *world) { w.cloud.bootTime = 2 * time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				lose(w)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				nc := claim()
				var again *cloudprovider.CreateError
				if _, err := w.Create(ctx, nc); !errors.As(err, &again) {
					t.Fatalf("Create = %v, want a CreateError", err)
				}
				w.launch(t, nc)
				if len(w.cloud.requests) != 1 {
					t.Fatalf("%d pools were asked for, want 1", len(w.cloud.requests))
				}
			})
		})
	}
}

func TestCreateEndsTheClaimWhenNoServerCanCome(t *testing.T) {
	for name, tc := range map[string]struct {
		set    func(*world)
		reason string
	}{
		"no stock at once":  {func(w *world) { w.cloud.createErr = &scw.OutOfStockError{Resource: "DEV1-M"} }, ""},
		"no stock later":    {func(w *world) { w.cloud.failure = "out of stock" }, "ServerNotCreated"},
		"no server in time": {func(w *world) { w.cloud.bootTime = time.Hour }, "NoServerInTime"},
		"quota": {func(w *world) {
			w.cloud.createErr = &scw.QuotasExceededError{Details: []scw.QuotasExceededErrorDetail{{Resource: "InstanceDev1M"}}}
		}, "QuotaReached"},
		"the type is not usable": {func(w *world) {
			w.cloud.createErr = &scw.InvalidArgumentsError{Details: []scw.InvalidArgumentsErrorDetail{{ArgumentName: "node_type"}}}
		}, "PoolRefused"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				tc.set(w)
				start := time.Now()
				if _, err := w.Create(t.Context(), claim()); !cloudprovider.IsInsufficientCapacityError(err) {
					t.Fatalf("Create = %v, want InsufficientCapacityError", err)
				}
				if took := time.Since(start); took > 5*time.Minute {
					t.Errorf("Create took %s, longer than core waits", took)
				}
				if tc.reason != "" && !slices.Contains(w.recorder.reasons, tc.reason) {
					t.Errorf("events = %q, want %s", w.recorder.reasons, tc.reason)
				}
				w.cloud.createErr, w.cloud.failure, w.cloud.bootTime = nil, "", time.Second
				next := claim()
				next.UID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
				w.launch(t, next)
				if got := w.cloud.requests[len(w.cloud.requests)-1].NodeType; got != "DEV1-L" {
					t.Errorf("the next try used %s, want the next cheapest type DEV1-L", got)
				}
			})
		})
	}
}

func TestCreateStartsNothingWhenItMust(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*world, *v1alpha1.KapsuleNodeClass, *karpv1.NodeClaim)
		ended  func(error) bool
	}{
		"class not ready": {func(_ *world, c *v1alpha1.KapsuleNodeClass, _ *karpv1.NodeClaim) {
			c.StatusConditions().SetFalse("Ready", "No", "no")
		}, cloudprovider.IsNodeClassNotReadyError},
		"class of another kind": {func(_ *world, _ *v1alpha1.KapsuleNodeClass, nc *karpv1.NodeClaim) {
			nc.Spec.NodeClassRef.Kind = "ScalewayNodeClass"
		}, cloudprovider.IsNodeClassNotReadyError},
		"too little time left": {func(_ *world, _ *v1alpha1.KapsuleNodeClass, nc *karpv1.NodeClaim) {
			nc.CreationTimestamp = metav1.NewTime(time.Now().Add(-4 * time.Minute))
		}, cloudprovider.IsInsufficientCapacityError},
		"nothing is large enough": {func(_ *world, _ *v1alpha1.KapsuleNodeClass, nc *karpv1.NodeClaim) {
			nc.Spec.Resources.Requests[corev1.ResourceMemory] = resource.MustParse("64Gi")
		}, cloudprovider.IsInsufficientCapacityError},
		"too many unfinished pools": {func(w *world, _ *v1alpha1.KapsuleNodeClass, _ *karpv1.NodeClaim) {
			now := time.Now()
			for i := range 20 {
				uid := types.UID(string(rune('a'+i%6)) + "0000000-0000-4000-8000-0000000000" + string(rune('0'+i/10)) + string(rune('0'+i%10)))
				w.cloud.pools = append(w.cloud.pools, &k8s.Pool{ID: string(uid), ClusterID: clusterID, Name: kapsule.PoolName(uid), Tags: []string{"karpenter-cluster-uid=" + string(identity.ClusterUID), "karpenter-nodeclaim-uid=" + string(uid)}, Status: k8s.PoolStatusScaling, CreatedAt: &now})
			}
		}, cloudprovider.IsInsufficientCapacityError},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				class, nc := readyClass(), claim()
				w := newWorld(t)
				tc.change(w, class, nc)
				if err := w.kube.Create(t.Context(), class); err != nil {
					t.Fatal(err)
				}
				if err := w.kube.Status().Update(t.Context(), class); err != nil {
					t.Fatal(err)
				}
				if _, err := w.Create(t.Context(), nc); !tc.ended(err) {
					t.Errorf("Create = %v", err)
				}
				if len(w.cloud.requests) != 0 {
					t.Errorf("asked for %d pools", len(w.cloud.requests))
				}
			})
		})
	}
}

func TestTheNumberOfPoolsDoesNotStopCreation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.cloud.createErr = &scw.ResponseError{StatusCode: 400}
		now := time.Now()
		for i := range 200 {
			w.cloud.pools = append(w.cloud.pools, &k8s.Pool{ID: fmt.Sprintf("pool-%d", i), ClusterID: clusterID, Name: fmt.Sprintf("own-%d", i), Status: k8s.PoolStatusReady, CreatedAt: &now})
		}
		_, err := w.Create(t.Context(), claim())
		if len(w.cloud.requests) != 1 {
			t.Fatalf("asked for %d pools, want 1; Create = %v", len(w.cloud.requests), err)
		}
	})
}

func TestThreeBadLaunchesPauseCreationAndItComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.cloud.createErr = &scw.ResponseError{StatusCode: 400}
		create := func(n rune) error {
			nc := claim()
			nc.UID = types.UID("0000000" + string(n) + "-0000-4000-8000-000000000000")
			_, err := w.Create(t.Context(), nc)
			return err
		}
		for _, n := range "1234" {
			if err := create(n); !cloudprovider.IsInsufficientCapacityError(err) {
				t.Fatalf("Create = %v", err)
			}
		}
		if len(w.cloud.requests) != 3 {
			t.Fatalf("%d requests, want 3 and then a pause", len(w.cloud.requests))
		}
		listed, err := w.GetInstanceTypes(t.Context(), pool())
		if err != nil || len(listed) == 0 || len(listed[0].Offerings.Available()) != 0 {
			t.Errorf("while paused, types = %d, %v; want them listed as not available", len(listed), err)
		}
		time.Sleep(time.Minute)
		w.cloud.createErr = nil
		if err := create('5'); err != nil {
			t.Fatalf("Create after the pause = %v", err)
		}
	})
}

func pool() *karpv1.NodePool {
	np := &karpv1.NodePool{}
	np.Spec.Template.Spec.NodeClassRef = claim().Spec.NodeClassRef
	return np
}

func TestDeleteAnswersNotFoundOnlyWhenTheServerIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		if err := w.Delete(t.Context(), nc); err != nil {
			t.Fatalf("Delete = %v, want nil while the server exists", err)
		}
		w.cloud.finishDeletes()
		if err := w.Delete(t.Context(), nc); err != nil {
			t.Fatalf("Delete = %v, want nil: the pool is gone but the server is not", err)
		}
		w.cloud.serverErr = &scw.ResponseError{StatusCode: 500}
		if err := w.Delete(t.Context(), nc); err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
			t.Fatalf("Delete = %v, want an error when Scaleway does not answer", err)
		}
		w.cloud.serverErr, w.cloud.servers = nil, nil
		if err := w.Delete(t.Context(), nc); !cloudprovider.IsNodeClaimNotFoundError(err) {
			t.Fatalf("Delete = %v, want not found", err)
		}
		if !slices.Equal(w.cloud.deleted, []string{"pool-1"}) {
			t.Fatalf("deleted %q, want pool-1 once", w.cloud.deleted)
		}
	})
}

func TestDeleteLetsCoreRemoveTheNodeFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := metav1.Now()
		w := newWorld(t, readyClass(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Finalizers: []string{"karpenter.sh/termination"}, DeletionTimestamp: &now}})
		nc := claim()
		w.launch(t, nc)
		nc.Status.NodeName = "worker"
		if err := w.Delete(t.Context(), nc); !cloudprovider.IsNodeClaimNotFoundError(err) || len(w.cloud.deleted) != 1 {
			t.Fatalf("Delete = %v after %d deletes; Kapsule waits for the Node object, so core must be let go", err, len(w.cloud.deleted))
		}
	})
}

func TestDeleteWaitsForAPoolThatIsBeingSetUpButNotForever(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		w.cloud.pools[1].Status = k8s.PoolStatusScaling
		if err := w.Delete(t.Context(), nc); err != nil || len(w.cloud.deleted) != 0 {
			t.Fatalf("Delete = %v, deleted %q", err, w.cloud.deleted)
		}
		time.Sleep(20 * time.Minute)
		if err := w.Delete(t.Context(), nc); err != nil || len(w.cloud.deleted) != 1 {
			t.Fatalf("after 20 minutes Delete = %v, deleted %q", err, w.cloud.deleted)
		}
	})
}

func TestListAndGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		nc := claim()
		w.launch(t, nc)
		got, err := w.List(t.Context())
		if err != nil || len(got) != 1 || got[0].Status.ProviderID != nc.Status.ProviderID || got[0].Name != nc.Name || !got[0].DeletionTimestamp.IsZero() {
			t.Fatalf("List = %+v, %v; want this one server and not the system node", got, err)
		}
		w.cloud.pools[1].Status = k8s.PoolStatusDeleting
		if got, err := w.List(t.Context()); err != nil || len(got) != 1 || got[0].DeletionTimestamp.IsZero() {
			t.Errorf("a pool that is being deleted: %+v, %v", got, err)
		}
		w.cloud.listErr = &scw.ResponseError{StatusCode: 500}
		if got, err := w.List(t.Context()); err == nil || got != nil {
			t.Errorf("List = %v, %v; want an error", got, err)
		}
		if _, err := w.Get(t.Context(), nc.Status.ProviderID); err != nil {
			t.Errorf("Get = %v", err)
		}
		w.cloud.serverErr = &scw.ResponseError{StatusCode: 500}
		if _, err := w.Get(t.Context(), nc.Status.ProviderID); err == nil || cloudprovider.IsNodeClaimNotFoundError(err) {
			t.Errorf("Get = %v; an error must never read as not found, core would skip the drain", err)
		}
		w.cloud.serverErr, w.cloud.servers = nil, nil
		if _, err := w.Get(t.Context(), nc.Status.ProviderID); !cloudprovider.IsNodeClaimNotFoundError(err) {
			t.Errorf("Get = %v, want not found", err)
		}
	})
}

func TestALostAnswerAndALateListStillMakeOnePool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, readyClass())
		w.cloud.createErr, w.cloud.lostReply, w.cloud.lateList = context.DeadlineExceeded, true, 8*time.Second
		nc := claim()
		if _, err := w.Create(t.Context(), nc); err == nil {
			t.Fatal("Create succeeded without an answer")
		}
		time.Sleep(time.Second)
		w.launch(t, nc)
		if len(w.cloud.requests) != 1 {
			t.Fatalf("%d pools were asked for, want 1", len(w.cloud.requests))
		}
	})
}

func TestOnlyANewNodeEndsTheCountOfBadLaunches(t *testing.T) {
	for name, tc := range map[string]struct {
		late     bool
		requests int
	}{"an old node does not": {false, 4}, "a new node does": {true, 5}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, readyClass())
				nc := claim()
				w.launch(t, nc)
				registered := func() {
					nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
					nc.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
					w.add(t, nc)
					time.Sleep(time.Second)
				}
				if !tc.late {
					registered()
				}
				w.cloud.createErr = &scw.ResponseError{StatusCode: 400}
				for i, uid := range []types.UID{"00000001-0000-4000-8000-000000000000", "00000002-0000-4000-8000-000000000000", "00000003-0000-4000-8000-000000000000", "00000004-0000-4000-8000-000000000000"} {
					if i == 2 {
						time.Sleep(time.Second)
						if tc.late {
							registered()
						}
						w.clean(t, 1)
					}
					other := claim()
					other.UID = uid
					if _, err := w.Create(t.Context(), other); !cloudprovider.IsInsufficientCapacityError(err) {
						t.Fatalf("Create = %v", err)
					}
				}
				if len(w.cloud.requests) != tc.requests {
					t.Fatalf("%d requests, want %d", len(w.cloud.requests), tc.requests)
				}
			})
		})
	}
}

func TestANodeGetsAPublicIPOnlyWhenTheClassAsksForIt(t *testing.T) {
	for _, public := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			class := readyClass()
			class.Spec.PublicIP = public
			w := newWorld(t, class)
			w.launch(t, claim())
			if got := w.cloud.requests[0]; got.PublicIPDisabled == public || got.SecurityGroupID == nil || *got.SecurityGroupID != group {
				t.Errorf("publicIP %v: public IP disabled = %v, group %v", public, got.PublicIPDisabled, got.SecurityGroupID)
			}
		})
	}
}
