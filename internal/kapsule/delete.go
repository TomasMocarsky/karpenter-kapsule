package kapsule

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
)

const (
	longestSetup = 20 * time.Minute
	joinTime     = 15 * time.Minute
)

func (p *Provider) Delete(ctx context.Context, nc *karpv1.NodeClaim) error {
	v, err := p.Pools.fresh(ctx)
	if err != nil {
		return err
	}
	pool, err := p.Pools.find(v, nc.UID, nc.Status.ProviderID)
	lost := p.neverJoined(nc, pool)
	if err == nil && pool != nil {
		pool, err = p.Pools.removable(ctx, pool.ID, nc.UID, v)
	}
	switch {
	case errors.Is(err, ErrNotOurs):
		p.warn(nc, "PoolKept", err.Error())
		return nil
	case kapsuleapi.NotFound(err) || (err == nil && pool == nil):
		return p.gone(ctx, nc)
	case err != nil:
		return err
	}
	p.remember(nc, v.nodes[pool.ID])
	switch {
	case going(pool):
		return p.leaving(ctx, nc)
	case pool.Status == k8s.PoolStatusLocked:
		p.warn(nc, "PoolLocked", fmt.Sprintf("Scaleway has locked pool %s, so it cannot be deleted", pool.ID))
		return nil
	case settling(pool) && p.lasting(pool.ID+string(pool.Status)) < longestSetup && (!lost || p.Clock.Since(created(pool)) < longestSetup):
		log.FromContext(ctx).Info("wait with the delete until the pool is settled", "pool", pool.ID, "status", pool.Status)
		return nil
	}
	p.note(ctx, nc)
	if err := p.API.DeletePool(ctx, pool.ID); err != nil && !kapsuleapi.NotFound(err) {
		return fmt.Errorf("delete pool %s: %w", pool.ID, err)
	}
	log.FromContext(ctx).Info("deleted a pool", "pool", pool.ID)
	return p.leaving(ctx, nc)
}

func (p *Provider) neverJoined(nc *karpv1.NodeClaim, pool *k8s.Pool) bool {
	end := p.Clock.Now()
	if !nc.DeletionTimestamp.IsZero() {
		end = nc.DeletionTimestamp.Time
	}
	if nc.StatusConditions().Get(karpv1.ConditionTypeRegistered).IsTrue() || end.Sub(nc.CreationTimestamp.Time) < joinTime {
		return false
	}
	var offerings []string
	if pool != nil {
		offerings = []string{offeringOf(classOf(nc), catalog.Normalize(pool.NodeType), string(pool.Zone))}
	}
	if p.brakes.fail(nc, "servers start but do not join the cluster", longestJoinPause, offerings...) {
		p.warn(nc, "ServerNotJoined", "the server started but did not join the cluster; check the security group, the way to the internet and the allowed addresses of the cluster")
	}
	return true
}

func (p *Provider) leaving(ctx context.Context, nc *karpv1.NodeClaim) error {
	if nc.Status.NodeName != "" {
		node := &corev1.Node{}
		err := p.Kube.Get(ctx, client.ObjectKey{Name: nc.Status.NodeName}, node)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("read node %s: %w", nc.Status.NodeName, err)
		}
		if err == nil && !node.DeletionTimestamp.IsZero() {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("the pool of node %s is being deleted", nc.Status.NodeName))
		}
	}
	return p.gone(ctx, nc)
}

func (p *Provider) gone(ctx context.Context, nc *karpv1.NodeClaim) error {
	for _, id := range p.known(nc) {
		server, err := p.server(ctx, id)
		if err != nil {
			return err
		}
		if server != nil {
			if p.lasting(id) >= longestSetup {
				p.warn(nc, "ServerLeft", fmt.Sprintf("server %s still exists although its pool was deleted", id))
			}
			return nil
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.servers, nc.UID)
	return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("the pool and the server of NodeClaim %s are gone", nc.Name))
}

func (p *Provider) remember(nc *karpv1.NodeClaim, nodes []*k8s.Node) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.servers[nc.UID] == nil {
		p.servers[nc.UID] = map[string]bool{}
	}
	for _, node := range nodes {
		if node.ProviderID != "" {
			p.servers[nc.UID][node.ProviderID] = true
		}
	}
}

func (p *Provider) known(nc *karpv1.NodeClaim) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := maps.Clone(p.servers[nc.UID])
	if ids == nil {
		ids = map[string]bool{}
	}
	if nc.Status.ProviderID != "" {
		ids[nc.Status.ProviderID] = true
	}
	return slices.Sorted(maps.Keys(ids))
}

func (p *Provider) note(ctx context.Context, nc *karpv1.NodeClaim) {
	for _, id := range p.known(nc) {
		server, err := p.server(ctx, id)
		if err != nil || server == nil {
			continue
		}
		var volumes, addresses []string
		for _, volume := range server.Volumes {
			volumes = append(volumes, volume.ID)
		}
		for _, ip := range server.PublicIPs {
			addresses = append(addresses, ip.ID)
		}
		log.FromContext(ctx).Info("the server that goes with the pool", "server", id, "volumes", volumes, "addresses", addresses)
	}
}
