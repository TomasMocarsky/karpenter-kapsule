package kapsule

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/awslabs/operatorpkg/status"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/api/vpcgw/v2"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
)

const (
	checkInterval  = time.Minute
	catalogTick    = 10 * time.Second
	stockAge       = 5 * time.Minute
	catalogAge     = 12 * time.Hour
	trustOldAnswer = 10 * time.Minute

	ReasonUnreachable   = "CloudUnreachable"
	ReasonKeyRefused    = "KeyRefused"
	ReasonCluster       = "ClusterNotUsable"
	ReasonFixedPool     = "NoFixedPool"
	ReasonNetwork       = "NoGateway"
	ReasonSecurityGroup = "SecurityGroupNotUsable"
	ReasonCatalog       = "NoCatalog"
)

type ClassController struct {
	provider *Provider
	kube     client.Client
	good     map[string]good
}

type good struct {
	at         time.Time
	generation int64
}

func NewClassController(provider *Provider, kube client.Client) *ClassController {
	return &ClassController{provider: provider, kube: kube, good: map[string]good{}}
}

func (c *ClassController) Register(_ context.Context, m manager.Manager) error {
	err := builder.ControllerManagedBy(m).
		Named("kapsulenodeclass.readiness").
		For(&v1alpha1.KapsuleNodeClass{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
	if err != nil {
		return fmt.Errorf("register the KapsuleNodeClass readiness controller: %w", err)
	}
	return nil
}

func (c *ClassController) Reconcile(ctx context.Context, class *v1alpha1.KapsuleNodeClass) (reconcile.Result, error) {
	reason, message := c.check(ctx, class)
	now := c.provider.Clock.Now()
	last := c.good[class.Name]
	switch {
	case reason == "":
		c.good[class.Name] = good{at: now, generation: class.Generation}
	case reason == ReasonUnreachable && last.generation == class.Generation && now.Sub(last.at) < trustOldAnswer:
		log.FromContext(ctx).Info("a check got no answer; the last good one still counts", "class", class.Name, "message", message)
		return reconcile.Result{RequeueAfter: checkInterval}, nil
	default:
		delete(c.good, class.Name)
	}
	stored := class.DeepCopy()
	conditions := class.StatusConditions(status.WithClock(c.provider.Clock))
	if reason == "" {
		conditions.SetTrue(status.ConditionReady)
	} else {
		if conditions.Get(status.ConditionReady).Reason != reason {
			c.provider.Recorder.Publish(events.Event{InvolvedObject: class, Type: corev1.EventTypeWarning, Reason: reason, Message: message, DedupeValues: []string{class.Name, reason}})
		}
		conditions.SetFalse(status.ConditionReady, reason, message)
	}
	if !equality.Semantic.DeepEqual(stored.Status, class.Status) {
		err := c.kube.Status().Patch(ctx, class, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{}))
		if client.IgnoreNotFound(err) != nil {
			return reconcile.Result{}, fmt.Errorf("write the Ready condition of KapsuleNodeClass %s: %w", class.Name, err)
		}
	}
	return reconcile.Result{RequeueAfter: checkInterval}, nil
}

func (c *ClassController) check(ctx context.Context, class *v1alpha1.KapsuleNodeClass) (reason, message string) {
	p := c.provider
	cluster, err := p.API.GetCluster(ctx)
	if err != nil {
		return blame(ReasonCluster, "the cluster", err)
	}
	if err = usable(cluster, p.ProjectID); err != nil {
		return ReasonCluster, err.Error()
	}
	v, err := p.Pools.fresh(ctx)
	if err != nil {
		return blame(ReasonCluster, "the pools", err)
	}
	if !fixedPool(v) {
		return ReasonFixedPool, "the cluster needs a ready pool that Karpenter did not create"
	}
	if !class.Spec.PublicIP {
		if reason, message := c.way(ctx, *cluster.PrivateNetworkID); reason != "" {
			return reason, message
		}
	}
	for _, zone := range class.Spec.Zones {
		if !strings.HasPrefix(zone.Name, string(cluster.Region)+"-") {
			return ReasonSecurityGroup, fmt.Sprintf("zone %s is not in the region %s of the cluster", zone.Name, cluster.Region)
		}
		if reason, message := c.group(ctx, zone); reason != "" {
			return reason, message
		}
	}
	if _, err := p.Catalog.KapsuleTypes(class); err != nil {
		return ReasonCatalog, "the server types are not loaded yet: " + err.Error()
	}
	return "", ""
}

func (c *ClassController) group(ctx context.Context, zone v1alpha1.KapsuleZone) (reason, message string) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	name := fmt.Sprintf("security group %s in %s", zone.SecurityGroupID, zone.Name)
	resp, err := c.provider.Instances.GetSecurityGroup(ctx, &instance.GetSecurityGroupRequest{Zone: scw.Zone(zone.Name), SecurityGroupID: string(zone.SecurityGroupID)})
	switch {
	case err != nil:
		return blame(ReasonSecurityGroup, name, err)
	case resp == nil || resp.SecurityGroup == nil:
		return ReasonUnreachable, "the answer holds no " + name
	case resp.SecurityGroup.Project != c.provider.ProjectID:
		return ReasonSecurityGroup, name + " is in another Project"
	case resp.SecurityGroup.InboundDefaultPolicy != instance.SecurityGroupPolicyDrop:
		return ReasonSecurityGroup, name + " must drop inbound traffic by default"
	case !resp.SecurityGroup.Stateful:
		return ReasonSecurityGroup, name + " must be stateful"
	}
	return "", ""
}

func blame(missing, what string, err error) (reason, message string) {
	switch {
	case kapsuleapi.NotFound(err):
		return missing, what + " was not found"
	case kapsuleapi.Refused(err):
		return ReasonKeyRefused, "Scaleway refused the key while reading " + what
	}
	return ReasonUnreachable, "Scaleway did not answer a read of " + what
}

func usable(cluster *k8s.Cluster, project string) error {
	switch {
	case !strings.HasPrefix(cluster.Type, "kapsule"):
		return fmt.Errorf("%w: its type is %q", errCluster, cluster.Type)
	case cluster.ProjectID != project:
		return fmt.Errorf("%w: it is in another Project", errCluster)
	case cluster.PrivateNetworkID == nil || *cluster.PrivateNetworkID == "":
		return fmt.Errorf("%w: it has no Private Network", errCluster)
	case cluster.Status != k8s.ClusterStatusReady && cluster.Status != k8s.ClusterStatusUpdating:
		return fmt.Errorf("%w: its status is %s", errCluster, cluster.Status)
	}
	return nil
}

func fixedPool(v *view) bool {
	for _, pool := range v.pools {
		if ours(pool) || going(pool) {
			continue
		}
		for _, node := range v.nodes[pool.ID] {
			if node.Status == k8s.NodeStatusReady {
				return true
			}
		}
	}
	return false
}

func routed(gateways []*vpcgw.GatewayNetwork) bool {
	for _, g := range gateways {
		if g.Status == vpcgw.GatewayNetworkStatusReady && g.MasqueradeEnabled && g.PushDefaultRoute {
			return true
		}
	}
	return false
}

type CatalogController struct {
	provider *Provider
	tried    map[scw.Zone]time.Time
}

func NewCatalogController(provider *Provider) *CatalogController {
	return &CatalogController{provider: provider, tried: map[scw.Zone]time.Time{}}
}

func (c *CatalogController) Register(_ context.Context, m manager.Manager) error {
	err := builder.ControllerManagedBy(m).Named("kapsule.catalog").WatchesRawSource(singleton.Source()).Complete(singleton.AsReconciler(c))
	if err != nil {
		return fmt.Errorf("register the catalog refresh: %w", err)
	}
	return nil
}

func (c *CatalogController) Reconcile(ctx context.Context) (reconciler.Result, error) {
	classes := &v1alpha1.KapsuleNodeClassList{}
	if err := c.provider.Kube.List(ctx, classes); err != nil {
		return reconciler.Result{}, fmt.Errorf("read the KapsuleNodeClasses: %w", err)
	}
	now := c.provider.Clock.Now()
	for i := range classes.Items {
		for _, z := range classes.Items[i].Spec.Zones {
			zone := scw.Zone(z.Name)
			at, loaded := c.provider.Catalog.LastRefresh(zone)
			if now.Sub(c.tried[zone]) < checkInterval {
				continue
			}
			var err error
			switch {
			case !loaded || now.Sub(at) >= catalogAge:
				err = c.provider.Catalog.Refresh(ctx, zone)
			case now.Sub(c.provider.Catalog.LastStock(zone)) >= stockAge:
				err = c.provider.Catalog.RefreshStock(ctx, zone)
			default:
				continue
			}
			c.tried[zone] = now
			if err != nil {
				log.FromContext(ctx).Error(err, "refresh the server types", "zone", zone)
			}
		}
	}
	return reconciler.Result{RequeueAfter: catalogTick}, nil
}

func (p *Provider) LoadCatalog(ctx context.Context, kube client.Reader) error {
	classes := &v1alpha1.KapsuleNodeClassList{}
	if err := kube.List(ctx, classes); err != nil {
		return fmt.Errorf("read the KapsuleNodeClasses: %w", err)
	}
	var failed []error
	tried := map[scw.Zone]bool{}
	for i := range classes.Items {
		for _, z := range classes.Items[i].Spec.Zones {
			if zone := scw.Zone(z.Name); !tried[zone] {
				tried[zone] = true
				failed = append(failed, p.Catalog.Refresh(ctx, zone))
			}
		}
	}
	return errors.Join(failed...)
}

func (c *ClassController) way(ctx context.Context, network string) (reason, message string) {
	gateways, err := c.provider.API.ListGatewayNetworks(ctx, network)
	if err != nil {
		return blame(ReasonNetwork, "the Public Gateway", err)
	}
	if !routed(gateways) {
		return ReasonNetwork, "nodes without a public IP need a ready Public Gateway with NAT and the default route on the Private Network of the cluster; create one or set publicIP"
	}
	return "", ""
}
