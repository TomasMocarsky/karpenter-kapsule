package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kapsuleID    = "c1c1c1c1-0000-4000-8000-000000000001"
	kapsuleGroup = "11111111-1111-4111-8111-111111111111"
	kapsuleZone  = scw.ZonePlWaw1
	projectID    = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"
	systemPool   = "77777777-7777-4777-8777-777777777777"
	tick         = 200 * time.Millisecond
	serverAfter  = time.Second
	joinAfter    = 2 * time.Second
	goneAfter    = 2 * time.Second
)

type scaleway struct {
	*httptest.Server
	mu       sync.Mutex
	pools    []*k8s.Pool
	nodes    map[string]*k8s.Node
	leaving  map[string]time.Time
	created  []k8s.CreatePoolRequest
	deleted  []string
	unknown  []string
	problems []error
}

type redirect struct {
	next   http.RoundTripper
	target *url.URL
}

func (r *redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.scaleway.com" {
		req = req.Clone(req.Context())
		req.URL.Scheme, req.URL.Host = r.target.Scheme, r.target.Host
	}
	return r.next.RoundTrip(req)
}

func providerID(server string) string {
	return "scaleway://instance/" + string(kapsuleZone) + "/" + server
}

func newScaleway(t *testing.T) *scaleway {
	t.Helper()
	day := time.Now().Add(-24 * time.Hour)
	s := &scaleway{nodes: map[string]*k8s.Node{}, leaving: map[string]time.Time{}}
	s.pools = []*k8s.Pool{{ID: systemPool, ClusterID: kapsuleID, Name: "system", Zone: kapsuleZone, NodeType: "DEV1-M", Size: 1, Status: k8s.PoolStatusReady, CreatedAt: &day}}
	s.nodes[systemPool] = &k8s.Node{ID: "88888888-8888-4888-8888-888888888888", PoolID: systemPool, ClusterID: kapsuleID, Name: "scw-system", ProviderID: providerID("99999999-0000-4000-8000-000000000000"), Status: k8s.NodeStatusReady, CreatedAt: &day}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *scaleway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	const region = "/k8s/v1/regions/pl-waw"
	const zone = "/instance/v1/zones/pl-waw-1"
	path := req.URL.Path
	switch poolID, onePool := strings.CutPrefix(path, region+"/pools/"); {
	case onePool && req.Method == http.MethodGet:
		s.answer(w, s.pool(poolID))
	case onePool && req.Method == http.MethodDelete:
		s.deleted = append(s.deleted, poolID)
		pool := s.pool(poolID)
		if pool != nil {
			pool.Status = k8s.PoolStatusDeleting
			s.leaving[poolID] = time.Now()
		}
		s.answer(w, pool)
	case path == region+"/clusters/"+kapsuleID+"/pools" && req.Method == http.MethodPost:
		s.answer(w, s.create(req))
	case path == region+"/clusters/"+kapsuleID:
		s.answer(w, &k8s.Cluster{ID: kapsuleID, Type: "kapsule", Name: "sandbox", ProjectID: projectID, Status: k8s.ClusterStatusReady, Region: scw.RegionPlWaw, PrivateNetworkID: scw.StringPtr(kapsuleGroup)})
	case path == region+"/clusters/"+kapsuleID+"/pools":
		s.answer(w, &k8s.ListPoolsResponse{TotalCount: uint64(len(s.pools)), Pools: s.pools})
	case path == region+"/clusters/"+kapsuleID+"/nodes":
		resp := &k8s.ListNodesResponse{TotalCount: uint64(len(s.nodes))}
		for _, node := range s.nodes {
			resp.Nodes = append(resp.Nodes, node)
		}
		s.answer(w, resp)
	case path == zone+"/security_groups/"+kapsuleGroup:
		s.answer(w, &instance.GetSecurityGroupResponse{SecurityGroup: &instance.SecurityGroup{ID: kapsuleGroup, Project: projectID, InboundDefaultPolicy: instance.SecurityGroupPolicyDrop, Stateful: true}})
	case path == zone+"/products/servers":
		w.Header().Set("X-Total-Count", "1")
		s.answer(w, &instance.ListServersTypesResponse{Servers: map[string]*instance.ServerType{"DEV1-M": {Ncpus: 3, RAM: 4 << 30, Arch: instance.ArchX86_64, Sku: "/compute/dev1_m/run_pl-waw-1"}}})
	case path == zone+"/products/servers/availability":
		w.Header().Set("X-Total-Count", "1")
		s.answer(w, &instance.GetServerTypesAvailabilityResponse{Servers: map[string]*instance.GetServerTypesAvailabilityResponseAvailability{"DEV1-M": {Availability: instance.ServerTypesAvailabilityAvailable}}})
	case path == "/product-catalog/v2alpha1/public-catalog/products":
		s.answer(w, &productcatalog.ListPublicCatalogProductsResponse{TotalCount: 1, Products: []*productcatalog.PublicCatalogProduct{price()}})
	case path == "/metadata":
		s.answer(w, map[string]string{"platform": "scw", "partition": "scw", "domain": "scaleway.com"})
	default:
		if server, ok := strings.CutPrefix(path, zone+"/servers/"); ok {
			s.answer(w, s.server(server))
			return
		}
		s.unknown = append(s.unknown, req.Method+" "+path)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func price() *productcatalog.PublicCatalogProduct {
	zone := kapsuleZone
	return &productcatalog.PublicCatalogProduct{
		Sku: "/compute/dev1_m/run_pl-waw-1", Locality: &productcatalog.PublicCatalogProductLocality{Zone: &zone},
		Properties:    &productcatalog.PublicCatalogProductProperties{Instance: &productcatalog.PublicCatalogProductPropertiesInstance{}},
		Price:         &productcatalog.PublicCatalogProductPrice{RetailPrice: &scw.Money{CurrencyCode: "EUR", Nanos: 20_000_000}},
		UnitOfMeasure: &productcatalog.PublicCatalogProductUnitOfMeasure{Unit: productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitHour, Size: 1},
		Status:        productcatalog.PublicCatalogProductStatusGeneralAvailability,
	}
}

func (s *scaleway) pool(id string) *k8s.Pool {
	for _, pool := range s.pools {
		if pool.ID == id {
			return pool
		}
	}
	return nil
}

func (s *scaleway) server(id string) *instance.GetServerResponse {
	for _, node := range s.nodes {
		if node.ProviderID == providerID(id) {
			return &instance.GetServerResponse{Server: &instance.Server{ID: id, CommercialType: "DEV1-M", Zone: kapsuleZone}}
		}
	}
	return nil
}

func (s *scaleway) create(req *http.Request) *k8s.Pool {
	var body k8s.CreatePoolRequest
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		s.problems = append(s.problems, fmt.Errorf("decode the new pool: %w", err))
	}
	s.created = append(s.created, body)
	now := time.Now()
	id := fmt.Sprintf("%08d-1111-4111-8111-111111111111", len(s.created))
	pool := &k8s.Pool{
		ID: id, ClusterID: kapsuleID, Name: body.Name, Tags: body.Tags, Zone: body.Zone, NodeType: strings.ToLower(strings.ReplaceAll(body.NodeType, "-", "_")), Size: body.Size,
		RootVolumeSize: body.RootVolumeSize, StartupTaints: body.StartupTaints, Status: k8s.PoolStatusScaling, CreatedAt: &now,
	}
	s.pools = append(s.pools, pool)
	s.nodes[id] = &k8s.Node{ID: id, PoolID: id, ClusterID: kapsuleID, Name: "scw-" + id, Status: k8s.NodeStatusCreating, CreatedAt: &now}
	return pool
}

func (s *scaleway) answer(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	data, err := json.Marshal(body)
	if err != nil {
		s.problems = append(s.problems, fmt.Errorf("encode an answer: %w", err))
	}
	if string(data) == "null" {
		w.WriteHeader(http.StatusNotFound)
		data = []byte(`{"type":"not_found","message":"resource is not found","resource":"resource","resource_id":"x"}`)
	}
	if _, err := w.Write(data); err != nil {
		s.problems = append(s.problems, fmt.Errorf("send an answer: %w", err))
	}
}

func (s *scaleway) run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := s.step(ctx); err != nil && ctx.Err() == nil {
			s.mu.Lock()
			s.problems = append(s.problems, err)
			s.mu.Unlock()
		}
		time.Sleep(tick)
	}
}

func (s *scaleway) step(ctx context.Context) error {
	joined, gone := s.advance()
	for _, node := range joined {
		if err := join(ctx, node); err != nil {
			return err
		}
	}
	for _, name := range gone {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := client.IgnoreNotFound(env.Client.Delete(ctx, node)); err != nil {
			return fmt.Errorf("remove node %s: %w", name, err)
		}
	}
	if err := ready(ctx); err != nil {
		return err
	}
	return schedule(ctx)
}

func (s *scaleway) advance() (joined []*corev1.Node, gone []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]*k8s.Pool, 0, len(s.pools))
	for _, pool := range s.pools {
		node := s.nodes[pool.ID]
		if left, ok := s.leaving[pool.ID]; ok && time.Since(left) > goneAfter {
			gone = append(gone, node.Name)
			delete(s.nodes, pool.ID)
			continue
		}
		kept = append(kept, pool)
		if pool.Status != k8s.PoolStatusScaling {
			continue
		}
		if node.ProviderID == "" && time.Since(*pool.CreatedAt) > serverAfter {
			node.ProviderID = providerID(node.ID)
		}
		if time.Since(*pool.CreatedAt) > joinAfter {
			joined = append(joined, kubeNode(pool, node, "2800m"))
			pool.Status, node.Status = k8s.PoolStatusReady, k8s.NodeStatusReady
		}
	}
	s.pools = kept
	return joined, gone
}

func kubeNode(pool *k8s.Pool, node *k8s.Node, cpu string) *corev1.Node {
	out := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: node.Name, Labels: map[string]string{
			corev1.LabelArchStable:         "amd64",
			corev1.LabelOSStable:           "linux",
			corev1.LabelHostname:           node.Name,
			corev1.LabelInstanceTypeStable: "DEV1-M",
			corev1.LabelTopologyRegion:     "pl-waw",
			corev1.LabelTopologyZone:       string(pool.Zone),
			"k8s.scaleway.com/kapsule":     kapsuleID,
			"k8s.scaleway.com/managed":     "true",
			"k8s.scaleway.com/node":        node.ID,
			"k8s.scaleway.com/pool":        pool.ID,
			"k8s.scaleway.com/pool-name":   pool.Name,
			"k8s.scaleway.com/runtime":     "containerd",
		}},
		Spec: corev1.NodeSpec{ProviderID: node.ProviderID},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3"), corev1.ResourceMemory: resource.MustParse("4003572Ki"), corev1.ResourcePods: resource.MustParse("110"), corev1.ResourceEphemeralStorage: resource.MustParse("36742848Ki")},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("2852596Ki"), corev1.ResourcePods: resource.MustParse("110"), corev1.ResourceEphemeralStorage: resource.MustParse("33862208661")},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", LastTransitionTime: metav1.Now(), LastHeartbeatTime: metav1.Now()}},
		},
	}
	for _, taint := range pool.StartupTaints {
		out.Spec.Taints = append(out.Spec.Taints, corev1.Taint{Key: taint.Key, Value: taint.Value, Effect: corev1.TaintEffect(taint.Effect)})
	}
	return out
}

func join(ctx context.Context, node *corev1.Node) error {
	state := node.Status
	if err := env.Client.Create(ctx, node); err != nil {
		return fmt.Errorf("create node %s: %w", node.Name, err)
	}
	node.Status = state
	if err := env.Client.Status().Update(ctx, node); err != nil {
		return fmt.Errorf("report node %s: %w", node.Name, err)
	}
	return nil
}

func ready(ctx context.Context) error {
	nodes := &corev1.NodeList{}
	if err := env.Client.List(ctx, nodes); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		taints := slices.DeleteFunc(slices.Clone(node.Spec.Taints), func(t corev1.Taint) bool { return t.Key == corev1.TaintNodeNotReady })
		if len(node.Status.Conditions) == 0 || len(taints) == len(node.Spec.Taints) {
			continue
		}
		node.Spec.Taints = taints
		if err := env.Client.Update(ctx, node); err != nil && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return fmt.Errorf("mark node %s as ready: %w", node.Name, err)
		}
	}
	return nil
}

func schedule(ctx context.Context) error {
	pods, nodes := &corev1.PodList{}, &corev1.NodeList{}
	if err := env.Client.List(ctx, pods, client.InNamespace(metav1.NamespaceDefault)); err != nil {
		return fmt.Errorf("list the pods: %w", err)
	}
	if err := env.Client.List(ctx, nodes); err != nil {
		return fmt.Errorf("list the nodes: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != "" {
			continue
		}
		if err := place(ctx, pod, nodes.Items, pods.Items); err != nil {
			return err
		}
	}
	return nil
}

func fits(pod *corev1.Pod, node *corev1.Node, pods []corev1.Pod) bool {
	free := node.Status.Allocatable[corev1.ResourceCPU].DeepCopy()
	for i := range pods {
		if pods[i].Spec.NodeName == node.Name {
			free.Sub(pods[i].Spec.Containers[0].Resources.Requests[corev1.ResourceCPU])
		}
	}
	tolerated := !slices.ContainsFunc(node.Spec.Taints, func(taint corev1.Taint) bool {
		return !slices.ContainsFunc(pod.Spec.Tolerations, func(t corev1.Toleration) bool {
			return t.Key == taint.Key && t.Value == taint.Value && t.Effect == taint.Effect
		})
	})
	return tolerated && node.DeletionTimestamp.IsZero() && labels.SelectorFromSet(pod.Spec.NodeSelector).Matches(labels.Set(node.Labels)) &&
		free.Cmp(pod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]) >= 0
}

func place(ctx context.Context, pod *corev1.Pod, nodes []corev1.Node, pods []corev1.Pod) error {
	for i := range nodes {
		if !fits(pod, &nodes[i], pods) {
			continue
		}
		binding := &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: nodes[i].Name}}
		if err := env.Client.SubResource("binding").Create(ctx, pod, binding); err != nil {
			return fmt.Errorf("bind pod %s: %w", pod.Name, err)
		}
		pod.Spec.NodeName = nodes[i].Name
		return nil
	}
	if len(pod.Status.Conditions) > 0 {
		return nil
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, LastTransitionTime: metav1.Now()}}
	if err := env.Client.Status().Update(ctx, pod); err != nil {
		return fmt.Errorf("mark pod %s: %w", pod.Name, err)
	}
	return nil
}
