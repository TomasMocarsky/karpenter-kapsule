package kapsule

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/awslabs/operatorpkg/status"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/providerid"
)

const (
	providerName = "scaleway"
	repairAfter  = 30 * time.Minute
	repairDrain  = 10 * time.Minute
)

type Instances interface {
	GetServer(ctx context.Context, req *instance.GetServerRequest) (*instance.GetServerResponse, error)
	GetSecurityGroup(ctx context.Context, req *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error)
}

type Config struct {
	Kube      client.Reader
	API       kapsuleapi.API
	Instances Instances
	Catalog   *catalog.Catalog
	Recorder  events.Recorder
	Clock     clock.Clock
	Identity  ownership.Identity
	ClusterID string
	ProjectID string
}

type Provider struct {
	Config
	Pools    *Pools
	brakes   *brakes
	mu       sync.Mutex
	tried    map[types.UID]attempt
	creating map[types.UID]bool
	servers  map[types.UID]map[string]bool
	since    map[string]wait
}

type wait struct{ from, last time.Time }

type attempt struct {
	at     time.Time
	unsure bool
}

var _ cloudprovider.CloudProvider = (*Provider)(nil)

func NewProvider(cfg Config) *Provider {
	return &Provider{
		Config:   cfg,
		Pools:    NewPools(cfg.API, cfg.Clock, cfg.Identity, cfg.ClusterID),
		brakes:   newBrakes(cfg.Clock),
		tried:    map[types.UID]attempt{},
		creating: map[types.UID]bool{},
		servers:  map[types.UID]map[string]bool{},
		since:    map[string]wait{},
	}
}

func (p *Provider) Name() string { return providerName }

func (p *Provider) GetSupportedNodeClasses() []status.Object {
	return []status.Object{&v1alpha1.KapsuleNodeClass{}}
}

func (p *Provider) IsDrifted(context.Context, *karpv1.NodeClaim) (cloudprovider.DriftReason, error) {
	return "", nil
}

func (p *Provider) RepairPolicies() []cloudprovider.RepairPolicy {
	broken := cloudprovider.RepairPolicy{
		ConditionType:          corev1.NodeReady,
		ConditionStatus:        corev1.ConditionUnknown,
		TolerationDuration:     repairAfter,
		TerminationGracePeriod: new(repairDrain),
		Action:                 cloudprovider.ReplaceNode,
	}
	notReady := broken
	notReady.ConditionStatus, notReady.ReasonRegex = corev1.ConditionFalse, ".*"
	return []cloudprovider.RepairPolicy{broken, notReady}
}

func (p *Provider) Reboot(context.Context, *karpv1.NodeClaim, string) error {
	return cloudprovider.NewNodeRebootNotImplementedError()
}

func (p *Provider) GetInstanceTypes(ctx context.Context, nodePool *karpv1.NodePool) ([]*cloudprovider.InstanceType, error) {
	class, err := p.class(ctx, nodePool.Spec.Template.Spec.NodeClassRef)
	if err != nil {
		return nil, err
	}
	listed, err := p.types(class)
	if err != nil {
		return nil, fmt.Errorf("list the server types: %w", err)
	}
	if because, paused := p.brakes.on(class.Name); paused {
		p.Recorder.Publish(events.Event{InvolvedObject: class, Type: corev1.EventTypeWarning, Reason: "CreationPaused",
			Message: "Karpenter orders no servers for a while: " + because, DedupeValues: []string{class.Name, because}, DedupeTimeout: longestPause})
	}
	return listed, nil
}

func (p *Provider) types(class *v1alpha1.KapsuleNodeClass) ([]*cloudprovider.InstanceType, error) {
	listed, err := p.Catalog.KapsuleTypes(class)
	if err != nil {
		return nil, err
	}
	_, all := p.brakes.on(class.Name)
	for _, it := range listed {
		for _, offering := range it.Offerings {
			if _, paused := p.brakes.on(offeringOf(class.Name, it.Name, offering.Zone())); all || paused {
				offering.Available = false
			}
		}
	}
	return listed, nil
}

func (p *Provider) Get(ctx context.Context, id string) (*karpv1.NodeClaim, error) {
	zone, _, err := providerid.Parse(id)
	if err != nil {
		return nil, fmt.Errorf("read a server: %w", err)
	}
	server, err := p.server(ctx, id)
	if err != nil {
		return nil, err
	}
	if server == nil {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("server %s is gone", id))
	}
	return &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
			corev1.LabelTopologyZone:       zone,
			corev1.LabelInstanceTypeStable: catalog.Normalize(server.CommercialType),
			karpv1.CapacityTypeLabelKey:    karpv1.CapacityTypeOnDemand,
		}},
		Status: karpv1.NodeClaimStatus{ProviderID: id},
	}, nil
}

func (p *Provider) List(ctx context.Context) ([]*karpv1.NodeClaim, error) {
	v, err := p.Pools.fresh(ctx)
	if err != nil {
		return nil, err
	}
	out := []*karpv1.NodeClaim{}
	for _, pool := range v.pools {
		uid, ok := p.Pools.owner(pool)
		if !ok {
			continue
		}
		for _, node := range v.nodes[pool.ID] {
			if node.ProviderID == "" {
				continue
			}
			nc := &karpv1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{UID: uid, Name: tag(pool, ownership.KeyNodeClaim), CreationTimestamp: metav1.NewTime(created(pool)), Labels: labelsOf(pool)},
				Status:     karpv1.NodeClaimStatus{ProviderID: node.ProviderID},
			}
			if going(pool) || node.Status == k8s.NodeStatusDeleting || node.Status == k8s.NodeStatusDeleted {
				now := metav1.NewTime(p.Clock.Now())
				nc.DeletionTimestamp = &now
			}
			out = append(out, nc)
		}
	}
	return out, nil
}

func (p *Provider) server(ctx context.Context, id string) (*instance.Server, error) {
	zone, serverID, err := providerid.Parse(id)
	if err != nil {
		return nil, fmt.Errorf("read a server: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := p.Instances.GetServer(ctx, &instance.GetServerRequest{Zone: scw.Zone(zone), ServerID: serverID})
	if kapsuleapi.NotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read server %s: %w", id, err)
	}
	if resp == nil || resp.Server == nil {
		return nil, fmt.Errorf("read server %s: %w", id, errNoServer)
	}
	return resp.Server, nil
}

var (
	errNoServer = errors.New("the answer holds no server")
	errNoClass  = errors.New("the NodeClass reference does not name a KapsuleNodeClass")
)

func (p *Provider) class(ctx context.Context, ref *karpv1.NodeClassReference) (*v1alpha1.KapsuleNodeClass, error) {
	if ref == nil || ref.Group != v1alpha1.SchemeGroupVersion.Group || ref.Kind != "KapsuleNodeClass" {
		return nil, errNoClass
	}
	class := &v1alpha1.KapsuleNodeClass{}
	if err := p.Kube.Get(ctx, client.ObjectKey{Name: ref.Name}, class); err != nil {
		return nil, fmt.Errorf("read KapsuleNodeClass %s: %w", ref.Name, err)
	}
	return class, nil
}

func tag(pool *k8s.Pool, key string) string {
	for _, t := range pool.Tags {
		if value, ok := strings.CutPrefix(t, key+"="); ok {
			return value
		}
	}
	return ""
}

func labelsOf(pool *k8s.Pool) map[string]string {
	labels := map[string]string{
		corev1.LabelTopologyZone:       string(pool.Zone),
		corev1.LabelInstanceTypeStable: catalog.Normalize(pool.NodeType),
		karpv1.CapacityTypeLabelKey:    karpv1.CapacityTypeOnDemand,
	}
	if region, err := pool.Zone.Region(); err == nil {
		labels[corev1.LabelTopologyRegion] = string(region)
	}
	if name := tag(pool, ownership.KeyNodePool); name != "" {
		labels[karpv1.NodePoolLabelKey] = name
	}
	return labels
}

func (p *Provider) warn(nc *karpv1.NodeClaim, reason, message string) {
	p.Recorder.Publish(events.Event{InvolvedObject: nc, Type: corev1.EventTypeWarning, Reason: reason, Message: message, DedupeValues: []string{string(nc.UID), reason}})
}

func (p *Provider) lasting(key string) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.Clock.Now()
	for other, w := range p.since {
		if now.Sub(w.last) > rememberAttempt {
			delete(p.since, other)
		}
	}
	w, ok := p.since[key]
	if !ok {
		w.from = now
	}
	w.last = now
	p.since[key] = w
	return now.Sub(w.from)
}
