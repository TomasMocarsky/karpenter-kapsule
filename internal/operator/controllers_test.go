package operator_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/controller"
	"github.com/awslabs/operatorpkg/option"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	corecontrollers "sigs.k8s.io/karpenter/pkg/controllers"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeoverlay"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/prediction"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/bootstrap"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/nodeclass"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

var _ operator.NewControllersFunc = corecontrollers.NewControllers

type stubProvider struct {
	cloudprovider.CloudProvider
	types []*cloudprovider.InstanceType
}

func (s *stubProvider) Name() string { return "stub" }

func (s *stubProvider) GetInstanceTypes(context.Context, *karpv1.NodePool) ([]*cloudprovider.InstanceType, error) {
	return s.types, nil
}

type captured struct {
	calls                 int
	overlaid, undecorated cloudprovider.CloudProvider
	cluster               *state.Cluster
	store                 *nodeoverlay.InstanceTypeStore
	predictions           *prediction.Store
}

func (c *captured) build(_ context.Context, _ manager.Manager, _ clock.Clock, _ client.Client, _ events.Recorder, cloudProvider, overlayUndecorated cloudprovider.CloudProvider, cluster *state.Cluster, store *nodeoverlay.InstanceTypeStore, predictions *prediction.Store, _ ...option.Function[corecontrollers.ControllerOptions]) []controller.Controller {
	c.calls++
	c.overlaid, c.undecorated, c.cluster, c.store, c.predictions = cloudProvider, overlayUndecorated, cluster, store, predictions
	return nil
}

func TestControllersGetTheOverlaidAndTheUndecoratedProvider(t *testing.T) {
	ctx := coreoptions.ToContext(context.Background(), &coreoptions.Options{FeatureGates: coreoptions.FeatureGates{NodeOverlay: true}})
	stub := &stubProvider{types: []*cloudprovider.InstanceType{{Name: "DEV1-S"}}}
	deps := operator.Deps{
		Clock:         clocktesting.NewFakeClock(time.Unix(0, 0)),
		InstanceTypes: nodeoverlay.NewInstanceTypeStore(),
		Predictions:   prediction.NewStore(),
	}
	var got captured
	if _, err := operator.Controllers(ctx, stub, deps, got.build); err != nil {
		t.Fatalf("Controllers: %v", err)
	}
	if got.calls != 1 {
		t.Fatalf("NewControllers called %d times, want 1", got.calls)
	}
	pool := &karpv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	if _, err := got.overlaid.GetInstanceTypes(ctx, pool); !cloudprovider.IsUnevaluatedNodePoolError(err) {
		t.Fatalf("the cloudProvider argument answered %v, want the overlay's unevaluated NodePool error: core needs the overlay-decorated provider there", err)
	}
	types, err := got.undecorated.GetInstanceTypes(ctx, pool)
	if err != nil || len(types) != 1 || types[0].Name != "DEV1-S" {
		t.Fatalf("the overlayUndecorated argument answered %v, %v; want the provider's own types with no overlay applied", types, err)
	}
	if got.overlaid == cloudprovider.CloudProvider(stub) || got.undecorated == cloudprovider.CloudProvider(stub) || got.overlaid == got.undecorated {
		t.Fatal("a provider reached core without the metrics decorator, or both arguments are the same value")
	}
	if got.cluster == nil || got.store != deps.InstanceTypes || got.predictions != deps.Predictions {
		t.Fatalf("cluster %p, store %p, predictions %p: want a cluster state and the operator's own stores", got.cluster, got.store, got.predictions)
	}
}

func TestProviderControllersAreTheNodeClassAndTokenControllers(t *testing.T) {
	const project = "7c1f0c0e-3f0a-4d6b-9d55-0a1b2c3d4e5f"
	clk := clocktesting.NewFakeClock(time.Unix(0, 0))
	got := operator.ProviderControllers(nil, nil, clk, project)
	if len(got) != 2 {
		t.Fatalf("ProviderControllers = %d controllers, want the NodeClass readiness and the token cleanup controllers", len(got))
	}
	if _, ok := got[0].(*nodeclass.Controller); !ok {
		t.Fatalf("first provider controller = %T, want *nodeclass.Controller", got[0])
	}
	if want := nodeclass.NewController(nil, nil, clk, project); !reflect.DeepEqual(got[0], controller.Controller(want)) {
		t.Fatalf("the NodeClass controller = %+v, want %+v: it must check groups against the given Project", got[0], want)
	}
	if _, ok := got[1].(*bootstrap.Controller); !ok {
		t.Fatalf("second provider controller = %T, want *bootstrap.Controller", got[1])
	}
}

func TestMainStartsTheProviderControllers(t *testing.T) {
	root, err := testenv.ModuleRoot()
	if err != nil {
		t.Fatalf("module root: %v", err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, "cmd", "controller", "main.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	appended, started := false, false
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			appended = appended || appendsProviderControllers(node)
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithControllers" && node.Ellipsis.IsValid() && len(node.Args) == 2 {
				if arg, isIdent := node.Args[1].(*ast.Ident); isIdent && arg.Name == "controllers" {
					started = appended
				}
			}
		}
		return true
	})
	if !started {
		t.Fatal("cmd/controller/main.go must append the controllers of op.Provider to controllers before WithControllers(ctx, controllers...)")
	}
}

func appendsProviderControllers(node *ast.AssignStmt) bool {
	if len(node.Lhs) != 1 || len(node.Rhs) != 1 {
		return false
	}
	lhs, ok := node.Lhs[0].(*ast.Ident)
	if !ok || lhs.Name != "controllers" {
		return false
	}
	call, ok := node.Rhs[0].(*ast.CallExpr)
	if !ok || !call.Ellipsis.IsValid() || len(call.Args) != 2 {
		return false
	}
	if fn, isIdent := call.Fun.(*ast.Ident); !isIdent || fn.Name != "append" {
		return false
	}
	if first, isIdent := call.Args[0].(*ast.Ident); !isIdent || first.Name != "controllers" {
		return false
	}
	second, isIdent := call.Args[1].(*ast.Ident)
	return isIdent && second.Name == "own"
}
