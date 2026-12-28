package kapsule_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	"github.com/scaleway/scaleway-sdk-go/api/vpcgw/v2"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
	scwfake "github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi/fake"
)

const (
	waw       = scw.ZonePlWaw1
	clusterID = "c1c1c1c1-0000-4000-8000-000000000001"
	project   = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"
	group     = "11111111-1111-4111-8111-111111111111"
	network   = "22222222-2222-4222-8222-222222222222"
	claimUID  = types.UID("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	systemID  = "system-pool"
)

var identity = ownership.Identity{ClusterName: "sandbox", ClusterUID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc"}

type cloud struct {
	cluster   *k8s.Cluster
	pools     []*k8s.Pool
	nodes     []*k8s.Node
	servers   map[string]bool
	gateways  []*vpcgw.GatewayNetwork
	group     *instance.SecurityGroup
	requests  []*k8s.CreatePoolRequest
	deleted   []string
	lists     int
	bootTime  time.Duration
	failure   string
	createErr error
	lostReply bool
	listErr   error
	lateList  time.Duration
	serverErr error
	next      int
}

func (c *cloud) GetCluster(context.Context) (*k8s.Cluster, error) { return c.cluster, c.listErr }

func (c *cloud) ListPools(context.Context) ([]*k8s.Pool, error) {
	c.lists++
	out := make([]*k8s.Pool, 0, len(c.pools))
	for _, pool := range c.pools {
		if time.Since(*pool.CreatedAt) < c.lateList {
			continue
		}
		copied := *pool
		out = append(out, &copied)
	}
	return out, c.listErr
}

func (c *cloud) ListNodes(context.Context) ([]*k8s.Node, error) {
	for _, node := range c.nodes {
		if node.ProviderID != "" || node.Status != k8s.NodeStatusCreating || time.Since(*node.CreatedAt) < c.bootTime {
			continue
		}
		if c.failure != "" {
			node.Status, node.ErrorMessage = k8s.NodeStatusCreationError, &c.failure
			continue
		}
		c.next++
		server := fmt.Sprintf("%08d-0000-4000-8000-000000000000", c.next)
		c.servers[server] = true
		node.ProviderID = "scaleway://instance/" + string(waw) + "/" + server
	}
	return slices.Clone(c.nodes), c.listErr
}

func (c *cloud) GetPool(_ context.Context, id string) (*k8s.Pool, error) {
	for _, pool := range c.pools {
		if pool.ID == id {
			copied := *pool
			return &copied, nil
		}
	}
	return nil, &scw.ResourceNotFoundError{Resource: "pool", ResourceID: id}
}

func (c *cloud) CreatePool(_ context.Context, req *k8s.CreatePoolRequest) (*k8s.Pool, error) {
	c.requests = append(c.requests, req)
	if c.createErr != nil && !c.lostReply {
		return nil, c.createErr
	}
	now := time.Now()
	pool := &k8s.Pool{ID: fmt.Sprintf("pool-%d", len(c.requests)), ClusterID: clusterID, Name: req.Name, Tags: req.Tags, Zone: req.Zone, NodeType: req.NodeType, Size: req.Size, RootVolumeSize: req.RootVolumeSize, Status: k8s.PoolStatusScaling, CreatedAt: &now}
	c.pools = append(c.pools, pool)
	empty := ""
	c.nodes = append(c.nodes, &k8s.Node{ID: "node-" + pool.ID, PoolID: pool.ID, Name: "node-" + pool.ID, Status: k8s.NodeStatusCreating, CreatedAt: &now, ErrorMessage: &empty})
	if c.lostReply {
		return nil, c.createErr
	}
	return pool, nil
}

func (c *cloud) DeletePool(_ context.Context, id string) error {
	c.deleted = append(c.deleted, id)
	for _, pool := range c.pools {
		if pool.ID == id {
			pool.Status = k8s.PoolStatusDeleting
		}
	}
	return nil
}

func (c *cloud) finishDeletes() {
	c.pools = slices.DeleteFunc(c.pools, func(p *k8s.Pool) bool { return p.Status == k8s.PoolStatusDeleting })
	c.nodes = slices.DeleteFunc(c.nodes, func(n *k8s.Node) bool {
		return !slices.ContainsFunc(c.pools, func(p *k8s.Pool) bool { return p.ID == n.PoolID })
	})
}

func (c *cloud) ListGatewayNetworks(context.Context, string) ([]*vpcgw.GatewayNetwork, error) {
	return c.gateways, nil
}

func (c *cloud) GetServer(_ context.Context, req *instance.GetServerRequest) (*instance.GetServerResponse, error) {
	if c.serverErr != nil {
		return nil, c.serverErr
	}
	if !c.servers[req.ServerID] {
		return nil, &scw.ResourceNotFoundError{Resource: "instance_server", ResourceID: req.ServerID}
	}
	return &instance.GetServerResponse{Server: &instance.Server{ID: req.ServerID, CommercialType: "DEV1-M"}}, nil
}

func (c *cloud) GetSecurityGroup(context.Context, *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error) {
	return &instance.GetSecurityGroupResponse{SecurityGroup: c.group}, nil
}

func (c *cloud) settle() {
	for _, pool := range c.pools {
		if pool.Status == k8s.PoolStatusScaling {
			pool.Status = k8s.PoolStatusReady
		}
	}
	for _, node := range c.nodes {
		if node.ProviderID != "" && node.Status == k8s.NodeStatusCreating {
			node.Status = k8s.NodeStatusReady
		}
	}
}

type recorder struct{ reasons []string }

func (r *recorder) Publish(evts ...events.Event) {
	for i := range evts {
		r.reasons = append(r.reasons, evts[i].Reason)
	}
}

type world struct {
	*kapsule.Provider
	cloud    *cloud
	kube     client.Client
	cleaner  *kapsule.Cleaner
	recorder *recorder
}

func newWorld(t *testing.T, objects ...client.Object) *world {
	t.Helper()
	size, day := scw.Size(50)*scw.GB, time.Now().Add(-24*time.Hour)
	c := &cloud{
		servers:  map[string]bool{"99999999-0000-4000-8000-000000000000": true},
		bootTime: 40 * time.Second,
		cluster:  &k8s.Cluster{ID: clusterID, Type: "kapsule", ProjectID: project, Status: k8s.ClusterStatusReady, Region: scw.RegionPlWaw, PrivateNetworkID: scw.StringPtr(network)},
		pools:    []*k8s.Pool{{ID: systemID, ClusterID: clusterID, Name: "system", Zone: waw, NodeType: "DEV1-M", Size: 1, Status: k8s.PoolStatusReady, RootVolumeSize: &size, CreatedAt: &day}},
		nodes:    []*k8s.Node{{ID: "system-node", PoolID: systemID, Name: "system-node", Status: k8s.NodeStatusReady, ProviderID: "scaleway://instance/pl-waw-1/99999999-0000-4000-8000-000000000000", CreatedAt: &day}},
		gateways: []*vpcgw.GatewayNetwork{{Status: vpcgw.GatewayNetworkStatusReady, MasqueradeEnabled: true, PushDefaultRoute: true}},
		group:    &instance.SecurityGroup{ID: group, Project: project, InboundDefaultPolicy: instance.SecurityGroupPolicyDrop, Stateful: true},
	}
	instances := scwfake.New(time.Now)
	serverTypes, stock := map[string]*instance.ServerType{}, map[string]*instance.GetServerTypesAvailabilityResponseAvailability{}
	var products []*productcatalog.PublicCatalogProduct
	for name, price := range map[string]int32{"DEV1-M": 20_000_000, "DEV1-L": 42_000_000, "PRO2-S": 220_000_000} {
		memory := map[string]uint64{"DEV1-M": 4 << 30, "DEV1-L": 8 << 30, "PRO2-S": 32 << 30}[name]
		serverTypes[name] = &instance.ServerType{Ncpus: 4, RAM: memory, Arch: instance.ArchX86_64, Sku: name}
		stock[name] = &instance.GetServerTypesAvailabilityResponseAvailability{Availability: instance.ServerTypesAvailabilityAvailable}
		zone := waw
		products = append(products, &productcatalog.PublicCatalogProduct{
			Sku: name, Locality: &productcatalog.PublicCatalogProductLocality{Zone: &zone},
			Properties:    &productcatalog.PublicCatalogProductProperties{Instance: &productcatalog.PublicCatalogProductPropertiesInstance{}},
			Price:         &productcatalog.PublicCatalogProductPrice{RetailPrice: &scw.Money{CurrencyCode: "EUR", Nanos: price}},
			UnitOfMeasure: &productcatalog.PublicCatalogProductUnitOfMeasure{Unit: productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitHour, Size: 1},
			Status:        productcatalog.PublicCatalogProductStatusGeneralAvailability,
		})
	}
	instances.SetServerTypes(waw, serverTypes)
	instances.SetAvailability(waw, stock)
	instances.SetProducts(products)
	clk := clock.RealClock{}
	cat := catalog.New(instances, clk, catalog.NewUnavailable(clk))
	if err := cat.Refresh(t.Context(), waw); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithStatusSubresource(&v1alpha1.KapsuleNodeClass{}, &karpv1.NodeClaim{}).WithObjects(objects...).Build()
	rec := &recorder{}
	p := kapsule.NewProvider(kapsule.Config{Kube: kube, API: c, Instances: c, Catalog: cat, Recorder: rec, Clock: clk, Identity: identity, ClusterID: clusterID, ProjectID: project})
	return &world{Provider: p, cloud: c, kube: kube, cleaner: kapsule.NewCleaner(p, kube, kube), recorder: rec}
}

func readyClass() *v1alpha1.KapsuleNodeClass {
	class := &v1alpha1.KapsuleNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1alpha1.KapsuleNodeClassSpec{
			Zones:      []v1alpha1.KapsuleZone{{Name: string(waw), SecurityGroupID: group}},
			RootVolume: v1alpha1.KapsuleRootVolume{Type: "sbs_5k", SizeGB: 50},
			Tags:       v1alpha1.KapsuleTags{"team=ops", "pool=stolen"},
		},
	}
	class.StatusConditions().SetTrue("Ready")
	return class
}

func claim() *karpv1.NodeClaim {
	return &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "default-x", UID: claimUID, CreationTimestamp: metav1.Now(), Labels: map[string]string{karpv1.NodePoolLabelKey: "default"}},
		Spec: karpv1.NodeClaimSpec{
			NodeClassRef: &karpv1.NodeClassReference{Group: "autoscaling.pepecloud.io", Kind: "KapsuleNodeClass", Name: "default"},
			Resources:    karpv1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi")}},
		},
	}
}
