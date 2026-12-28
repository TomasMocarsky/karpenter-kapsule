package fake

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	block "github.com/scaleway/scaleway-sdk-go/api/block/v1"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	marketplace "github.com/scaleway/scaleway-sdk-go/api/marketplace/v2"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	sdkerrors "github.com/scaleway/scaleway-sdk-go/errors"
	"github.com/scaleway/scaleway-sdk-go/scw"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
)

const (
	defaultPerPage = 50
	maxPerPage     = 100
)

var ErrLostAnswer = fmt.Errorf("the answer was lost: %w", context.DeadlineExceeded)

var methodNames = func() map[string]bool {
	t := reflect.TypeFor[scwapi.API]()
	names := make(map[string]bool, t.NumMethod())
	for i := range t.NumMethod() {
		names[t.Method(i).Name] = true
	}
	return names
}()

var allowedActions = map[instance.ServerState][]instance.ServerAction{
	instance.ServerStateRunning: {
		instance.ServerActionPoweroff, instance.ServerActionTerminate, instance.ServerActionReboot, instance.ServerActionStopInPlace, instance.ServerActionBackup,
	},
	instance.ServerStateStopped:        {instance.ServerActionPoweron, instance.ServerActionBackup},
	instance.ServerStateStarting:       {},
	instance.ServerStateStopping:       {},
	instance.ServerStateStoppedInPlace: {},
	instance.ServerStateLocked:         {},
}

var settled = map[instance.ServerState]instance.ServerState{
	instance.ServerStateStarting: instance.ServerStateRunning,
	instance.ServerStateStopping: instance.ServerStateStopped,
}

type Call struct {
	Method string
	Req    any
}

type key struct {
	zone scw.Zone
	id   string
}

type entry[T any] struct {
	seq     int
	created time.Time
	obj     T
	leaving bool
}

type filter struct {
	name string
	set  bool
}

type Cloud struct {
	mu       sync.Mutex
	now      func() time.Time
	seq      int
	calls    []Call
	nextErr  map[string][]error
	failAt   map[int]error
	lose     map[string][]error
	servers  map[key]*entry[*instance.Server]
	volumes  map[key]*entry[*block.Volume]
	local    map[key]*entry[*instance.Volume]
	ips      map[key]*entry[*instance.IP]
	groups   map[key]*instance.SecurityGroup
	userData map[key]map[string][]byte
	types    map[scw.Zone]map[string]*instance.ServerType
	avail    map[scw.Zone]map[string]*instance.GetServerTypesAvailabilityResponseAvailability
	products []*productcatalog.PublicCatalogProduct
	images   []*marketplace.LocalImage
}

func New(now func() time.Time) *Cloud {
	if now == nil {
		now = time.Now
	}
	return &Cloud{
		now:      now,
		nextErr:  map[string][]error{},
		failAt:   map[int]error{},
		lose:     map[string][]error{},
		servers:  map[key]*entry[*instance.Server]{},
		volumes:  map[key]*entry[*block.Volume]{},
		local:    map[key]*entry[*instance.Volume]{},
		ips:      map[key]*entry[*instance.IP]{},
		groups:   map[key]*instance.SecurityGroup{},
		userData: map[key]map[string][]byte{},
		types:    map[scw.Zone]map[string]*instance.ServerType{},
		avail:    map[scw.Zone]map[string]*instance.GetServerTypesAvailabilityResponseAvailability{},
	}
}

func (c *Cloud) NextError(method string, err error) {
	mustKnow(method)
	mustError("NextError", err)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextErr[method] = append(c.nextErr[method], err)
}

func (c *Cloud) FailCall(n int, err error) {
	mustError("FailCall", err)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failAt[n] = err
}

func (c *Cloud) LoseAnswer(method string, err error) {
	mustKnow(method)
	mustError("LoseAnswer", err)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lose[method] = append(c.lose[method], err)
}

func (c *Cloud) Advance(zone scw.Zone, serverID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := key{zone, serverID}
	s, ok := c.servers[k]
	if !ok {
		panic(fmt.Sprintf("fake: Advance: no server %s in %s", serverID, zone))
	}
	next, transient := settled[s.obj.State]
	if !transient {
		panic(fmt.Sprintf("fake: Advance: server %s is %s, not starting or stopping", serverID, s.obj.State))
	}
	if s.leaving {
		c.removeServer(k, true)
		return
	}
	setState(s.obj, next)
}

func (c *Cloud) Calls() []Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Call, len(c.calls))
	for i, call := range c.calls {
		out[i] = Call{Method: call.Method, Req: clone(call.Req)}
	}
	return out
}

func (c *Cloud) CalledWith(method string) []any {
	mustKnow(method)
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []any
	for _, call := range c.calls {
		if call.Method == method {
			out = append(out, clone(call.Req))
		}
	}
	return out
}

func (c *Cloud) Servers(zone scw.Zone) []*instance.Server {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clone(inZone(c.servers, zone, false, func(*instance.Server) bool { return true }))
}

func (c *Cloud) Volumes(zone scw.Zone) []*block.Volume {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clone(inZone(c.volumes, zone, false, func(*block.Volume) bool { return true }))
}

func (c *Cloud) LocalVolumes(zone scw.Zone) []*instance.Volume {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clone(inZone(c.local, zone, false, func(*instance.Volume) bool { return true }))
}

func (c *Cloud) IPs(zone scw.Zone) []*instance.IP {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clone(inZone(c.ips, zone, false, func(*instance.IP) bool { return true }))
}

func (c *Cloud) UserData(zone scw.Zone, serverID, name string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	data, ok := c.userData[key{zone, serverID}][name]
	return bytes.Clone(data), ok
}

func (c *Cloud) AddServer(s *instance.Server) {
	mustPlant("AddServer", s.Zone, s.ID)
	if _, ok := allowedActions[s.State]; !ok {
		panic(fmt.Sprintf("fake: AddServer: server state %q is not modeled", s.State))
	}
	for _, v := range s.Volumes {
		if v == nil || v.ID == "" || !slices.Contains(modeledVolumeTypes, v.VolumeType) {
			panic(fmt.Sprintf("fake: AddServer: volume %+v is not modeled; give it an ID and type sbs_volume, l_ssd or scratch", v))
		}
		if v.VolumeType == instance.VolumeServerVolumeTypeSbsVolume && (v.Name != nil || v.Size != nil) {
			panic("fake: AddServer: the API shows no name and no size for an sbs volume of a server")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	obj := clone(s)
	setState(obj, s.State)
	for _, v := range obj.Volumes {
		if v.VolumeType != instance.VolumeServerVolumeTypeSbsVolume {
			c.local[key{s.Zone, v.ID}] = newEntry(c, &instance.Volume{
				ID: v.ID, Name: deref(v.Name), Size: deref(v.Size), VolumeType: instance.VolumeVolumeType(v.VolumeType),
				Server: &instance.ServerSummary{ID: s.ID, Name: s.Name}, State: instance.VolumeStateAvailable, Zone: s.Zone,
			}, nil)
		}
	}
	c.servers[key{s.Zone, s.ID}] = newEntry(c, obj, s.CreationDate)
}

var modeledVolumeTypes = []instance.VolumeServerVolumeType{
	instance.VolumeServerVolumeTypeSbsVolume, instance.VolumeServerVolumeTypeLSSD, instance.VolumeServerVolumeTypeScratch,
}

func (c *Cloud) AddVolume(v *block.Volume) {
	mustPlant("AddVolume", v.Zone, v.ID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.volumes[key{v.Zone, v.ID}] = newEntry(c, clone(v), v.CreatedAt)
}

func (c *Cloud) AddIP(ip *instance.IP) {
	mustPlant("AddIP", ip.Zone, ip.ID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ips[key{ip.Zone, ip.ID}] = newEntry(c, clone(ip), nil)
}

func (c *Cloud) AddSecurityGroup(sg *instance.SecurityGroup) {
	mustPlant("AddSecurityGroup", sg.Zone, sg.ID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.groups[key{sg.Zone, sg.ID}] = clone(sg)
}

func (c *Cloud) AddLocalImage(img *marketplace.LocalImage) {
	mustPlant("AddLocalImage", img.Zone, img.ID)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.images = append(c.images, clone(img))
}

func (c *Cloud) SetServerTypes(zone scw.Zone, types map[string]*instance.ServerType) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.types[zone] = clone(types)
}

func (c *Cloud) SetAvailability(zone scw.Zone, avail map[string]*instance.GetServerTypesAvailabilityResponseAvailability) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.avail[zone] = clone(avail)
}

func (c *Cloud) SetProducts(products []*productcatalog.PublicCatalogProduct) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.products = clone(products)
}

func (c *Cloud) CreateServer(ctx context.Context, req *instance.CreateServerRequest) (*instance.CreateServerResponse, error) {
	pre := errors.Join(
		zoned(req.Zone),
		scwapi.CheckImage(req.Image),
		onlyModeled("CreateServer", req, "Zone", "Name", "DynamicIPRequired", "CommercialType", "Image", "Volumes", "Project", "Tags", "SecurityGroup", "Protected"),
		unsupported("CreateServer",
			filter{"an empty name", req.Name == ""},
			filter{"a server without volume 0", req.CommercialType != "" && req.Image != nil && req.Volumes["0"] == nil},
		),
		checkVolumes(req.Volumes),
	)
	return run(ctx, c, "CreateServer", pre, req, func() (*instance.CreateServerResponse, error) {
		if err := missingArguments(
			filter{"commercial_type", req.CommercialType == ""},
			filter{"image", req.Image == nil},
			filter{"volumes", len(req.Volumes) == 0},
		); err != nil {
			return nil, err
		}
		return &instance.CreateServerResponse{Server: clone(c.createServer(req))}, nil
	})
}

func (c *Cloud) SetServerUserData(ctx context.Context, req *instance.SetServerUserDataRequest) error {
	const method = "SetServerUserData"
	pre := errors.Join(zoned(req.Zone), required("ServerID", req.ServerID), required("Key", req.Key))
	if req.Content == nil {
		pre = errors.Join(pre, sdkerrors.New("field Content cannot be nil in request"))
	}
	if err := errors.Join(pre, ctx.Err()); err != nil {
		return wrap(method, err)
	}
	data, err := io.ReadAll(req.Content)
	if err != nil {
		return wrap(method, fmt.Errorf("read user data: %w", err))
	}
	logged := *req
	logged.Content = bytes.NewReader(data)
	_, err = run(ctx, c, method, nil, &logged, func() (struct{}, error) {
		k := key{req.Zone, req.ServerID}
		if _, missing := c.server(k); missing != nil {
			return struct{}{}, missing
		}
		if c.userData[k] == nil {
			c.userData[k] = map[string][]byte{}
		}
		c.userData[k][req.Key] = data
		return struct{}{}, nil
	})
	return err
}

func (c *Cloud) ServerAction(ctx context.Context, req *instance.ServerActionRequest) (*instance.ServerActionResponse, error) {
	supported := req.Action == instance.ServerActionPoweron || req.Action == instance.ServerActionPoweroff || req.Action == instance.ServerActionTerminate
	pre := errors.Join(zoned(req.Zone), required("ServerID", req.ServerID),
		onlyModeled("ServerAction", req, "Zone", "ServerID", "Action"),
		unsupported("ServerAction", filter{"action " + req.Action.String(), !supported}),
	)
	return run(ctx, c, "ServerAction", pre, req, func() (*instance.ServerActionResponse, error) {
		k := key{req.Zone, req.ServerID}
		s, err := c.server(k)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(s.obj.AllowedActions, req.Action) {
			return nil, refusal(s.obj, fmt.Sprintf("action %s is not allowed while the server is %s", req.Action, s.obj.State))
		}
		switch req.Action {
		case instance.ServerActionPoweron:
			setState(s.obj, instance.ServerStateStarting)
		case instance.ServerActionPoweroff:
			setState(s.obj, instance.ServerStateStopping)
		default:
			if s.obj.Protected {
				return nil, badRequest("the server is protected: terminate refused")
			}
			s.leaving = true
			setState(s.obj, instance.ServerStateStopping)
		}
		return &instance.ServerActionResponse{Task: &instance.Task{HrefFrom: "/servers/" + req.ServerID + "/action"}}, nil
	})
}

func (c *Cloud) GetServer(ctx context.Context, req *instance.GetServerRequest) (*instance.GetServerResponse, error) {
	pre := errors.Join(zoned(req.Zone), required("ServerID", req.ServerID))
	return run(ctx, c, "GetServer", pre, req, func() (*instance.GetServerResponse, error) {
		s, err := c.server(key{req.Zone, req.ServerID})
		if err != nil {
			return nil, err
		}
		return &instance.GetServerResponse{Server: clone(s.obj)}, nil
	})
}

func (c *Cloud) ListServers(ctx context.Context, req *instance.ListServersRequest) (*instance.ListServersResponse, error) {
	desc := req.Order == "" || req.Order == instance.ListServersRequestOrderCreationDateDesc
	pre := errors.Join(zoned(req.Zone), onlyModeled("ListServers", req, "Zone", "PerPage", "Page", "Name", "PrivateIP", "Tags", "Order"), unsupported("ListServers",
		filter{"order " + req.Order.String(), !desc && req.Order != instance.ListServersRequestOrderCreationDateAsc},
		manyTags(req.Tags),
	))
	return run(ctx, c, "ListServers", pre, req, func() (*instance.ListServersResponse, error) {
		ip := reflect.ValueOf(req).Elem().FieldByName("PrivateIP")
		matched := inZone(c.servers, req.Zone, desc, func(s *instance.Server) bool {
			return anyTag(s.Tags, req.Tags) && (req.Name == nil || strings.Contains(s.Name, *req.Name)) &&
				(ip.IsNil() || (s.PrivateIP != nil && *s.PrivateIP == fmt.Sprint(ip)))
		})
		page, err := window(matched, req.Page, req.PerPage, "per_page")
		if err != nil {
			return nil, err
		}
		return &instance.ListServersResponse{TotalCount: count32(len(matched)), Servers: clone(page)}, nil
	})
}

func (c *Cloud) DeleteServer(ctx context.Context, req *instance.DeleteServerRequest) error {
	pre := errors.Join(zoned(req.Zone), required("ServerID", req.ServerID))
	_, err := run(ctx, c, "DeleteServer", pre, req, func() (struct{}, error) {
		k := key{req.Zone, req.ServerID}
		s, err := c.server(k)
		if err != nil {
			return struct{}{}, err
		}
		if s.obj.State != instance.ServerStateStopped {
			return struct{}{}, refusal(s.obj, "the server must be stopped to be deleted")
		}
		if s.obj.Protected {
			return struct{}{}, badRequest("the server is protected: delete refused")
		}
		c.removeServer(k, false)
		return struct{}{}, nil
	})
	return err
}

func (c *Cloud) CreatePrivateNIC(ctx context.Context, req *instance.CreatePrivateNICRequest) (*instance.CreatePrivateNICResponse, error) {
	pre := errors.Join(zoned(req.Zone), required("ServerID", req.ServerID), onlyModeled("CreatePrivateNIC", req, "Zone", "ServerID", "PrivateNetworkID", "Tags"))
	return run(ctx, c, "CreatePrivateNIC", pre, req, func() (*instance.CreatePrivateNICResponse, error) {
		if err := missingArguments(filter{"private_network_id", req.PrivateNetworkID == ""}); err != nil {
			return nil, err
		}
		s, err := c.server(key{req.Zone, req.ServerID})
		if err != nil {
			return nil, err
		}
		now := c.now()
		nic := &instance.PrivateNIC{
			ID: c.nextID(), ServerID: req.ServerID, PrivateNetworkID: req.PrivateNetworkID,
			State: instance.PrivateNICStateAvailable, Tags: slices.Clone(req.Tags), CreationDate: &now, Zone: req.Zone,
		}
		s.obj.PrivateNics = append(s.obj.PrivateNics, nic)
		return &instance.CreatePrivateNICResponse{PrivateNic: clone(nic)}, nil
	})
}

func (c *Cloud) ListServersTypes(ctx context.Context, req *instance.ListServersTypesRequest) (*instance.ListServersTypesResponse, error) {
	return run(ctx, c, "ListServersTypes", zoned(req.Zone), req, func() (*instance.ListServersTypesResponse, error) {
		page, total, err := pageOfMap(c.types[req.Zone], req.Page, req.PerPage)
		if err != nil {
			return nil, err
		}
		return &instance.ListServersTypesResponse{TotalCount: total, Servers: page}, nil
	})
}

func (c *Cloud) GetServerTypesAvailability(ctx context.Context, req *instance.GetServerTypesAvailabilityRequest) (*instance.GetServerTypesAvailabilityResponse, error) {
	return run(ctx, c, "GetServerTypesAvailability", zoned(req.Zone), req, func() (*instance.GetServerTypesAvailabilityResponse, error) {
		page, total, err := pageOfMap(c.avail[req.Zone], req.Page, req.PerPage)
		if err != nil {
			return nil, err
		}
		return &instance.GetServerTypesAvailabilityResponse{TotalCount: total, Servers: page}, nil
	})
}

func (c *Cloud) GetSecurityGroup(ctx context.Context, req *instance.GetSecurityGroupRequest) (*instance.GetSecurityGroupResponse, error) {
	pre := errors.Join(zoned(req.Zone), required("SecurityGroupID", req.SecurityGroupID))
	return run(ctx, c, "GetSecurityGroup", pre, req, func() (*instance.GetSecurityGroupResponse, error) {
		sg, ok := c.groups[key{req.Zone, req.SecurityGroupID}]
		if !ok {
			return nil, &scw.ResourceNotFoundError{Resource: "instance_security_group", ResourceID: req.SecurityGroupID}
		}
		return &instance.GetSecurityGroupResponse{SecurityGroup: clone(sg)}, nil
	})
}

func (c *Cloud) ListIPs(ctx context.Context, req *instance.ListIPsRequest) (*instance.ListIPsResponse, error) {
	pre := errors.Join(zoned(req.Zone), onlyModeled("ListIPs", req, "Zone", "Tags", "PerPage", "Page", "Server"), unsupported("ListIPs", manyTags(req.Tags)))
	return run(ctx, c, "ListIPs", pre, req, func() (*instance.ListIPsResponse, error) {
		matched := inZone(c.ips, req.Zone, false, func(ip *instance.IP) bool {
			return anyTag(ip.Tags, req.Tags) && (req.Server == nil || (ip.Server != nil && ip.Server.ID == *req.Server))
		})
		page, err := window(matched, req.Page, req.PerPage, "per_page")
		if err != nil {
			return nil, err
		}
		return &instance.ListIPsResponse{TotalCount: count32(len(matched)), IPs: clone(page)}, nil
	})
}

func (c *Cloud) DeleteIP(ctx context.Context, req *instance.DeleteIPRequest) error {
	pre := errors.Join(zoned(req.Zone), required("IP", req.IP))
	_, err := run(ctx, c, "DeleteIP", pre, req, func() (struct{}, error) {
		k := key{req.Zone, req.IP}
		if _, ok := c.ips[k]; !ok {
			return struct{}{}, &scw.ResourceNotFoundError{Resource: "instance_ip", ResourceID: req.IP}
		}
		delete(c.ips, k)
		return struct{}{}, nil
	})
	return err
}

func (c *Cloud) ListVolumes(ctx context.Context, req *block.ListVolumesRequest) (*block.ListVolumesResponse, error) {
	desc := req.OrderBy == block.ListVolumesRequestOrderByCreatedAtDesc
	pre := errors.Join(zoned(req.Zone), onlyModeled("ListVolumes", req, "Zone", "OrderBy", "Page", "PageSize", "Name", "Tags"), unsupported("ListVolumes",
		filter{"order_by " + req.OrderBy.String(), !desc && req.OrderBy != "" && req.OrderBy != block.ListVolumesRequestOrderByCreatedAtAsc},
	))
	return run(ctx, c, "ListVolumes", pre, req, func() (*block.ListVolumesResponse, error) {
		matched := inZone(c.volumes, req.Zone, desc, func(v *block.Volume) bool {
			return anyTag(v.Tags, req.Tags) && (req.Name == nil || strings.Contains(v.Name, *req.Name))
		})
		page, err := window(matched, req.Page, req.PageSize, "page_size")
		if err != nil {
			return nil, err
		}
		return &block.ListVolumesResponse{TotalCount: uint64(len(matched)), Volumes: clone(page)}, nil
	})
}

func (c *Cloud) DeleteVolume(ctx context.Context, req *block.DeleteVolumeRequest) error {
	pre := errors.Join(zoned(req.Zone), required("VolumeID", req.VolumeID))
	_, err := run(ctx, c, "DeleteVolume", pre, req, func() (struct{}, error) {
		k := key{req.Zone, req.VolumeID}
		v, ok := c.volumes[k]
		if !ok {
			return struct{}{}, &scw.ResourceNotFoundError{Resource: "volume", ResourceID: req.VolumeID}
		}
		if v.obj.Status == block.VolumeStatusInUse || len(v.obj.References) > 0 {
			return struct{}{}, &scw.PreconditionFailedError{Precondition: "resource_still_in_use", HelpMessage: "detach the volume first"}
		}
		delete(c.volumes, k)
		return struct{}{}, nil
	})
	return err
}

func (c *Cloud) ListPublicCatalogProducts(ctx context.Context, req *productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest) (*productcatalog.ListPublicCatalogProductsResponse, error) {
	others := slices.ContainsFunc(req.ProductTypes, func(kind productcatalog.ListPublicCatalogProductsRequestProductType) bool {
		return kind != productcatalog.ListPublicCatalogProductsRequestProductTypeInstance
	})
	pre := errors.Join(
		onlyModeled("ListPublicCatalogProducts", req, "Page", "PageSize", "ProductTypes", "Zone"),
		unsupported("ListPublicCatalogProducts", filter{fmt.Sprintf("product_types %v", req.ProductTypes), others}),
	)
	return run(ctx, c, "ListPublicCatalogProducts", pre, req, func() (*productcatalog.ListPublicCatalogProductsResponse, error) {
		matched := slices.DeleteFunc(slices.Clone(c.products), func(p *productcatalog.PublicCatalogProduct) bool {
			elsewhere := req.Zone != nil && (p.Locality == nil || deref(p.Locality.Zone) != *req.Zone)
			return elsewhere || (len(req.ProductTypes) > 0 && (p.Properties == nil || p.Properties.Instance == nil))
		})
		page, err := window(matched, req.Page, req.PageSize, "page_size")
		if err != nil {
			return nil, err
		}
		return &productcatalog.ListPublicCatalogProductsResponse{TotalCount: uint64(len(matched)), Products: clone(page)}, nil
	})
}

func (c *Cloud) GetLocalImageByLabel(ctx context.Context, req *marketplace.GetLocalImageByLabelRequest) (*marketplace.LocalImage, error) {
	pre := unsupported("GetLocalImageByLabel",
		filter{"an empty zone", req.Zone == ""},
		filter{"an empty image label", req.ImageLabel == ""},
		filter{"type " + req.Type.String(), req.Type != marketplace.LocalImageTypeInstanceSbs},
	)
	return run(ctx, c, "GetLocalImageByLabel", pre, req, func() (*marketplace.LocalImage, error) {
		commercialType := strings.ToUpper(req.CommercialType)
		for _, img := range c.images {
			if img.Zone == req.Zone && img.Label == req.ImageLabel && img.Type == req.Type && img.IsCompatible(commercialType) {
				return clone(img), nil
			}
		}
		return nil, sdkerrors.New("couldn't find a local image for the given zone (%s) and commercial type (%s)", req.Zone, commercialType)
	})
}

func run[T any](ctx context.Context, c *Cloud, method string, pre error, req any, effect func() (T, error)) (T, error) {
	var zero T
	if pre != nil {
		return zero, wrap(method, pre)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return zero, wrap(method, err)
	}
	c.calls = append(c.calls, Call{Method: method, Req: clone(req)})
	if err, ok := c.failAt[len(c.calls)]; ok {
		delete(c.failAt, len(c.calls))
		return zero, wrap(method, err)
	}
	if queued := c.nextErr[method]; len(queued) > 0 {
		c.nextErr[method] = queued[1:]
		return zero, wrap(method, queued[0])
	}
	var lost error
	if queued := c.lose[method]; len(queued) > 0 {
		c.lose[method], lost = queued[1:], queued[0]
	}
	out, err := effect()
	if lost != nil {
		return zero, wrap(method, lost)
	}
	if err != nil {
		return zero, wrap(method, err)
	}
	return out, nil
}

func (c *Cloud) createServer(req *instance.CreateServerRequest) *instance.Server {
	now := c.now()
	id := c.nextID()
	s := &instance.Server{
		ID: id, Name: req.Name, CommercialType: req.CommercialType, Tags: slices.Clone(req.Tags),
		Zone: req.Zone, CreationDate: &now, ModificationDate: &now, Protected: req.Protected,
		DynamicIPRequired: req.DynamicIPRequired == nil || *req.DynamicIPRequired,
		Image:             &instance.Image{ID: *req.Image, Zone: req.Zone},
		Volumes:           map[string]*instance.VolumeServer{},
	}
	setState(s, instance.ServerStateStopped)
	if req.SecurityGroup != nil {
		s.SecurityGroup = &instance.SecurityGroupSummary{ID: *req.SecurityGroup}
	}
	if req.Project != nil {
		s.Project = *req.Project
	}
	for _, slot := range slices.Sorted(maps.Keys(req.Volumes)) {
		tmpl := req.Volumes[slot]
		name := *req.Image + "_sbs_volume_" + slot
		if tmpl.Name != nil {
			name = *tmpl.Name
		}
		v := &block.Volume{
			ID: c.nextID(), Name: name, Type: "sbs_5k", Size: deref(tmpl.Size), ProjectID: s.Project,
			CreatedAt: &now, UpdatedAt: &now, Status: block.VolumeStatusInUse, Zone: req.Zone,
			References: []*block.Reference{{ID: c.nextID(), ProductResourceType: "instance_server", ProductResourceID: id, CreatedAt: &now}},
		}
		c.volumes[key{req.Zone, v.ID}] = newEntry(c, v, &now)
		s.Volumes[slot] = &instance.VolumeServer{
			ID: v.ID, VolumeType: instance.VolumeServerVolumeTypeSbsVolume, State: new(instance.VolumeServerStateAvailable), Boot: deref(tmpl.Boot), Zone: req.Zone,
		}
	}
	c.servers[key{req.Zone, id}] = newEntry(c, s, &now)
	return s
}

func (c *Cloud) removeServer(k key, terminate bool) {
	s := c.servers[k].obj
	delete(c.servers, k)
	delete(c.userData, k)
	for _, attached := range s.Volumes {
		vk := key{k.zone, attached.ID}
		switch {
		case attached.VolumeType == instance.VolumeServerVolumeTypeSbsVolume:
			if v, ok := c.volumes[vk]; ok {
				v.obj.Status = block.VolumeStatusAvailable
				v.obj.References = nil
			}
		case terminate:
			delete(c.local, vk)
		default:
			if v, ok := c.local[vk]; ok {
				v.obj.Server = nil
			}
		}
	}
	for ik, ip := range c.ips {
		if ik.zone == k.zone && ip.obj.Server != nil && ip.obj.Server.ID == k.id {
			ip.obj.Server = nil
		}
	}
}

func (c *Cloud) server(k key) (*entry[*instance.Server], error) {
	s, ok := c.servers[k]
	if !ok {
		return nil, &scw.ResourceNotFoundError{Resource: "instance_server", ResourceID: k.id}
	}
	return s, nil
}

func (c *Cloud) nextID() string {
	c.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", c.seq)
}

func setState(s *instance.Server, state instance.ServerState) {
	s.State = state
	s.AllowedActions = slices.Clone(allowedActions[state])
}

func refusal(s *instance.Server, msg string) error {
	if _, transient := settled[s.State]; transient {
		return &scw.TransientStateError{Resource: "instance_server", ResourceID: s.ID, CurrentState: s.State.String()}
	}
	return badRequest(msg)
}

func newEntry[T any](c *Cloud, obj T, created *time.Time) *entry[T] {
	c.seq++
	e := &entry[T]{seq: c.seq, obj: obj}
	if created != nil {
		e.created = *created
	}
	return e
}

func inZone[T any](m map[key]*entry[T], zone scw.Zone, desc bool, keep func(T) bool) []T {
	var matched []*entry[T]
	for k, e := range m {
		if k.zone == zone && keep(e.obj) {
			matched = append(matched, e)
		}
	}
	slices.SortFunc(matched, func(a, b *entry[T]) int {
		order := cmp.Or(a.created.Compare(b.created), cmp.Compare(a.seq, b.seq))
		if desc {
			return -order
		}
		return order
	})
	out := make([]T, len(matched))
	for i, e := range matched {
		out[i] = e.obj
	}
	return out
}

func window[T any](items []T, page *int32, perPage *uint32, perPageName string) ([]T, error) {
	p, n := int32(1), uint32(defaultPerPage)
	if page != nil {
		p = *page
	}
	if perPage != nil {
		n = *perPage
	}
	if p < 1 {
		return nil, invalid("page", "must be 1 or more")
	}
	if n < 1 || n > maxPerPage {
		return nil, invalid(perPageName, fmt.Sprintf("must be between 1 and %d", maxPerPage))
	}
	start := int(p-1) * int(n)
	if start >= len(items) {
		return []T{}, nil
	}
	return items[start:min(start+int(n), len(items))], nil
}

func pageOfMap[T any](m map[string]T, page *int32, perPage *uint32) (out map[string]T, total uint32, err error) {
	names, err := window(slices.Sorted(maps.Keys(m)), page, perPage, "per_page")
	if err != nil {
		return nil, 0, err
	}
	out = make(map[string]T, len(names))
	for _, name := range names {
		out[name] = clone(m[name])
	}
	return out, count32(len(m)), nil
}

func count32(n int) uint32 {
	if n < 0 || n > math.MaxUint32 {
		panic(fmt.Sprintf("fake: count %d does not fit a uint32", n))
	}
	return uint32(n)
}

func anyTag(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, w := range want {
		if slices.Contains(have, w) {
			return true
		}
	}
	return false
}

func manyTags(tags []string) filter { return filter{"more than one tag in tags", len(tags) > 1} }

func checkVolumes(vols map[string]*instance.VolumeServerTemplate) error {
	const method = "CreateServer"
	var errs []error
	for _, slot := range slices.Sorted(maps.Keys(vols)) {
		v := vols[slot]
		if v == nil {
			errs = append(errs, unsupported(method, filter{"an empty volume " + slot, true}))
			continue
		}
		errs = append(errs, onlyModeled(method, v, "Boot", "Name", "Size", "VolumeType"), unsupported(method,
			filter{"volume type " + v.VolumeType.String(), v.VolumeType != instance.VolumeVolumeTypeSbsVolume},
			filter{"a volume without a size", v.Size == nil},
		))
	}
	return errors.Join(errs...)
}

func zoned(zone scw.Zone) error {
	return required("Zone", string(zone))
}

func required(field, value string) error {
	if value == "" {
		return sdkerrors.New("field %s cannot be empty in request", field)
	}
	return nil
}

func onlyModeled(method string, req any, modeled ...string) error {
	var others []filter
	for field, value := range reflect.ValueOf(req).Elem().Fields() {
		others = append(others, filter{field.Name, !value.IsZero() && !slices.Contains(modeled, field.Name)})
	}
	return unsupported(method, others...)
}

func unsupported(method string, filters ...filter) error {
	for _, f := range filters {
		if f.set {
			return fmt.Errorf("fake %s: %s is not modeled", method, f.name)
		}
	}
	return nil
}

func invalid(argument, help string) error {
	return &scw.InvalidArgumentsError{Details: []scw.InvalidArgumentsErrorDetail{{ArgumentName: argument, Reason: "constraint", HelpMessage: help}}}
}

func missingArguments(args ...filter) error {
	var details []scw.InvalidArgumentsErrorDetail
	for _, arg := range args {
		if arg.set {
			details = append(details, scw.InvalidArgumentsErrorDetail{ArgumentName: arg.name, Reason: "required", HelpMessage: "required key not provided"})
		}
	}
	if len(details) == 0 {
		return nil
	}
	return &scw.InvalidArgumentsError{Details: details}
}

func badRequest(msg string) error {
	return &scw.ResponseError{Message: msg, Type: "invalid_request_error", StatusCode: http.StatusBadRequest, Status: "400 Bad Request"}
}

func wrap(method string, err error) error {
	return fmt.Errorf("scaleway %s: %w", method, err)
}

func mustKnow(method string) {
	if !methodNames[method] {
		panic(fmt.Sprintf("fake: %q is not a method of scwapi.API", method))
	}
}

func mustError(hook string, err error) {
	if err == nil {
		panic("fake: " + hook + " needs a non-nil error; a nil error injects nothing")
	}
}

func mustPlant(what string, zone scw.Zone, id string) {
	if zone == "" || id == "" {
		panic("fake: " + what + " needs a zone and an ID")
	}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func clone[T any](in T) T {
	if out, ok := deepCopy(reflect.ValueOf(&in).Elem()).Interface().(T); ok {
		return out
	}
	return in
}

func deepCopy(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(deepCopy(v.Elem()))
		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(deepCopy(v.Elem()))
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			out.Index(i).Set(deepCopy(v.Index(i)))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			out.SetMapIndex(it.Key(), deepCopy(it.Value()))
		}
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := range v.NumField() {
			if out.Field(i).CanSet() {
				out.Field(i).Set(deepCopy(v.Field(i)))
			}
		}
		return out
	default:
		return v
	}
}
