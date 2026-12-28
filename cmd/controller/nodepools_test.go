package main

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
)

const team = "example.org/team"

func teamClass(name string, disk int64) *v1alpha1.KapsuleNodeClass {
	class := &v1alpha1.KapsuleNodeClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.KapsuleNodeClassSpec{
		PublicIP: true,
		Zones:    []v1alpha1.KapsuleZone{{Name: string(kapsuleZone), SecurityGroupID: kapsuleGroup}},
		Tags:     []v1alpha1.Tag{v1alpha1.Tag("team=" + name)},
	}}
	class.Spec.RootVolume.SizeGB = v1alpha1.VolumeSizeGB(disk)
	return class
}

func teamPool(name string) *karpv1.NodePool {
	pool := nodePool()
	pool.Name = name
	pool.Spec.Template.Labels = map[string]string{team: name}
	pool.Spec.Template.Spec.NodeClassRef.Name = name
	pool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: team, Value: name, Effect: corev1.TaintEffectNoSchedule}}
	return pool
}

func teamPod(name, owner string) *corev1.Pod {
	p := pod(metav1.NamespaceDefault, name, "", "2")
	p.Spec.NodeSelector = map[string]string{team: owner}
	p.Spec.Tolerations = []corev1.Toleration{{Key: team, Operator: corev1.TolerationOpEqual, Value: owner, Effect: corev1.TaintEffectNoSchedule}}
	return p
}

func begin(ctx context.Context, t *testing.T, setup []client.Object, pods ...client.Object) (*scaleway, *controller) {
	t.Helper()
	return beginWith(ctx, t, nil, setup, pods...)
}

func beginWith(ctx context.Context, t *testing.T, chart []string, setup []client.Object, pods ...client.Object) (*scaleway, *controller) {
	t.Helper()
	args := installChart(ctx, t, chart...)
	cloud := newScaleway(t)
	system := kubeNode(cloud.pools[0], cloud.nodes[homeNodeID], "1")
	if err := join(ctx, system); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	setup = append(setup, pod(home, host, system.Name, "250m"))
	create(ctx, t, setup...)
	t.Cleanup(func() {
		clean, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		for _, o := range append(append(setup, system), pods...) {
			if err := client.IgnoreNotFound(env.Client.Delete(clean, o, client.GracePeriodSeconds(0))); err != nil {
				t.Errorf("remove %T: %v", o, err)
			}
		}
	})
	go cloud.run(ctx)
	return cloud, startOnKapsule(ctx, t, cloud, args)
}

func TestTheHeavierPoolIsUsedFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	light, heavy := nodePool(), nodePool()
	light.Name, heavy.Name = "a-light", "b-heavy"
	light.Spec.Template.Spec.NodeClassRef.Name, heavy.Spec.Template.Spec.NodeClassRef.Name = "shared", "shared"
	light.Spec.Weight, heavy.Spec.Weight = new(int32(1)), new(int32(10))
	first, second := pod(metav1.NamespaceDefault, "one", "", "2"), pod(metav1.NamespaceDefault, "two", "", "2")
	cloud, c := begin(ctx, t, []client.Object{teamClass("shared", 50), light, heavy}, first, second)
	defer func() { c.stop(t) }()
	claims := &karpv1.NodeClaimList{}
	for i, p := range []*corev1.Pod{first, second} {
		create(ctx, t, p)
		wait(ctx, t, &c, cloud, "pod "+p.Name+" on a node", func() bool {
			return env.Client.Get(ctx, client.ObjectKeyFromObject(p), p) == nil && p.Spec.NodeName != "" && env.Client.List(ctx, claims) == nil && len(claims.Items) == i+1
		})
		at := slices.IndexFunc(claims.Items, func(nc karpv1.NodeClaim) bool { return nc.Status.NodeName == p.Spec.NodeName })
		if want := []string{"b-heavy", "a-light"}[i]; at < 0 || claims.Items[at].Labels[karpv1.NodePoolLabelKey] != want {
			t.Errorf("pod %s runs on %s, want a node of %s", p.Name, p.Spec.NodeName, want)
		}
	}
	for _, p := range []*corev1.Pod{first, second} {
		if err := env.Client.Delete(ctx, p, client.GracePeriodSeconds(0)); err != nil {
			t.Fatalf("remove pod %s: %v", p.Name, err)
		}
	}
	wait(ctx, t, &c, cloud, "only the system pool", func() bool {
		return len(cloud.pools) == 1 && env.Client.List(ctx, claims) == nil && len(claims.Items) == 0
	})
}

func TestTwoTeamsGetTheirOwnNodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	disks := map[string]int64{"app1": 30, "app2": 50}
	first, second, extra := teamPod("one", "app1"), teamPod("two", "app2"), teamPod("extra", "app1")
	cloud, c := begin(ctx, t, []client.Object{teamClass("app1", disks["app1"]), teamClass("app2", disks["app2"]), teamPool("app1"), teamPool("app2")}, first, second, extra)
	defer func() { c.stop(t) }()

	create(ctx, t, first, second)
	claims := &karpv1.NodeClaimList{}
	wait(ctx, t, &c, cloud, "both pods on initialized nodes", func() bool {
		return env.Client.Get(ctx, client.ObjectKeyFromObject(first), first) == nil && first.Spec.NodeName != "" &&
			env.Client.Get(ctx, client.ObjectKeyFromObject(second), second) == nil && second.Spec.NodeName != "" &&
			env.Client.List(ctx, claims) == nil && len(claims.Items) == 2 &&
			!slices.ContainsFunc(claims.Items, func(nc karpv1.NodeClaim) bool {
				return !nc.StatusConditions().Get(karpv1.ConditionTypeInitialized).IsTrue()
			})
	})
	nodes := map[string]string{}
	cloud.mu.Lock()
	for _, nc := range claims.Items {
		owner := nc.Labels[karpv1.NodePoolLabelKey]
		nodes[owner] = nc.Status.NodeName
		at := slices.IndexFunc(cloud.pools, func(p *k8s.Pool) bool { return p.Name == "karpenter-"+string(nc.UID) })
		if at < 0 {
			t.Errorf("NodeClaim %s of %s has no pool", nc.Name, owner)
			continue
		}
		got := cloud.pools[at]
		if got.RootVolumeSize == nil || *got.RootVolumeSize != scw.Size(disks[owner])*scw.GB || !slices.Contains(got.Tags, "team="+owner) {
			t.Errorf("the pool of %s has disk %v and tags %q", owner, got.RootVolumeSize, got.Tags)
		}
	}
	cloud.mu.Unlock()
	if first.Spec.NodeName != nodes["app1"] || second.Spec.NodeName != nodes["app2"] || nodes["app1"] == nodes["app2"] {
		t.Errorf("the pods run on %s and %s, the nodes are %v", first.Spec.NodeName, second.Spec.NodeName, nodes)
	}

	create(ctx, t, extra)
	time.Sleep(15 * time.Second)
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(extra), extra); err != nil {
		t.Fatalf("get the pod over the limit: %v", err)
	}
	cloud.mu.Lock()
	if len(cloud.created) != 2 || extra.Spec.NodeName != "" {
		t.Errorf("%d pools were requested and the pod over the limit runs on %q, want 2 pools and a waiting pod", len(cloud.created), extra.Spec.NodeName)
	}
	cloud.mu.Unlock()

	remove := func(p *corev1.Pod) {
		t.Helper()
		if err := env.Client.Delete(ctx, p, client.GracePeriodSeconds(0)); err != nil {
			t.Fatalf("delete pod %s: %v", p.Name, err)
		}
	}
	remove(extra)
	remove(first)
	wait(ctx, t, &c, cloud, "only the node of app2 beside the system node", func() bool {
		return len(cloud.pools) == 2 && env.Client.List(ctx, claims) == nil && len(claims.Items) == 1 && claims.Items[0].Labels[karpv1.NodePoolLabelKey] == "app2"
	})
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(second), second); err != nil || second.Spec.NodeName != nodes["app2"] || !second.DeletionTimestamp.IsZero() {
		t.Errorf("the pod of app2 was touched: %v, node %q", err, second.Spec.NodeName)
	}
	remove(second)
	wait(ctx, t, &c, cloud, "only the system pool", func() bool {
		return len(cloud.pools) == 1 && cloud.pools[0].ID == systemPool && env.Client.List(ctx, claims) == nil && len(claims.Items) == 0
	})
	cloud.mu.Lock()
	defer cloud.mu.Unlock()
	if len(cloud.created) != 2 || len(cloud.unknown)+len(cloud.problems) > 0 {
		t.Errorf("created %d pools, unexpected calls %q, problems %v", len(cloud.created), cloud.unknown, cloud.problems)
	}
}
