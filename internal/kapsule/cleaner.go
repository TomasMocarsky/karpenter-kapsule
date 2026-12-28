package kapsule

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
)

const (
	cleanInterval  = time.Minute
	deletesPerPass = 5
	passesNeeded   = 2
	carefulPasses  = 10
	youngPool      = time.Hour
	poolLabel      = "k8s.scaleway.com/pool"
)

type Cleaner struct {
	provider *Provider
	reader   client.Reader
	kube     client.Client
	passes   map[string]int
	missing  map[types.UID]int
}

func NewCleaner(provider *Provider, reader client.Reader, kube client.Client) *Cleaner {
	return &Cleaner{provider: provider, reader: reader, kube: kube, passes: map[string]int{}, missing: map[types.UID]int{}}
}

func (c *Cleaner) Register(_ context.Context, m manager.Manager) error {
	err := builder.ControllerManagedBy(m).Named("kapsule.cleaner").WatchesRawSource(singleton.Source()).Complete(singleton.AsReconciler(c))
	if err != nil {
		return fmt.Errorf("register the pool cleaner: %w", err)
	}
	return nil
}

type cluster struct {
	claims  map[types.UID]*karpv1.NodeClaim
	nodes   map[string]*corev1.Node
	pools   map[string][]*corev1.Node
	missing map[types.UID]int
}

func (c *Cleaner) Reconcile(ctx context.Context) (reconciler.Result, error) {
	p := c.provider
	v, err := p.Pools.fresh(ctx)
	if err != nil {
		return reconciler.Result{}, err
	}
	now, err := c.read(ctx)
	if err != nil {
		return reconciler.Result{}, err
	}
	var errs []error
	unclaimed := map[string]int{}
	deletes := 0
	for _, pool := range v.pools {
		uid, ok := p.Pools.owner(pool)
		if !ok {
			if ours(pool) {
				log.FromContext(ctx).Info("a pool has a Karpenter name but not this cluster's tags; it is left alone", "pool", pool.ID)
			}
			continue
		}
		if claim := now.claims[uid]; claim != nil {
			keep, err := p.Pools.find(v, uid, claim.Status.ProviderID)
			if err != nil || keep.ID == pool.ID {
				errs = append(errs, err, c.tend(ctx, claim, pool, v.member(pool, claim.Status.ProviderID), now))
				continue
			}
		}
		needed, ok := c.mayDelete(ctx, pool, v, now)
		if !ok {
			continue
		}
		unclaimed[pool.ID] = c.passes[pool.ID] + 1
		if unclaimed[pool.ID] < needed || deletes >= deletesPerPass {
			continue
		}
		sent, err := c.delete(ctx, pool, uid, v)
		if sent {
			deletes++
		}
		errs = append(errs, err)
	}
	c.passes, c.missing = unclaimed, now.missing
	return reconciler.Result{RequeueAfter: cleanInterval}, errors.Join(errs...)
}

func (c *Cleaner) read(ctx context.Context) (*cluster, error) {
	claims := &karpv1.NodeClaimList{}
	if err := c.reader.List(ctx, claims); err != nil {
		return nil, fmt.Errorf("read the NodeClaims: %w", err)
	}
	nodes := &corev1.NodeList{}
	if err := c.reader.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("read the nodes: %w", err)
	}
	out := &cluster{claims: map[types.UID]*karpv1.NodeClaim{}, nodes: map[string]*corev1.Node{}, pools: map[string][]*corev1.Node{}, missing: map[types.UID]int{}}
	for i := range claims.Items {
		out.claims[claims.Items[i].UID] = &claims.Items[i]
	}
	for i := range nodes.Items {
		out.nodes[nodes.Items[i].Name] = &nodes.Items[i]
		if id := nodes.Items[i].Labels[poolLabel]; id != "" {
			out.pools[id] = append(out.pools[id], &nodes.Items[i])
		}
		if id := nodes.Items[i].Spec.ProviderID; id != "" {
			out.nodes[id] = &nodes.Items[i]
		}
	}
	return out, nil
}

func (n *cluster) node(node *k8s.Node) *corev1.Node {
	if found := n.nodes[node.ProviderID]; found != nil && node.ProviderID != "" {
		return found
	}
	return n.nodes[node.Name]
}

func (c *Cleaner) mayDelete(ctx context.Context, pool *k8s.Pool, v *view, now *cluster) (passes int, ok bool) {
	logger := log.FromContext(ctx).WithValues("pool", pool.ID, "status", pool.Status)
	server := false
	nodes := slices.Clone(now.pools[pool.ID])
	for _, member := range v.nodes[pool.ID] {
		server = server || member.ProviderID != "" && member.Status != k8s.NodeStatusCreationError
		if node := now.node(member); node != nil {
			nodes = append(nodes, node)
		}
	}
	for _, node := range nodes {
		if node.Labels[karpv1.NodeRegisteredLabelKey] != "" || !unregistered(node) {
			logger.Info("a pool without a NodeClaim holds a node that may run pods; it is kept", "node", node.Name)
			c.provider.Recorder.Publish(events.Event{InvolvedObject: node, Type: corev1.EventTypeWarning, Reason: "NoNodeClaim",
				Message: fmt.Sprintf("the NodeClaim of this node is gone, so Karpenter does not manage it; drain and delete the node, then Karpenter deletes pool %s", pool.ID), DedupeValues: []string{pool.ID}})
			return 0, false
		}
	}
	switch {
	case going(pool):
		return 0, false
	case pool.Status == k8s.PoolStatusLocked:
		logger.Info("Scaleway has locked a pool without a NodeClaim")
		return 0, false
	case settling(pool):
		return passesNeeded, c.provider.lasting(pool.ID+string(pool.Status)) >= longestSetup
	case server && c.provider.Clock.Since(created(pool)) >= youngPool:
		return carefulPasses, true
	}
	return passesNeeded, true
}

func (c *Cleaner) delete(ctx context.Context, pool *k8s.Pool, uid types.UID, v *view) (sent bool, err error) {
	checked, err := c.provider.Pools.removable(ctx, pool.ID, uid, v)
	switch {
	case kapsuleapi.NotFound(err):
		return false, nil
	case errors.Is(err, ErrNotOurs):
		log.FromContext(ctx).Info("a pool without a NodeClaim is kept", "pool", pool.ID, "reason", err.Error())
		return false, nil
	case err != nil:
		return false, err
	case going(checked), checked.Status == k8s.PoolStatusLocked:
		return false, nil
	}
	var servers []string
	for _, node := range v.nodes[pool.ID] {
		servers = append(servers, node.ProviderID)
	}
	if err := c.provider.API.DeletePool(ctx, pool.ID); err != nil && !kapsuleapi.NotFound(err) {
		return true, fmt.Errorf("delete the unclaimed pool %s: %w", pool.ID, err)
	}
	log.FromContext(ctx).Info("deleted a pool that has no NodeClaim", "pool", pool.ID, "servers", servers)
	return true, nil
}

func (c *Cleaner) tend(ctx context.Context, claim *karpv1.NodeClaim, pool *k8s.Pool, member *k8s.Node, now *cluster) error {
	if !claim.DeletionTimestamp.IsZero() {
		return nil
	}
	p := c.provider
	if going(pool) && claim.StatusConditions().Get(karpv1.ConditionTypeLaunched).IsTrue() {
		p.warn(claim, "PoolDeleted", fmt.Sprintf("pool %s was deleted by hand; Karpenter ends the NodeClaim and moves its pods", pool.ID))
		if err := client.IgnoreNotFound(c.kube.Delete(ctx, claim)); err != nil {
			return fmt.Errorf("delete NodeClaim %s: %w", claim.Name, err)
		}
		return nil
	}
	if _, tagged := ownership.Owned(p.Identity, pool.Tags); !tagged {
		p.warn(claim, "PoolChanged", fmt.Sprintf("the karpenter tags of pool %s were removed by hand; put them back, or delete the pool by hand when its node is gone", pool.ID))
	}
	if member == nil {
		return nil
	}
	if pool.Size > 1 || pool.Autoscaling {
		p.warn(claim, "PoolChanged", fmt.Sprintf("pool %s was changed by hand; set its size back to 1 and turn autoscaling off, or you pay for servers that Karpenter does not use", pool.ID))
	}
	conditions := claim.StatusConditions()
	if !conditions.Get(karpv1.ConditionTypeRegistered).IsTrue() {
		if member.Status != k8s.NodeStatusCreationError || !conditions.Get(karpv1.ConditionTypeLaunched).IsTrue() {
			return nil
		}
		p.Catalog.SetAside(catalog.Normalize(pool.NodeType), pool.Zone, noStockTTL)
		p.brakes.fail(claim, "servers cannot be created: "+text(member.ErrorMessage), longestPause)
		p.warn(claim, "ServerNotCreated", fmt.Sprintf("Scaleway could not create the server of pool %s: %s", pool.ID, text(member.ErrorMessage)))
		if err := client.IgnoreNotFound(c.kube.Delete(ctx, claim)); err != nil {
			return fmt.Errorf("delete NodeClaim %s: %w", claim.Name, err)
		}
		return nil
	}
	if usable := conditions.Get(karpv1.ConditionTypeInitialized); usable.IsTrue() {
		p.brakes.works(usable.LastTransitionTime.Time, classOf(claim), offeringOf(classOf(claim), catalog.Normalize(pool.NodeType), string(pool.Zone)))
	}
	node := now.node(member)
	if node == nil {
		return c.nodeless(ctx, claim, now)
	}
	if node.Labels[karpv1.NodeRegisteredLabelKey] == "" {
		return nil
	}
	p.Catalog.Learn(pool.NodeType, diskOf(pool), node.Status)
	if !unregistered(node) {
		return nil
	}
	stored := node.DeepCopy()
	node.Spec.Taints = nil
	for _, taint := range stored.Spec.Taints {
		if taint.Key != karpv1.UnregisteredTaintKey {
			node.Spec.Taints = append(node.Spec.Taints, taint)
		}
	}
	patch := client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})
	if err := client.IgnoreNotFound(c.kube.Patch(ctx, node, patch)); err != nil {
		return fmt.Errorf("remove the start taint from node %s: %w", node.Name, err)
	}
	return nil
}

func (c *Cleaner) nodeless(ctx context.Context, claim *karpv1.NodeClaim, now *cluster) error {
	now.missing[claim.UID] = c.missing[claim.UID] + 1
	if now.missing[claim.UID] < carefulPasses {
		return nil
	}
	c.provider.warn(claim, "NodeMissing", "the Node object was deleted by hand and did not come back; Karpenter removes the server")
	if err := client.IgnoreNotFound(c.kube.Delete(ctx, claim)); err != nil {
		return fmt.Errorf("delete NodeClaim %s: %w", claim.Name, err)
	}
	return nil
}

func unregistered(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == karpv1.UnregisteredTaintKey {
			return true
		}
	}
	return false
}
