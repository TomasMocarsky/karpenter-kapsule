package kapsule

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/utils/resources"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/providerid"
)

const (
	callTimeout     = 15 * time.Second
	launchBudget    = 4*time.Minute + 30*time.Second
	leastTime       = 90 * time.Second
	pollInterval    = 5 * time.Second
	secondLook      = 10 * time.Second
	maxUnfinished   = 20
	limitPause      = time.Minute
	noStockTTL      = 3 * time.Minute
	noServerTTL     = 15 * time.Minute
	quotaTTL        = 30 * time.Minute
	refusedTypeTTL  = 24 * time.Hour
	defaultGrace    = 15 * time.Minute
	shortestGrace   = time.Minute
	longestGrace    = time.Hour
	rememberAttempt = time.Hour
)

var classTagsRefused = []string{"kapsule=", "pool=", "pool-name=", "runtime=", "managed=", "node=", "AUTHORIZED_KEY="}

func (p *Provider) Create(ctx context.Context, nc *karpv1.NodeClaim) (*karpv1.NodeClaim, error) {
	pool, v, err := p.adopt(ctx, nc)
	switch {
	case errors.Is(err, ErrNotOurs):
		p.failed(nc, err)
		return nil, retry("PoolNotOurs", err)
	case err != nil:
		return nil, retry("PoolsUnknown", err)
	}
	if pool == nil {
		if pool, err = p.start(ctx, nc, v); err != nil {
			return nil, err
		}
		defer p.release(nc.UID)
	}
	out, err := p.await(ctx, nc, pool)
	if err != nil && ctx.Err() == nil {
		p.failed(nc, err)
	}
	return out, err
}

func (p *Provider) failed(nc *karpv1.NodeClaim, err error) {
	if p.brakes.fail(nc, "new pools give no node: "+err.Error(), longestJoinPause) {
		p.warn(nc, "LaunchFailed", err.Error())
	}
}

func (p *Provider) adopt(ctx context.Context, nc *karpv1.NodeClaim) (*k8s.Pool, *view, error) {
	p.mu.Lock()
	last, seen := p.tried[nc.UID]
	p.tried[nc.UID] = attempt{at: p.Clock.Now(), unsure: last.unsure}
	for uid, old := range p.tried {
		if p.Clock.Since(old.at) > rememberAttempt {
			delete(p.tried, uid)
		}
	}
	p.mu.Unlock()
	again := last.unsure || (!seen && p.Clock.Since(nc.CreationTimestamp.Time) > pollInterval)
	for {
		v, err := p.Pools.fresh(ctx)
		if err != nil {
			return nil, nil, err
		}
		pool, err := p.Pools.find(v, nc.UID, "")
		if err != nil || pool != nil || !again {
			return pool, v, err
		}
		again = false
		if err := p.sleep(ctx, secondLook); err != nil {
			return nil, nil, err
		}
	}
}

func (p *Provider) start(ctx context.Context, nc *karpv1.NodeClaim, v *view) (*k8s.Pool, error) {
	class, err := p.class(ctx, nc.Spec.NodeClassRef)
	if err != nil {
		return nil, cloudprovider.NewNodeClassNotReadyError(err)
	}
	if ready := class.StatusConditions().Root(); !ready.IsTrue() || ready.ObservedGeneration != class.Generation {
		return nil, cloudprovider.NewNodeClassNotReadyError(fmt.Errorf("KapsuleNodeClass %s is not ready: %s", class.Name, ready.Message))
	}
	if left := launchBudget - p.Clock.Since(nc.CreationTimestamp.Time); left < leastTime {
		return nil, capacity("only %s are left to start a server", left.Round(time.Second))
	}
	if because, paused := p.brakes.on(class.Name); paused {
		return nil, capacity("creation is paused: %s", because)
	}
	it, offering, err := p.choose(nc, class)
	if err != nil {
		return nil, err
	}
	req, err := p.request(nc, class, it.Name, offering.Zone())
	if err != nil {
		return nil, retry("BadRequest", err)
	}
	if limit := p.reserve(nc, v); limit != nil {
		return nil, limit
	}
	pool, err := p.API.CreatePool(ctx, req)
	if err != nil {
		p.release(nc.UID)
		return nil, p.refused(nc, req, err)
	}
	p.Pools.made(pool.ID, nc.UID)
	log.FromContext(ctx).Info("created a pool", "pool", pool.ID, "type", req.NodeType, "zone", req.Zone)
	return pool, nil
}

func (p *Provider) choose(nc *karpv1.NodeClaim, class *v1alpha1.KapsuleNodeClass) (*cloudprovider.InstanceType, *cloudprovider.Offering, error) {
	listed, err := p.types(class)
	if err != nil {
		return nil, nil, retry("NoCatalog", err)
	}
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nc.Spec.Requirements...)
	var best *cloudprovider.InstanceType
	var at *cloudprovider.Offering
	doubt := false
	for _, it := range listed {
		if reqs.Compatible(it.Requirements, scheduling.AllowUndefinedWellKnownLabels) != nil || !resources.Fits(nc.Spec.Resources.Requests, it.Allocatable()) {
			continue
		}
		for _, o := range it.Offerings.Available().Compatible(reqs) {
			doubtful := p.brakes.doubtful(offeringOf(class.Name, it.Name, o.Zone()))
			if at == nil || doubt && !doubtful || doubt == doubtful && o.Price < at.Price {
				best, at, doubt = it, o, doubtful
			}
		}
	}
	if at == nil {
		return nil, nil, capacity("no server type of this NodeClaim is in stock and large enough")
	}
	return best, at, nil
}

func (p *Provider) request(nc *karpv1.NodeClaim, class *v1alpha1.KapsuleNodeClass, name, zone string) (*k8s.CreatePoolRequest, error) {
	var allowed []v1alpha1.Tag
	for _, t := range class.Spec.Tags {
		if !startsWithAny(string(t), classTagsRefused) {
			allowed = append(allowed, t)
		}
	}
	tags, err := ownership.Tags(p.Identity, nc, allowed)
	if err != nil {
		return nil, fmt.Errorf("build the tags: %w", err)
	}
	var group string
	for _, z := range class.Spec.Zones {
		if z.Name == zone {
			group = string(z.SecurityGroupID)
		}
	}
	if group == "" {
		return nil, fmt.Errorf("%w: zone %s", errNoGroup, zone)
	}
	grace := defaultGrace
	if nc.Spec.TerminationGracePeriod != nil {
		grace = min(max(nc.Spec.TerminationGracePeriod.Duration, shortestGrace), longestGrace)
	}
	size := scw.Size(max(class.Spec.RootVolume.SizeGB, 0)) * scw.GB
	return &k8s.CreatePoolRequest{
		Name:                      PoolName(nc.UID),
		Zone:                      scw.Zone(zone),
		NodeType:                  name,
		Size:                      1,
		ContainerRuntime:          k8s.RuntimeContainerd,
		Tags:                      tags,
		StartupTaints:             []*k8s.CoreV1Taint{{Key: karpv1.UnregisteredTaintKey, Effect: k8s.CoreV1TaintEffectNoExecute}},
		RootVolumeType:            k8s.PoolVolumeType(class.Spec.RootVolume.Type),
		RootVolumeSize:            &size,
		PublicIPDisabled:          !class.Spec.PublicIP,
		SecurityGroupID:           &group,
		UpgradePolicy:             &k8s.CreatePoolRequestUpgradePolicy{MaxUnavailable: scw.Uint32Ptr(1), MaxSurge: scw.Uint32Ptr(0)},
		MaxTerminationGracePeriod: scw.NewDurationFromTimeDuration(grace),
	}, nil
}

var errNoGroup = errors.New("the NodeClass names no security group")

func (p *Provider) reserve(nc *karpv1.NodeClaim, v *view) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	unfinished := 0
	listed := map[types.UID]bool{}
	for _, pool := range v.pools {
		uid, ok := p.Pools.owner(pool)
		if !ok {
			continue
		}
		listed[uid] = true
		if node := v.node(pool); !going(pool) && (node == nil || node.ProviderID == "") {
			unfinished++
		}
	}
	for uid := range p.creating {
		if !listed[uid] {
			unfinished++
		}
	}
	if unfinished < maxUnfinished {
		p.creating[nc.UID] = true
		return nil
	}
	because := fmt.Sprintf("%d pools are still without a server", unfinished)
	p.brakes.hold(classOf(nc), limitPause, because)
	p.warn(nc, "ServersStarting", because)
	return capacity("%s", because)
}

func (p *Provider) release(uid types.UID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.creating, uid)
}

func (p *Provider) refused(nc *karpv1.NodeClaim, req *k8s.CreatePoolRequest, err error) error {
	var (
		stock    *scw.OutOfStockError
		quota    *scw.QuotasExceededError
		busy     *scw.TransientStateError
		early    *scw.PreconditionFailedError
		argument *scw.InvalidArgumentsError
		response *scw.ResponseError
	)
	answered := errors.As(err, &response)
	switch {
	case errors.As(err, &stock):
		p.Catalog.SetAside(req.NodeType, req.Zone, noStockTTL)
		return cloudprovider.NewInsufficientCapacityError(err)
	case errors.As(err, &quota):
		if !p.setAsideByQuota(quota, req.NodeType) {
			p.brakes.hold(classOf(nc), noServerTTL, "a Scaleway quota is used up")
		}
		p.warn(nc, "QuotaReached", err.Error())
		return cloudprovider.NewInsufficientCapacityError(err)
	case errors.As(err, &busy), errors.As(err, &early):
		return retry("ClusterBusy", err)
	case answered && response.StatusCode == http.StatusConflict:
		p.unsure(nc.UID)
		return retry("PoolExists", err)
	case errors.As(err, &argument), kapsuleapi.Refused(err), kapsuleapi.NotFound(err), answered && response.StatusCode == http.StatusBadRequest:
		if argument != nil && names(argument, "node_type") {
			p.Catalog.SetAsideEverywhere(req.NodeType, refusedTypeTTL)
		} else {
			p.brakes.fail(nc, "Scaleway refuses new pools: "+err.Error(), longestPause)
		}
		p.warn(nc, "PoolRefused", err.Error())
		return cloudprovider.NewInsufficientCapacityError(err)
	}
	p.unsure(nc.UID)
	if !answered || response.StatusCode != http.StatusTooManyRequests {
		p.brakes.fail(nc, "Scaleway does not answer clearly: "+err.Error(), longestPause)
	}
	return retry("NoClearAnswer", err)
}

func (p *Provider) setAsideByQuota(quota *scw.QuotasExceededError, name string) bool {
	plain := func(s string) string { return strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(s)) }
	for _, d := range quota.Details {
		if strings.Contains(plain(d.Resource), plain(name)) {
			p.Catalog.SetAsideEverywhere(name, quotaTTL)
			return true
		}
	}
	return false
}

func (p *Provider) unsure(uid types.UID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tried[uid] = attempt{at: p.Clock.Now(), unsure: true}
}

func (p *Provider) await(ctx context.Context, nc *karpv1.NodeClaim, pool *k8s.Pool) (*karpv1.NodeClaim, error) {
	seen := false
	for {
		v, err := p.Pools.read(ctx, p.Clock.Now().Add(-pollInterval))
		if err != nil {
			log.FromContext(ctx).Error(err, "look for the server of a new pool", "pool", pool.ID)
		} else if current, findErr := p.Pools.find(v, nc.UID, ""); findErr != nil {
			return nil, retry("PoolNotOurs", findErr)
		} else if current != nil {
			pool, seen = current, true
			node := v.node(pool)
			if done, result, err := p.settled(nc, pool, node); done {
				return result, err
			}
		} else if seen {
			if _, err := p.API.GetPool(ctx, pool.ID); kapsuleapi.NotFound(err) {
				return nil, capacity("pool %s was removed before its server was ready", pool.ID)
			}
		}
		if p.Clock.Since(nc.CreationTimestamp.Time) >= launchBudget {
			p.Catalog.SetAside(catalog.Normalize(pool.NodeType), pool.Zone, noServerTTL)
			p.brakes.fail(nc, "new pools get no server in time", longestPause)
			p.warn(nc, "NoServerInTime", fmt.Sprintf("pool %s got no server in %s", pool.ID, launchBudget))
			return nil, capacity("pool %s got no server in time", pool.ID)
		}
		if err := p.sleep(ctx, pollInterval); err != nil {
			return nil, retry("WaitingForServer", err)
		}
	}
}

func (p *Provider) settled(nc *karpv1.NodeClaim, pool *k8s.Pool, node *k8s.Node) (done bool, result *karpv1.NodeClaim, err error) {
	if going(pool) {
		return true, nil, capacity("pool %s is being deleted", pool.ID)
	}
	if node == nil {
		return false, nil, nil
	}
	if node.Status == k8s.NodeStatusCreationError {
		why := strings.TrimSpace(text(node.ErrorMessage) + " " + text(pool.ErrorMessage))
		p.Catalog.SetAside(catalog.Normalize(pool.NodeType), pool.Zone, noStockTTL)
		p.brakes.fail(nc, "servers cannot be created: "+why, longestPause)
		p.warn(nc, "ServerNotCreated", fmt.Sprintf("Scaleway could not create the server of pool %s: %s", pool.ID, why))
		return true, nil, capacity("Scaleway could not create the server: %s", why)
	}
	if node.ProviderID == "" {
		return false, nil, nil
	}
	if zone, _, parseErr := providerid.Parse(node.ProviderID); parseErr != nil || zone != string(pool.Zone) {
		return true, nil, retry("UnknownServerID", fmt.Errorf("%w: %q in zone %s", providerid.ErrInvalid, node.ProviderID, pool.Zone))
	}
	result, err = p.launched(nc, pool, node)
	return true, result, err
}

func (p *Provider) launched(nc *karpv1.NodeClaim, pool *k8s.Pool, node *k8s.Node) (*karpv1.NodeClaim, error) {
	labels := labelsOf(pool)
	out := &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: nc.Name, UID: nc.UID, CreationTimestamp: nc.CreationTimestamp, Labels: labels},
		Status:     karpv1.NodeClaimStatus{ProviderID: node.ProviderID},
	}
	it, err := p.Catalog.KapsuleType(pool.NodeType, pool.Zone, diskOf(pool))
	if err != nil {
		return nil, retry("NoCatalog", err)
	}
	for key, req := range it.Requirements {
		if req.Operator() == corev1.NodeSelectorOpIn && req.Len() == 1 && labels[key] == "" {
			labels[key] = req.Values()[0]
		}
	}
	out.Status.Capacity, out.Status.Allocatable = it.Capacity, it.Allocatable()
	return out, nil
}

func (p *Provider) sleep(ctx context.Context, d time.Duration) error {
	timer := p.Clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait: %w", ctx.Err())
	case <-timer.C():
		return nil
	}
}

func names(err *scw.InvalidArgumentsError, argument string) bool {
	for _, d := range err.Details {
		if d.ArgumentName == argument {
			return true
		}
	}
	return false
}

func startsWithAny(s string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func capacity(format string, args ...any) error {
	return cloudprovider.NewInsufficientCapacityError(fmt.Errorf(format, args...))
}

func retry(reason string, err error) error {
	return cloudprovider.NewCreateError(err, reason, err.Error())
}
