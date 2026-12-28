package scwapi

import (
	"context"
	"fmt"

	block "github.com/scaleway/scaleway-sdk-go/api/block/v1"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	marketplace "github.com/scaleway/scaleway-sdk-go/api/marketplace/v2"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	"github.com/scaleway/scaleway-sdk-go/validation"
)

type API interface {
	CreateServer(ctx context.Context, req *instance.CreateServerRequest) (*instance.CreateServerResponse, error)
	SetServerUserData(ctx context.Context, req *instance.SetServerUserDataRequest) error
	ServerAction(ctx context.Context, req *instance.ServerActionRequest) (*instance.ServerActionResponse, error)
	GetServer(ctx context.Context, req *instance.GetServerRequest) (*instance.GetServerResponse, error)
	ListServers(ctx context.Context, req *instance.ListServersRequest) (*instance.ListServersResponse, error)
	DeleteServer(ctx context.Context, req *instance.DeleteServerRequest) error
	CreatePrivateNIC(ctx context.Context, req *instance.CreatePrivateNICRequest) (*instance.CreatePrivateNICResponse, error)
	ListServersTypes(ctx context.Context, req *instance.ListServersTypesRequest) (*instance.ListServersTypesResponse, error)
	GetServerTypesAvailability(ctx context.Context, req *instance.GetServerTypesAvailabilityRequest) (*instance.GetServerTypesAvailabilityResponse, error)
	GetSecurityGroup(ctx context.Context, req *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error)
	ListIPs(ctx context.Context, req *instance.ListIPsRequest) (*instance.ListIPsResponse, error)
	DeleteIP(ctx context.Context, req *instance.DeleteIPRequest) error
	ListVolumes(ctx context.Context, req *block.ListVolumesRequest) (*block.ListVolumesResponse, error)
	DeleteVolume(ctx context.Context, req *block.DeleteVolumeRequest) error
	ListPublicCatalogProducts(ctx context.Context, req *productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest) (*productcatalog.ListPublicCatalogProductsResponse, error)
	GetLocalImageByLabel(ctx context.Context, req *marketplace.GetLocalImageByLabelRequest) (*marketplace.LocalImage, error)
}

type ImageNotUUIDError struct {
	Image string
}

func (e *ImageNotUUIDError) Error() string {
	return "the image is not a UUID: resolve a label with GetLocalImageByLabel before CreateServer"
}

func CheckImage(image *string) error {
	if image != nil && !validation.IsUUID(*image) {
		return &ImageNotUUIDError{Image: *image}
	}
	return nil
}

type Client struct {
	instance    *instance.API
	block       *block.API
	catalog     *productcatalog.PublicCatalogAPI
	marketplace *marketplace.API
}

func New(client *scw.Client) *Client {
	return &Client{
		instance:    instance.NewAPI(client),
		block:       block.NewAPI(client),
		catalog:     productcatalog.NewPublicCatalogAPI(client),
		marketplace: marketplace.NewAPI(client),
	}
}

func (c *Client) CreateServer(ctx context.Context, req *instance.CreateServerRequest) (*instance.CreateServerResponse, error) {
	if err := CheckImage(req.Image); err != nil {
		return nil, wrap("CreateServer", err)
	}
	resp, err := c.instance.CreateServer(req, scw.WithContext(ctx))
	return resp, wrap("CreateServer", err)
}

func (c *Client) SetServerUserData(ctx context.Context, req *instance.SetServerUserDataRequest) error {
	return wrap("SetServerUserData", c.instance.SetServerUserData(req, scw.WithContext(ctx)))
}

func (c *Client) ServerAction(ctx context.Context, req *instance.ServerActionRequest) (*instance.ServerActionResponse, error) {
	resp, err := c.instance.ServerAction(req, scw.WithContext(ctx))
	return resp, wrap("ServerAction", err)
}

func (c *Client) GetServer(ctx context.Context, req *instance.GetServerRequest) (*instance.GetServerResponse, error) {
	resp, err := c.instance.GetServer(req, scw.WithContext(ctx))
	return resp, wrap("GetServer", err)
}

func (c *Client) ListServers(ctx context.Context, req *instance.ListServersRequest) (*instance.ListServersResponse, error) {
	resp, err := c.instance.ListServers(req, scw.WithContext(ctx))
	return resp, wrap("ListServers", err)
}

func (c *Client) DeleteServer(ctx context.Context, req *instance.DeleteServerRequest) error {
	return wrap("DeleteServer", c.instance.DeleteServer(req, scw.WithContext(ctx)))
}

func (c *Client) CreatePrivateNIC(ctx context.Context, req *instance.CreatePrivateNICRequest) (*instance.CreatePrivateNICResponse, error) {
	resp, err := c.instance.CreatePrivateNIC(req, scw.WithContext(ctx))
	return resp, wrap("CreatePrivateNIC", err)
}

func (c *Client) ListServersTypes(ctx context.Context, req *instance.ListServersTypesRequest) (*instance.ListServersTypesResponse, error) {
	resp, err := c.instance.ListServersTypes(req, scw.WithContext(ctx))
	return resp, wrap("ListServersTypes", err)
}

func (c *Client) GetServerTypesAvailability(ctx context.Context, req *instance.GetServerTypesAvailabilityRequest) (*instance.GetServerTypesAvailabilityResponse, error) {
	resp, err := c.instance.GetServerTypesAvailability(req, scw.WithContext(ctx))
	return resp, wrap("GetServerTypesAvailability", err)
}

func (c *Client) GetSecurityGroup(ctx context.Context, req *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error) {
	resp, err := c.instance.GetSecurityGroup(req, scw.WithContext(ctx))
	return resp, wrap("GetSecurityGroup", err)
}

func (c *Client) ListIPs(ctx context.Context, req *instance.ListIPsRequest) (*instance.ListIPsResponse, error) {
	resp, err := c.instance.ListIPs(req, scw.WithContext(ctx))
	return resp, wrap("ListIPs", err)
}

func (c *Client) DeleteIP(ctx context.Context, req *instance.DeleteIPRequest) error {
	return wrap("DeleteIP", c.instance.DeleteIP(req, scw.WithContext(ctx)))
}

func (c *Client) ListVolumes(ctx context.Context, req *block.ListVolumesRequest) (*block.ListVolumesResponse, error) {
	resp, err := c.block.ListVolumes(req, scw.WithContext(ctx))
	return resp, wrap("ListVolumes", err)
}

func (c *Client) DeleteVolume(ctx context.Context, req *block.DeleteVolumeRequest) error {
	return wrap("DeleteVolume", c.block.DeleteVolume(req, scw.WithContext(ctx)))
}

func (c *Client) ListPublicCatalogProducts(ctx context.Context, req *productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest) (*productcatalog.ListPublicCatalogProductsResponse, error) {
	resp, err := c.catalog.ListPublicCatalogProducts(req, scw.WithContext(ctx))
	return resp, wrap("ListPublicCatalogProducts", err)
}

func (c *Client) GetLocalImageByLabel(ctx context.Context, req *marketplace.GetLocalImageByLabelRequest) (*marketplace.LocalImage, error) {
	resp, err := c.marketplace.GetLocalImageByLabel(req, scw.WithContext(ctx))
	return resp, wrap("GetLocalImageByLabel", err)
}

func wrap(call string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("scaleway %s: %w", call, err)
}
