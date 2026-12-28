package operator_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	coreoperator "sigs.k8s.io/karpenter/pkg/operator"

	provider "github.com/TomasMocarsky/karpenter-kapsule/internal/cloudprovider"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsule"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
)

const (
	kapsuleCluster = "c1c1c1c1-0000-4000-8000-000000000001"
	kapsuleProject = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"
	ownServer      = "scaleway://instance/pl-waw-1/0b8c1b8e-3a6d-4f6e-9c1a-2d4e6f8a0b1c"
)

type clientManager struct {
	manager.Manager
	kube client.Client
}

func (m clientManager) GetClient() client.Client    { return m.kube }
func (m clientManager) GetAPIReader() client.Reader { return m.kube }

func inCluster(t *testing.T, backend, server string) *operator.Operator {
	t.Helper()
	t.Setenv("SYSTEM_NAMESPACE", "karpenter")
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any = map[string]any{"id": kapsuleCluster, "type": "kapsule", "project_id": kapsuleProject, "status": "ready", "private_network_id": "n"}
		if strings.HasSuffix(r.URL.Path, "/nodes") {
			body = map[string]any{"total_count": 1, "nodes": []map[string]string{{"id": "n", "provider_id": server}}}
		}
		w.Header().Set("Content-Type", "application/json")
		if encodeErr := json.NewEncoder(w).Encode(body); encodeErr != nil {
			t.Errorf("answer: %v", encodeErr)
		}
	}))
	t.Cleanup(api.Close)
	scaleway, err := scw.NewClient(scw.WithAPIURL(api.URL), scw.WithoutAuth())
	if err != nil {
		t.Fatal(err)
	}
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "karpenter", Name: host}, Spec: corev1.PodSpec{NodeName: "system"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "system"}, Spec: corev1.NodeSpec{ProviderID: ownServer}},
	).Build()
	return &operator.Operator{
		Operator: &coreoperator.Operator{Manager: clientManager{kube: kube}, Clock: clock.RealClock{}},
		Options:  &options.Options{Backend: backend, ClusterID: kapsuleCluster, Region: "pl-waw", ProjectID: kapsuleProject},
		Client:   scaleway,
	}
}

func TestEachBackendStartsItsOwnProviderAndControllersOnly(t *testing.T) {
	got, own, err := inCluster(t, options.BackendKapsule, ownServer).Provider(context.Background())
	if err != nil || len(own) != 3 {
		t.Fatalf("Provider on Kapsule = %d controllers, %v", len(own), err)
	}
	if _, ok := got.(*kapsule.Provider); !ok {
		t.Errorf("provider = %T", got)
	}
	_, isCatalog := own[0].(*kapsule.CatalogController)
	_, isClass := own[1].(*kapsule.ClassController)
	_, isCleaner := own[2].(*kapsule.Cleaner)
	if !isCatalog || !isClass || !isCleaner {
		t.Errorf("controllers = %T, %T, %T", own[0], own[1], own[2])
	}
	got, own, err = inCluster(t, options.BackendSelfManaged, ownServer).Provider(context.Background())
	if _, ok := got.(*provider.CloudProvider); !ok || err != nil || len(own) != 2 {
		t.Errorf("self-managed = %T with %d controllers, %v", got, len(own), err)
	}
}

func TestKapsuleDoesNotStartInAnotherCluster(t *testing.T) {
	got, own, err := inCluster(t, options.BackendKapsule, "scaleway://instance/pl-waw-1/other").Provider(context.Background())
	if !errors.Is(err, kapsule.ErrWrongCluster) || got != nil || own != nil {
		t.Fatalf("Provider = %v, %v, %v; want ErrWrongCluster", got, own, err)
	}
}
