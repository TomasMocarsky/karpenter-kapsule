package kapsuleapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/api/vpcgw/v2"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"k8s.io/client-go/util/flowcontrol"
)

const (
	CallsPerSecond = 20
	callTimeout    = 15 * time.Second
	pageSize       = 100
	maxPages       = 100
	readTries      = 3
)

var ErrUnstableList = errors.New("the list changed on every read")

type API interface {
	GetCluster(ctx context.Context) (*k8s.Cluster, error)
	ListPools(ctx context.Context) ([]*k8s.Pool, error)
	ListNodes(ctx context.Context) ([]*k8s.Node, error)
	GetPool(ctx context.Context, id string) (*k8s.Pool, error)
	CreatePool(ctx context.Context, req *k8s.CreatePoolRequest) (*k8s.Pool, error)
	DeletePool(ctx context.Context, id string) error
	ListGatewayNetworks(ctx context.Context, privateNetworkID string) ([]*vpcgw.GatewayNetwork, error)
}

type limited struct {
	next    http.RoundTripper
	limiter flowcontrol.RateLimiter
}

func (l *limited) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := l.limiter.Wait(req.Context()); err != nil {
		return nil, fmt.Errorf("wait for a free API call: %w", err)
	}
	return l.next.RoundTrip(req)
}

func HTTPClient() *http.Client {
	return &http.Client{
		Timeout:   2 * callTimeout,
		Transport: &limited{next: http.DefaultTransport, limiter: flowcontrol.NewTokenBucketRateLimiter(CallsPerSecond, CallsPerSecond)},
	}
}

type Client struct {
	k8s     *k8s.API
	gateway *vpcgw.API
	region  scw.Region
	cluster string
}

var _ API = (*Client)(nil)

func New(client *scw.Client, region scw.Region, cluster string) *Client {
	return &Client{k8s: k8s.NewAPI(client), gateway: vpcgw.NewAPI(client), region: region, cluster: cluster}
}

func (c *Client) GetCluster(ctx context.Context) (*k8s.Cluster, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := c.k8s.GetCluster(&k8s.GetClusterRequest{Region: c.region, ClusterID: c.cluster}, scw.WithContext(ctx))
	return out, wrap("GetCluster", err)
}

func (c *Client) ListPools(ctx context.Context) ([]*k8s.Pool, error) {
	return all("ListPools", func(p *k8s.Pool) string { return p.ID }, func(page int32) ([]*k8s.Pool, uint64, error) {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		resp, err := c.k8s.ListPools(&k8s.ListPoolsRequest{Region: c.region, ClusterID: c.cluster, OrderBy: k8s.ListPoolsRequestOrderByCreatedAtAsc, Page: &page, PageSize: scw.Uint32Ptr(pageSize)}, scw.WithContext(callCtx))
		if err != nil {
			return nil, 0, err
		}
		return resp.Pools, resp.TotalCount, nil
	})
}

func (c *Client) ListNodes(ctx context.Context) ([]*k8s.Node, error) {
	return all("ListNodes", func(n *k8s.Node) string { return n.ID }, func(page int32) ([]*k8s.Node, uint64, error) {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		resp, err := c.k8s.ListNodes(&k8s.ListNodesRequest{Region: c.region, ClusterID: c.cluster, OrderBy: k8s.ListNodesRequestOrderByCreatedAtAsc, Page: &page, PageSize: scw.Uint32Ptr(pageSize)}, scw.WithContext(callCtx))
		if err != nil {
			return nil, 0, err
		}
		return resp.Nodes, resp.TotalCount, nil
	})
}

func (c *Client) GetPool(ctx context.Context, id string) (*k8s.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := c.k8s.GetPool(&k8s.GetPoolRequest{Region: c.region, PoolID: id}, scw.WithContext(ctx))
	return out, wrap("GetPool", err)
}

func (c *Client) CreatePool(ctx context.Context, req *k8s.CreatePoolRequest) (*k8s.Pool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	bound := *req
	bound.Region, bound.ClusterID = c.region, c.cluster
	out, err := c.k8s.CreatePool(&bound, scw.WithContext(ctx))
	return out, wrap("CreatePool", err)
}

func (c *Client) DeletePool(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := c.k8s.DeletePool(&k8s.DeletePoolRequest{Region: c.region, PoolID: id}, scw.WithContext(ctx))
	return wrap("DeletePool", err)
}

func (c *Client) ListGatewayNetworks(ctx context.Context, privateNetworkID string) ([]*vpcgw.GatewayNetwork, error) {
	var out []*vpcgw.GatewayNetwork
	for _, zone := range c.gateway.Zones() {
		if region, err := zone.Region(); err != nil || region != c.region {
			continue
		}
		found, err := all("ListGatewayNetworks", func(n *vpcgw.GatewayNetwork) string { return n.ID }, func(page int32) ([]*vpcgw.GatewayNetwork, uint64, error) {
			callCtx, cancel := context.WithTimeout(ctx, callTimeout)
			defer cancel()
			resp, err := c.gateway.ListGatewayNetworks(&vpcgw.ListGatewayNetworksRequest{Zone: zone, OrderBy: vpcgw.ListGatewayNetworksRequestOrderByCreatedAtAsc, Page: &page, PageSize: scw.Uint32Ptr(pageSize), PrivateNetworkIDs: []string{privateNetworkID}}, scw.WithContext(callCtx))
			if err != nil {
				return nil, 0, err
			}
			return resp.GatewayNetworks, resp.TotalCount, nil
		})
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

func all[T any](call string, id func(T) string, fetch func(page int32) ([]T, uint64, error)) ([]T, error) {
	for range readTries {
		items, complete, err := read(id, fetch)
		if err != nil {
			return nil, wrap(call, err)
		}
		if complete {
			return items, nil
		}
	}
	return nil, wrap(call, ErrUnstableList)
}

func read[T any](id func(T) string, fetch func(page int32) ([]T, uint64, error)) (items []T, complete bool, err error) {
	seen := map[string]bool{}
	for page := int32(1); page <= maxPages; page++ {
		got, total, err := fetch(page)
		if err != nil {
			return nil, false, err
		}
		for _, item := range got {
			if !seen[id(item)] {
				seen[id(item)] = true
				items = append(items, item)
			}
		}
		if len(got) < pageSize || uint64(len(items)) >= total {
			return items, uint64(len(items)) == total, nil
		}
	}
	return nil, false, nil
}

func NotFound(err error) bool {
	var missing *scw.ResourceNotFoundError
	return errors.As(err, &missing) || status(err) == http.StatusNotFound
}

func Refused(err error) bool {
	var denied *scw.PermissionsDeniedError
	var authn *scw.DeniedAuthenticationError
	var authnValue scw.DeniedAuthenticationError
	code := status(err)
	return errors.As(err, &denied) || errors.As(err, &authn) || errors.As(err, &authnValue) || code == http.StatusUnauthorized || code == http.StatusForbidden
}

func status(err error) int {
	var resp *scw.ResponseError
	if errors.As(err, &resp) {
		return resp.StatusCode
	}
	return 0
}

func wrap(call string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("scaleway %s: %w", call, err)
}
