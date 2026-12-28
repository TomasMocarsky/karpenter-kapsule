package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/scaleway/scaleway-sdk-go/scw"
	coreoperator "sigs.k8s.io/karpenter/pkg/operator"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/credentials"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/operator/options"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
)

const IdentityTimeout = 30 * time.Second

var ErrNoOptions = errors.New("the Scaleway options were not parsed into the context")

type Operator struct {
	*coreoperator.Operator
	Options  *options.Options
	Client   *scw.Client
	API      scwapi.API
	Identity ownership.Identity
}

func NewOperator(ctx context.Context, op *coreoperator.Operator) (context.Context, *Operator, error) {
	opts := options.FromContext(ctx)
	if opts == nil {
		return ctx, nil, ErrNoOptions
	}
	key, err := credentials.Load(opts.CredentialsDir)
	if err != nil {
		return ctx, nil, err
	}
	client, err := scw.NewClient(key, scw.WithHTTPClient(kapsuleapi.HTTPClient()))
	if err != nil {
		return ctx, nil, fmt.Errorf("build the Scaleway client: %w", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, IdentityTimeout)
	defer cancel()
	identity, err := ownership.ReadIdentity(readCtx, op.GetAPIReader(), opts.ClusterName)
	if err != nil {
		return ctx, nil, fmt.Errorf("identify the cluster: %w", err)
	}
	return ctx, &Operator{Operator: op, Options: opts, Client: client, API: scwapi.New(client), Identity: identity}, nil
}
