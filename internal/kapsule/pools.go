package kapsule

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
)

const poolPrefix = "karpenter-"

var (
	ErrNotOurs = errors.New("the pool is not one this controller may touch")
	errNoPools = errors.New("the answer holds no pool, but a cluster always has one")
	ourName    = regexp.MustCompile(`^` + poolPrefix + `[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

type view struct {
	start time.Time
	pools []*k8s.Pool
	nodes map[string][]*k8s.Node
}

type Pools struct {
	api       kapsuleapi.API
	clock     clock.PassiveClock
	id        ownership.Identity
	clusterID string
	mu        sync.Mutex
	last      *view
	owned     sync.Mutex
	orders    map[string]order
}

type order struct {
	uid types.UID
	at  time.Time
}

func NewPools(api kapsuleapi.API, clk clock.PassiveClock, id ownership.Identity, clusterID string) *Pools {
	return &Pools{api: api, clock: clk, id: id, clusterID: clusterID, orders: map[string]order{}}
}

func (p *Pools) read(ctx context.Context, startedAfter time.Time) (*view, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last != nil && p.last.start.After(startedAfter) {
		return p.last, nil
	}
	v := &view{start: p.clock.Now(), nodes: map[string][]*k8s.Node{}}
	pools, err := p.api.ListPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the pools: %w", err)
	}
	if len(pools) == 0 {
		return nil, fmt.Errorf("read the pools: %w", errNoPools)
	}
	nodes, err := p.api.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the nodes: %w", err)
	}
	v.pools = pools
	for _, node := range nodes {
		v.nodes[node.PoolID] = append(v.nodes[node.PoolID], node)
	}
	p.last = v
	p.forget(v)
	return v, nil
}

func (p *Pools) fresh(ctx context.Context) (*view, error) {
	return p.read(ctx, p.clock.Now())
}

func PoolName(uid types.UID) string {
	return poolPrefix + string(uid)
}

func (p *Pools) made(id string, uid types.UID) {
	p.owned.Lock()
	defer p.owned.Unlock()
	p.orders[id] = order{uid: uid, at: p.clock.Now()}
}

func (p *Pools) forget(v *view) {
	p.owned.Lock()
	defer p.owned.Unlock()
	for id, made := range p.orders {
		listed := slices.ContainsFunc(v.pools, func(pool *k8s.Pool) bool { return pool.ID == id })
		if !listed && p.clock.Since(made.at) > rememberAttempt {
			delete(p.orders, id)
		}
	}
}

func (p *Pools) owner(pool *k8s.Pool) (types.UID, bool) {
	uid, ok := ownership.Owned(p.id, pool.Tags)
	if !ok {
		p.owned.Lock()
		uid = p.orders[pool.ID].uid
		p.owned.Unlock()
		ok = uid != ""
	}
	if !ok || pool.ClusterID != p.clusterID || pool.Name != PoolName(uid) {
		return "", false
	}
	return uid, true
}

func ours(pool *k8s.Pool) bool {
	return ourName.MatchString(pool.Name)
}

func (p *Pools) find(v *view, uid types.UID, providerID string) (*k8s.Pool, error) {
	var found *k8s.Pool
	for _, pool := range v.pools {
		if pool.Name != PoolName(uid) {
			continue
		}
		if owner, ok := p.owner(pool); !ok || owner != uid {
			return nil, fmt.Errorf("%w: pool %s has the name of this NodeClaim but not its tags", ErrNotOurs, pool.ID)
		}
		if found == nil || v.before(pool, found, providerID) {
			found = pool
		}
	}
	return found, nil
}

func (v *view) before(a, b *k8s.Pool, providerID string) bool {
	if hasA, hasB := v.holds(a, providerID), v.holds(b, providerID); hasA != hasB {
		return hasA
	}
	if made, other := created(a), created(b); !made.Equal(other) {
		return made.Before(other)
	}
	return a.ID < b.ID
}

func (v *view) holds(pool *k8s.Pool, providerID string) bool {
	for _, node := range v.nodes[pool.ID] {
		if providerID != "" && node.ProviderID == providerID {
			return true
		}
	}
	return false
}

func (v *view) node(pool *k8s.Pool) *k8s.Node {
	var found *k8s.Node
	for _, node := range v.nodes[pool.ID] {
		if node.Status == k8s.NodeStatusDeleting || node.Status == k8s.NodeStatusDeleted {
			continue
		}
		if found == nil || (found.ProviderID == "" && node.ProviderID != "") {
			found = node
		}
	}
	return found
}

func (v *view) member(pool *k8s.Pool, providerID string) *k8s.Node {
	for _, node := range v.nodes[pool.ID] {
		if providerID != "" && node.ProviderID == providerID && node.Status != k8s.NodeStatusDeleting && node.Status != k8s.NodeStatusDeleted {
			return node
		}
	}
	return v.node(pool)
}

func (p *Pools) removable(ctx context.Context, id string, uid types.UID, v *view) (*k8s.Pool, error) {
	pool, err := p.api.GetPool(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read the pool before its removal: %w", err)
	}
	owner, ok := p.owner(pool)
	switch {
	case !ok || pool.ID != id:
		return nil, fmt.Errorf("%w: pool %s does not carry this cluster's tags and name", ErrNotOurs, id)
	case owner != uid:
		return nil, fmt.Errorf("%w: pool %s belongs to another NodeClaim", ErrNotOurs, id)
	case pool.Size > 1:
		return nil, fmt.Errorf("%w: pool %s was made larger by hand", ErrNotOurs, id)
	}
	for _, other := range v.pools {
		if !ours(other) && !going(other) {
			return pool, nil
		}
	}
	return nil, fmt.Errorf("%w: pool %s is the last one, and Kapsule stops a cluster without pools", ErrNotOurs, id)
}

func going(pool *k8s.Pool) bool {
	return pool.Status == k8s.PoolStatusDeleting || pool.Status == k8s.PoolStatusDeleted
}

func settling(pool *k8s.Pool) bool {
	return pool.Status != k8s.PoolStatusReady && pool.Status != k8s.PoolStatusWarning && pool.Status != k8s.PoolStatusLocked && !going(pool)
}

func created(pool *k8s.Pool) time.Time {
	if pool.CreatedAt == nil {
		return time.Time{}
	}
	return *pool.CreatedAt
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func diskOf(pool *k8s.Pool) int32 {
	if pool.RootVolumeSize == nil {
		return 0
	}
	return int32(min(uint64(*pool.RootVolumeSize/scw.GB), math.MaxInt32))
}
