package operator_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	coreoperator "sigs.k8s.io/karpenter/pkg/operator"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
)

const clusterUID = types.UID("6b1e9a52-1c1f-4a63-9a43-3f2d8e1b7c10")

type readerFunc func(ctx context.Context, key client.ObjectKey, obj client.Object) error

func (f readerFunc) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return f(ctx, key, obj)
}

func (readerFunc) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("no list is needed for the cluster identity")
}

type stubManager struct {
	manager.Manager
	apiReader client.Reader
}

func (m stubManager) GetAPIReader() client.Reader { return m.apiReader }

func coreOperator(read readerFunc) *coreoperator.Operator {
	return &coreoperator.Operator{Manager: stubManager{apiReader: read}}
}

func kubeSystem(_ context.Context, key client.ObjectKey, obj client.Object) error {
	if key != (client.ObjectKey{Name: "kube-system"}) {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, key.Name)
	}
	obj.SetUID(clusterUID)
	return nil
}

func TestNewOperatorNeedsParsedOptions(t *testing.T) {
	if _, op, err := operator.NewOperator(context.Background(), nil); !errors.Is(err, operator.ErrNoOptions) || op != nil {
		t.Fatalf("NewOperator without options = %+v, %v; want ErrNoOptions", op, err)
	}
	opts := selfManaged(t, "prod")
	ctx, op, err := operator.NewOperator(opts.ToContext(context.Background()), coreOperator(kubeSystem))
	if err != nil || op == nil || op.API == nil || op.Options != opts || options.FromContext(ctx) != opts {
		t.Fatalf("NewOperator with options = %+v, %v", op, err)
	}
}

func TestNewOperatorReadsTheClusterIdentityPastTheCache(t *testing.T) {
	ctx := selfManaged(t, "prod").ToContext(context.Background())
	_, op, err := operator.NewOperator(ctx, coreOperator(kubeSystem))
	if want := (ownership.Identity{ClusterName: "prod", ClusterUID: clusterUID}); err != nil || op.Identity != want {
		t.Fatalf("NewOperator = %+v, %v; want identity %+v from the API reader", op, err, want)
	}
}

func TestNewOperatorFailsWithoutAClusterIdentity(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "kube-system", errors.New("rbac"))
	cases := []struct {
		name    string
		cluster string
		read    readerFunc
		want    func(error) bool
	}{
		{"kube-system forbidden", "prod", func(context.Context, client.ObjectKey, client.Object) error { return forbidden }, apierrors.IsForbidden},
		{"kube-system without a UID", "prod", func(context.Context, client.ObjectKey, client.Object) error { return nil }, func(err error) bool { return errors.Is(err, ownership.ErrNoClusterUID) }},
		{"bad cluster name", "a=b", kubeSystem, func(err error) bool { return errors.Is(err, ownership.ErrClusterName) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := selfManaged(t, tc.cluster).ToContext(context.Background())
			if _, op, err := operator.NewOperator(ctx, coreOperator(tc.read)); err == nil || !tc.want(err) || op != nil {
				t.Fatalf("NewOperator = %+v, %v; want a refusal", op, err)
			}
		})
	}
}

func TestNewOperatorGivesUpOnAHungAPIServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := selfManaged(t, "prod").ToContext(context.Background())
		began := time.Now()
		_, op, err := operator.NewOperator(ctx, coreOperator(func(ctx context.Context, _ client.ObjectKey, _ client.Object) error {
			<-ctx.Done()
			return ctx.Err()
		}))
		if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || op != nil || took != operator.IdentityTimeout || took > time.Minute {
			t.Fatalf("NewOperator with a hung API server = %+v, %v after %v; want a deadline error after %v", op, err, took, operator.IdentityTimeout)
		}
	})
}
