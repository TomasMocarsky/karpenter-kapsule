package fake_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	block "github.com/scaleway/scaleway-sdk-go/api/block/v1"
	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	marketplace "github.com/scaleway/scaleway-sdk-go/api/marketplace/v2"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	sdkerrors "github.com/scaleway/scaleway-sdk-go/errors"
	"github.com/scaleway/scaleway-sdk-go/scw"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi/fake"
)

const (
	zone    = scw.ZoneFrPar1
	imageID = "11111111-2222-4333-8444-555555555555"
)

var _ scwapi.API = (*fake.Cloud)(nil)

var (
	epoch  = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	ctx    = context.Background()
)

func newCloud() *fake.Cloud {
	return fake.New(func() time.Time { return epoch })
}

func ptr[T any](v T) *T { return &v }

func createReq(z scw.Zone, name string, tags ...string) *instance.CreateServerRequest {
	size := 30 * scw.GB
	return &instance.CreateServerRequest{
		Zone:           z,
		Name:           name,
		CommercialType: "POP2-2C-8G",
		Image:          ptr(imageID),
		Tags:           tags,
		Volumes: map[string]*instance.VolumeServerTemplate{
			"0": {Name: ptr("root-" + name), Size: &size, VolumeType: instance.VolumeVolumeTypeSbsVolume},
		},
	}
}

func create(t *testing.T, c *fake.Cloud, z scw.Zone, name string, tags ...string) *instance.Server {
	t.Helper()
	resp, err := c.CreateServer(ctx, createReq(z, name, tags...))
	if err != nil {
		t.Fatalf("CreateServer %s: %v", name, err)
	}
	return resp.Server
}

func action(t *testing.T, c *fake.Cloud, s *instance.Server, a instance.ServerAction) {
	t.Helper()
	if _, err := c.ServerAction(ctx, &instance.ServerActionRequest{Zone: s.Zone, ServerID: s.ID, Action: a}); err != nil {
		t.Fatalf("%s %s: %v", a, s.Name, err)
	}
}

func boot(t *testing.T, c *fake.Cloud, s *instance.Server) {
	t.Helper()
	action(t, c, s, instance.ServerActionPoweron)
	c.Advance(s.Zone, s.ID)
}

func get(t *testing.T, c *fake.Cloud, s *instance.Server) *instance.Server {
	t.Helper()
	resp, err := c.GetServer(ctx, &instance.GetServerRequest{Zone: s.Zone, ServerID: s.ID})
	if err != nil {
		t.Fatalf("GetServer %s: %v", s.Name, err)
	}
	return resp.Server
}

func requireNotFound(t *testing.T, err error, id string) {
	t.Helper()
	var nf *scw.ResourceNotFoundError
	if !errors.As(err, &nf) || nf.ResourceID != id {
		t.Fatalf("error = %v, want *scw.ResourceNotFoundError for %s", err, id)
	}
}

func requirePanic(t *testing.T, name, want string, call func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), want) {
			t.Fatalf("%s = %v, want a panic naming %q", name, r, want)
		}
	}()
	call()
}

func methods(c *fake.Cloud) []string {
	var out []string
	for _, call := range c.Calls() {
		out = append(out, call.Method)
	}
	return out
}

func TestServerLifecycle(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1", "team=platform")
	if !uuidRE.MatchString(s.ID) || s.State != instance.ServerStateStopped || s.Name != "nc-1" || s.CommercialType != "POP2-2C-8G" || s.Zone != zone {
		t.Fatalf("created server = %+v, want a stopped nc-1 POP2-2C-8G in %s with a UUID", s, zone)
	}
	if !reflect.DeepEqual(s.Tags, []string{"team=platform"}) || s.CreationDate == nil || !s.CreationDate.Equal(epoch) || s.Image == nil || s.Image.ID != imageID {
		t.Fatalf("created server tags %v, created %v, image %+v", s.Tags, s.CreationDate, s.Image)
	}
	vols := c.Volumes(zone)
	if len(vols) != 1 || vols[0].Name != "root-nc-1" || vols[0].Size != 30*scw.GB || vols[0].Status != block.VolumeStatusInUse {
		t.Fatalf("block volumes = %+v, want one 30 GB root-nc-1 in use", vols)
	}
	root := &instance.VolumeServer{ID: vols[0].ID, VolumeType: instance.VolumeServerVolumeTypeSbsVolume, State: ptr(instance.VolumeServerStateAvailable), Zone: zone}
	for view, got := range map[string]*instance.Server{"CreateServer": s, "GetServer": get(t, c, s)} {
		if !reflect.DeepEqual(got.Volumes, map[string]*instance.VolumeServer{"0": root}) {
			t.Fatalf("%s volume 0 = %+v, want only what the API records for an sbs volume: %+v", view, got.Volumes["0"], root)
		}
	}
	if err := c.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: s.ID, Key: "cloud-init", Content: strings.NewReader("#cloud-config\n")}); err != nil {
		t.Fatalf("SetServerUserData: %v", err)
	}
	if data, ok := c.UserData(zone, s.ID, "cloud-init"); !ok || string(data) != "#cloud-config\n" {
		t.Fatalf("user data = %q, %v", data, ok)
	}
	action(t, c, s, instance.ServerActionPoweron)
	if got := get(t, c, s); got.State != instance.ServerStateStarting {
		t.Fatalf("state after poweron = %s, want starting", got.State)
	}
	c.Advance(zone, s.ID)
	if got := get(t, c, s); got.State != instance.ServerStateRunning {
		t.Fatalf("state after the boot finished = %s, want running", got.State)
	}
	list, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone})
	if err != nil || list.TotalCount != 1 || len(list.Servers) != 1 || list.Servers[0].ID != s.ID {
		t.Fatalf("ListServers = %+v, %v", list, err)
	}
	action(t, c, s, instance.ServerActionTerminate)
	if got := get(t, c, s); got.State != instance.ServerStateStopping || len(got.AllowedActions) != 0 {
		t.Fatalf("server after terminate = %s allowing %v, want stopping and no action", got.State, got.AllowedActions)
	}
	var transient *scw.TransientStateError
	_, err = c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: s.ID, Action: instance.ServerActionTerminate})
	if !errors.As(err, &transient) {
		t.Fatalf("a second terminate = %v, want a transient state error", err)
	}
	var inUse *scw.PreconditionFailedError
	err = c.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone, VolumeID: root.ID})
	if !errors.As(err, &inUse) {
		t.Fatalf("DeleteVolume while the server is terminating = %v, want the volume still in use", err)
	}
	c.Advance(zone, s.ID)
	_, err = c.GetServer(ctx, &instance.GetServerRequest{Zone: zone, ServerID: s.ID})
	requireNotFound(t, err, s.ID)
	if _, ok := c.UserData(zone, s.ID, "cloud-init"); ok || len(c.Servers(zone)) != 0 {
		t.Fatalf("terminate left user data or servers %+v", c.Servers(zone))
	}
	vols = c.Volumes(zone)
	if len(vols) != 1 || vols[0].ID != root.ID || vols[0].Status != block.VolumeStatusAvailable || len(vols[0].References) != 0 {
		t.Fatalf("volumes after terminate = %+v, want the sbs root kept, available and detached", vols)
	}
}

type planted struct {
	server, root, lssd, scratch string
}

func plant(c *fake.Cloud, n int, state instance.ServerState) planted {
	p := planted{
		server:  fmt.Sprintf("00000000-0000-4000-8000-1000000000%02d", n),
		root:    fmt.Sprintf("00000000-0000-4000-8000-2000000000%02d", n),
		lssd:    fmt.Sprintf("00000000-0000-4000-8000-3000000000%02d", n),
		scratch: fmt.Sprintf("00000000-0000-4000-8000-4000000000%02d", n),
	}
	c.AddVolume(&block.Volume{
		ID: p.root, Zone: zone, Name: "root", Status: block.VolumeStatusInUse,
		References: []*block.Reference{{ProductResourceType: "instance_server", ProductResourceID: p.server}},
	})
	c.AddServer(&instance.Server{ID: p.server, Name: fmt.Sprintf("planted-%d", n), Zone: zone, State: state, Volumes: map[string]*instance.VolumeServer{
		"0": {ID: p.root, VolumeType: instance.VolumeServerVolumeTypeSbsVolume, Boot: true, Zone: zone},
		"1": {ID: p.lssd, Name: ptr("local"), Size: ptr(20 * scw.GB), VolumeType: instance.VolumeServerVolumeTypeLSSD, Zone: zone},
		"2": {ID: p.scratch, VolumeType: instance.VolumeServerVolumeTypeScratch, Zone: zone},
	}})
	return p
}

func TestTerminateDeletesLocalVolumesAndDetachesBlockOnes(t *testing.T) {
	c := newCloud()
	terminated := plant(c, 1, instance.ServerStateRunning)
	deleted := plant(c, 2, instance.ServerStateStopped)
	local := c.LocalVolumes(zone)
	if len(local) != 4 {
		t.Fatalf("planted %d local volumes, want 4", len(local))
	}
	for _, v := range local {
		if v.Server == nil || (v.Server.ID != terminated.server && v.Server.ID != deleted.server) {
			t.Fatalf("planted local volume %+v is not attached to its server", v)
		}
	}
	action(t, c, &instance.Server{Zone: zone, ID: terminated.server, Name: "planted-1"}, instance.ServerActionTerminate)
	if len(c.LocalVolumes(zone)) != 4 || c.Volumes(zone)[0].Status != block.VolumeStatusInUse {
		t.Fatal("terminate touched a volume before the server was gone")
	}
	c.Advance(zone, terminated.server)
	if err := c.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone, ServerID: deleted.server}); err != nil {
		t.Fatalf("DeleteServer: %v", err)
	}
	blocks := c.Volumes(zone)
	if len(blocks) != 2 {
		t.Fatalf("block volumes after terminate and delete = %+v, want both roots kept", blocks)
	}
	for _, v := range blocks {
		if v.Status != block.VolumeStatusAvailable || len(v.References) != 0 {
			t.Fatalf("block volume %s = %s with %d references, want available and detached", v.ID, v.Status, len(v.References))
		}
	}
	var ids []string
	for _, v := range c.LocalVolumes(zone) {
		ids = append(ids, v.ID)
		if v.Server != nil || v.State != instance.VolumeStateAvailable {
			t.Fatalf("local volume %s = %s on %+v, want available and detached", v.ID, v.State, v.Server)
		}
	}
	slices.Sort(ids)
	if want := []string{deleted.lssd, deleted.scratch}; !slices.Equal(ids, want) {
		t.Fatalf("local volumes left = %v, want only the deleted server's %v", ids, want)
	}
}

func TestZonesAreIsolated(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	_, err := c.GetServer(ctx, &instance.GetServerRequest{Zone: scw.ZoneNlAms1, ServerID: s.ID})
	requireNotFound(t, err, s.ID)
	list, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: scw.ZoneNlAms1})
	if err != nil || list.TotalCount != 0 || len(list.Servers) != 0 {
		t.Fatalf("ListServers in another zone = %+v, %v", list, err)
	}
	if len(c.Servers(scw.ZoneNlAms1)) != 0 || len(c.Volumes(scw.ZoneNlAms1)) != 0 || len(c.Servers(zone)) != 1 {
		t.Fatal("a server leaked across zones")
	}
}

func TestCallsAreRecordedInOrderAsCopies(t *testing.T) {
	c := newCloud()
	req := createReq(zone, "nc-1", "team=platform")
	resp, err := c.CreateServer(ctx, req)
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	id := resp.Server.ID
	if err := c.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: id, Key: "cloud-init", Content: strings.NewReader("#cloud-config\n")}); err != nil {
		t.Fatalf("SetServerUserData: %v", err)
	}
	action(t, c, resp.Server, instance.ServerActionPoweron)
	req.Name, req.Tags[0], *req.Image = "changed", "changed=1", "changed"
	if got, want := methods(c), []string{"CreateServer", "SetServerUserData", "ServerAction"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}
	logged, ok := c.CalledWith("CreateServer")[0].(*instance.CreateServerRequest)
	if !ok || logged.Name != "nc-1" || logged.Tags[0] != "team=platform" || *logged.Image != imageID {
		t.Fatalf("logged CreateServer request changed with the caller's copy: %+v", logged)
	}
	logged.Name = "mutated"
	if again, same := c.CalledWith("CreateServer")[0].(*instance.CreateServerRequest); !same || again.Name != "nc-1" {
		t.Fatalf("the log handed out its own copy: %+v", again)
	}
	ud, ok2 := c.CalledWith("SetServerUserData")[0].(*instance.SetServerUserDataRequest)
	if !ok2 {
		t.Fatal("logged SetServerUserData request has the wrong type")
	}
	if data, err := io.ReadAll(ud.Content); err != nil || string(data) != "#cloud-config\n" {
		t.Fatalf("logged user data = %q, %v", data, err)
	}
	if a, isAction := c.CalledWith("ServerAction")[0].(*instance.ServerActionRequest); !isAction || a.Action != instance.ServerActionPoweron || a.ServerID != id {
		t.Fatalf("logged action = %+v", a)
	}
}

func TestNextErrorFailsOnlyTheNextCallOfThatMethod(t *testing.T) {
	c := newCloud()
	busy := &scw.TransientStateError{Resource: "instance_server", CurrentState: "starting"}
	c.NextError("SetServerUserData", busy)
	s := create(t, c, zone, "nc-1")
	put := &instance.SetServerUserDataRequest{Zone: zone, ServerID: s.ID, Key: "cloud-init", Content: strings.NewReader("x")}
	err := c.SetServerUserData(ctx, put)
	var transient *scw.TransientStateError
	if !errors.As(err, &transient) || !strings.Contains(err.Error(), "SetServerUserData") {
		t.Fatalf("first SetServerUserData = %v, want the injected error naming the call", err)
	}
	if _, ok := c.UserData(zone, s.ID, "cloud-init"); ok {
		t.Fatal("a failed call stored user data")
	}
	put.Content = strings.NewReader("x")
	if err := c.SetServerUserData(ctx, put); err != nil {
		t.Fatalf("second SetServerUserData = %v, want success", err)
	}
	if got, want := methods(c), []string{"CreateServer", "SetServerUserData", "SetServerUserData"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}
}

func TestFailCallFailsTheNthCall(t *testing.T) {
	c := newCloud()
	c.FailCall(2, &scw.QuotasExceededError{Details: []scw.QuotasExceededErrorDetail{{Resource: "instances_pop2", Quota: 1, Current: 1}}})
	create(t, c, zone, "nc-1")
	_, err := c.CreateServer(ctx, createReq(zone, "nc-2"))
	var quota *scw.QuotasExceededError
	if !errors.As(err, &quota) {
		t.Fatalf("second call = %v, want the quota error", err)
	}
	if n := len(c.Servers(zone)); n != 1 {
		t.Fatalf("a failed call created a server: %d servers", n)
	}
	create(t, c, zone, "nc-3")
	if n := len(c.Servers(zone)); n != 2 {
		t.Fatalf("%d servers after the third call, want 2", n)
	}
}

func TestLoseAnswerKeepsTheEffectAndTimesOut(t *testing.T) {
	c := newCloud()
	c.LoseAnswer("CreateServer", fake.ErrLostAnswer)
	resp, err := c.CreateServer(ctx, createReq(zone, "nc-1"))
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, fake.ErrLostAnswer) || resp != nil {
		t.Fatalf("lost CreateServer = %+v, %v, want nil and a timeout", resp, err)
	}
	servers := c.Servers(zone)
	if len(servers) != 1 || servers[0].Name != "nc-1" || len(c.Volumes(zone)) != 1 {
		t.Fatalf("the lost call did not store its server: %+v", servers)
	}
	create(t, c, zone, "nc-2")
}

func TestLoseAnswerReturnsTheChosenError(t *testing.T) {
	c := newCloud()
	unavailable := &scw.ResponseError{Message: "upstream timed out", StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable"}
	c.LoseAnswer("CreateServer", unavailable)
	resp, err := c.CreateServer(ctx, createReq(zone, "nc-1"))
	var got *scw.ResponseError
	if !errors.As(err, &got) || got.StatusCode != http.StatusServiceUnavailable || resp != nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CreateServer answered 503 = %+v, %v; want nil and the 503 only", resp, err)
	}
	servers := c.Servers(zone)
	if len(servers) != 1 {
		t.Fatalf("the 503 dropped the effect: %d servers, want 1", len(servers))
	}
	tooMany := &scw.ResponseError{Message: "rate limited", StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests"}
	c.LoseAnswer("ServerAction", tooMany)
	_, err = c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: servers[0].ID, Action: instance.ServerActionPoweron})
	if !errors.As(err, &got) || got.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("poweron answered 429 = %v, want the 429", err)
	}
	if s := get(t, c, servers[0]); s.State != instance.ServerStateStarting {
		t.Fatalf("the 429 dropped the poweron: state %s", s.State)
	}
	create(t, c, zone, "nc-2")
}

func TestInjectingANilErrorPanics(t *testing.T) {
	for name, inject := range map[string]func(*fake.Cloud){
		"NextError":  func(c *fake.Cloud) { c.NextError("CreateServer", nil) },
		"FailCall":   func(c *fake.Cloud) { c.FailCall(1, nil) },
		"LoseAnswer": func(c *fake.Cloud) { c.LoseAnswer("CreateServer", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCloud()
			requirePanic(t, name+" with a nil error", "nil error", func() { inject(c) })
			create(t, c, zone, "nc-1")
		})
	}
}

func TestCancelledContextChangesNothing(t *testing.T) {
	c := newCloud()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.CreateServer(canceled, createReq(zone, "nc-1")); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateServer on a canceled context = %v", err)
	}
	if _, err := c.ListServers(canceled, &instance.ListServersRequest{Zone: zone}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListServers on a canceled context = %v", err)
	}
	if len(c.Calls()) != 0 || len(c.Servers(zone)) != 0 {
		t.Fatal("a canceled call was recorded or took effect")
	}
}

func TestZonelessRequestIsRefused(t *testing.T) {
	c := newCloud()
	if _, err := c.CreateServer(ctx, createReq("", "nc-1")); err == nil {
		t.Fatal("CreateServer without a zone succeeded")
	}
	if _, err := c.ListServers(ctx, &instance.ListServersRequest{}); err == nil {
		t.Fatal("ListServers without a zone succeeded")
	}
	if len(c.Calls()) != 0 {
		t.Fatal("a zoneless request was recorded")
	}
}

func TestEmptyIDsAreRefusedBeforeTheCall(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	before := len(c.Calls())
	cases := []struct {
		want string
		call func() error
	}{
		{"field ServerID cannot be empty in request", func() error {
			return c.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, Key: "cloud-init", Content: strings.NewReader("x")})
		}},
		{"field Key cannot be empty in request", func() error {
			return c.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: s.ID, Content: strings.NewReader("x")})
		}},
		{"field Content cannot be nil in request", func() error {
			return c.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: s.ID, Key: "cloud-init"})
		}},
		{"field ServerID cannot be empty in request", func() error {
			_, err := c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, Action: instance.ServerActionPoweron})
			return err
		}},
		{"field ServerID cannot be empty in request", func() error {
			_, err := c.GetServer(ctx, &instance.GetServerRequest{Zone: zone})
			return err
		}},
		{"field ServerID cannot be empty in request", func() error {
			return c.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone})
		}},
		{"field ServerID cannot be empty in request", func() error {
			_, err := c.CreatePrivateNIC(ctx, &instance.CreatePrivateNICRequest{Zone: zone, PrivateNetworkID: imageID})
			return err
		}},
		{"field SecurityGroupID cannot be empty in request", func() error {
			_, err := c.GetSecurityGroup(ctx, &instance.GetSecurityGroupRequest{Zone: zone})
			return err
		}},
		{"field IP cannot be empty in request", func() error {
			return c.DeleteIP(ctx, &instance.DeleteIPRequest{Zone: zone})
		}},
		{"field VolumeID cannot be empty in request", func() error {
			return c.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone})
		}},
	}
	for i, tc := range cases {
		err := tc.call()
		var sdkErr *sdkerrors.Error
		var notFound *scw.ResourceNotFoundError
		if !errors.As(err, &sdkErr) || !strings.Contains(err.Error(), tc.want) || errors.As(err, &notFound) {
			t.Fatalf("case %d = %v, want the SDK's client-side refusal %q", i, err, tc.want)
		}
	}
	if n := len(c.Calls()) - before; n != 0 {
		t.Fatalf("%d refused requests were recorded as calls", n)
	}
}

func TestDynamicIPRequiredDefaultsToTrue(t *testing.T) {
	c := newCloud()
	for i, tc := range []struct {
		set  *bool
		want bool
	}{{nil, true}, {ptr(true), true}, {ptr(false), false}} {
		req := createReq(zone, fmt.Sprintf("nc-%d", i))
		req.DynamicIPRequired = tc.set
		resp, err := c.CreateServer(ctx, req)
		if err != nil {
			t.Fatalf("CreateServer: %v", err)
		}
		if resp.Server.DynamicIPRequired != tc.want || get(t, c, resp.Server).DynamicIPRequired != tc.want {
			t.Fatalf("dynamic_ip_required %v gave %v, want %v", tc.set, resp.Server.DynamicIPRequired, tc.want)
		}
	}
}

func TestAllowedActionsFollowTheState(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	idle := []instance.ServerAction{instance.ServerActionPoweron, instance.ServerActionBackup}
	if !slices.Equal(s.AllowedActions, idle) {
		t.Fatalf("created server allows %v, want %v", s.AllowedActions, idle)
	}
	steps := []struct {
		name    string
		step    func()
		state   instance.ServerState
		allowed []instance.ServerAction
	}{
		{"poweron", func() { action(t, c, s, instance.ServerActionPoweron) }, instance.ServerStateStarting, nil},
		{"boot finished", func() { c.Advance(zone, s.ID) }, instance.ServerStateRunning, []instance.ServerAction{
			instance.ServerActionPoweroff, instance.ServerActionTerminate, instance.ServerActionReboot, instance.ServerActionStopInPlace, instance.ServerActionBackup,
		}},
		{"poweroff", func() { action(t, c, s, instance.ServerActionPoweroff) }, instance.ServerStateStopping, nil},
		{"halt finished", func() { c.Advance(zone, s.ID) }, instance.ServerStateStopped, idle},
	}
	for _, st := range steps {
		st.step()
		got := get(t, c, s)
		listed, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone})
		if err != nil || len(listed.Servers) != 1 {
			t.Fatalf("ListServers after %s = %+v, %v", st.name, listed, err)
		}
		for _, view := range []*instance.Server{got, listed.Servers[0]} {
			if view.State != st.state || !slices.Equal(view.AllowedActions, st.allowed) {
				t.Fatalf("after %s: %s allowing %v, want %s allowing %v", st.name, view.State, view.AllowedActions, st.state, st.allowed)
			}
		}
	}
}

func TestActionsOutsideAllowedActionsAreRefused(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	try := func(a instance.ServerAction) error {
		_, err := c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: s.ID, Action: a})
		return err
	}
	var refused *scw.ResponseError
	var transient *scw.TransientStateError
	for _, a := range []instance.ServerAction{instance.ServerActionPoweroff, instance.ServerActionTerminate} {
		if err := try(a); !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s of a stopped server = %v, want a 400 response error", a, err)
		}
	}
	action(t, c, s, instance.ServerActionPoweron)
	for _, a := range []instance.ServerAction{instance.ServerActionPoweron, instance.ServerActionPoweroff, instance.ServerActionTerminate} {
		if err := try(a); !errors.As(err, &transient) || transient.CurrentState != "starting" || transient.ResourceID != s.ID {
			t.Fatalf("%s of a starting server = %v, want a transient state error", a, err)
		}
	}
	c.Advance(zone, s.ID)
	if err := try(instance.ServerActionPoweron); !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest {
		t.Fatalf("poweron of a running server = %v, want a 400 response error", err)
	}
	action(t, c, s, instance.ServerActionPoweroff)
	if err := try(instance.ServerActionTerminate); !errors.As(err, &transient) || transient.CurrentState != "stopping" {
		t.Fatalf("terminate of a stopping server = %v, want a transient state error", err)
	}
	if got := get(t, c, s); got.State != instance.ServerStateStopping || len(c.Servers(zone)) != 1 {
		t.Fatalf("refused actions changed the server: %s, %d servers", got.State, len(c.Servers(zone)))
	}
	if n := len(c.CalledWith("ServerAction")); n != 9 {
		t.Fatalf("%d ServerAction calls recorded, want 9: a refusal is an answer", n)
	}
	if err := try(instance.ServerActionReboot); err == nil || !strings.Contains(err.Error(), "reboot") {
		t.Fatalf("an unmodelled action = %v, want a refusal naming it", err)
	}
	_, err := c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: "00000000-0000-4000-8000-00000000ffff", Action: instance.ServerActionTerminate})
	requireNotFound(t, err, "00000000-0000-4000-8000-00000000ffff")
}

func TestAdvanceMovesOnlyATransientServer(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	requirePanic(t, "Advance of a stopped server", "Advance", func() { c.Advance(zone, s.ID) })
	requirePanic(t, "Advance of a missing server", "Advance", func() { c.Advance(zone, "00000000-0000-4000-8000-00000000ffff") })
	if len(c.Calls()) != 1 || get(t, c, s).State != instance.ServerStateStopped {
		t.Fatal("a refused Advance changed the fake")
	}
}

func TestProtectedServerRefusesTerminateAndDelete(t *testing.T) {
	c := newCloud()
	req := createReq(zone, "nc-1")
	req.Protected = true
	resp, err := c.CreateServer(ctx, req)
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	s := resp.Server
	boot(t, c, s)
	var refused *scw.ResponseError
	_, err = c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: s.ID, Action: instance.ServerActionTerminate})
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest || !strings.Contains(refused.Message, "protected") {
		t.Fatalf("terminate of a protected server = %v, want a 400 naming the protection", err)
	}
	action(t, c, s, instance.ServerActionPoweroff)
	c.Advance(zone, s.ID)
	err = c.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone, ServerID: s.ID})
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest || !strings.Contains(refused.Message, "protected") {
		t.Fatalf("DeleteServer of a protected server = %v, want a 400 naming the protection", err)
	}
	vols := c.Volumes(zone)
	if len(c.Servers(zone)) != 1 || len(vols) != 1 || vols[0].Status != block.VolumeStatusInUse {
		t.Fatalf("a protected server lost itself or its volume: %d servers, volumes %+v", len(c.Servers(zone)), vols)
	}
}

func TestListServersPages(t *testing.T) {
	c := newCloud()
	for i := range 120 {
		create(t, c, zone, fmt.Sprintf("nc-%03d", i))
	}
	create(t, c, scw.ZoneNlAms1, "elsewhere")
	seen := map[string]bool{}
	for page, want := range map[int32]int{1: 50, 2: 50, 3: 20, 4: 0} {
		resp, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone, Page: ptr(page), PerPage: ptr(uint32(50))})
		if err != nil || resp.TotalCount != 120 || len(resp.Servers) != want {
			t.Fatalf("page %d = %d of %d, %v; want %d of 120", page, len(resp.Servers), resp.TotalCount, err, want)
		}
		for _, s := range resp.Servers {
			if seen[s.ID] {
				t.Fatalf("server %s on two pages", s.Name)
			}
			seen[s.ID] = true
		}
	}
	if len(seen) != 120 {
		t.Fatalf("pages returned %d servers, want 120", len(seen))
	}
	first, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone})
	if err != nil {
		t.Fatalf("default page: %v", err)
	}
	if len(first.Servers) != 50 || first.Servers[0].Name != "nc-119" || first.Servers[49].Name != "nc-070" {
		t.Fatalf("default page = %d servers, want 50 newest first from nc-119", len(first.Servers))
	}
	for _, bad := range []*instance.ListServersRequest{
		{Zone: zone, PerPage: ptr(uint32(101))},
		{Zone: zone, PerPage: ptr(uint32(0))},
		{Zone: zone, Page: ptr(int32(0))},
	} {
		_, err := c.ListServers(ctx, bad)
		var invalid *scw.InvalidArgumentsError
		if !errors.As(err, &invalid) {
			t.Fatalf("ListServers page %v per page %v = %v, want invalid arguments", bad.Page, bad.PerPage, err)
		}
	}
}

func TestTagFiltersMatchWholeTags(t *testing.T) {
	c := newCloud()
	a := create(t, c, zone, "a", "cluster=a", "team=x")
	create(t, c, zone, "b", "cluster=b")
	create(t, c, zone, "c", "cluster=a-other", "xcluster=a")
	create(t, c, zone, "d")
	names := func(tags ...string) []string {
		resp, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone, Tags: tags, Order: instance.ListServersRequestOrderCreationDateAsc})
		if err != nil {
			t.Fatalf("ListServers %v: %v", tags, err)
		}
		var out []string
		for _, s := range resp.Servers {
			out = append(out, s.Name)
		}
		return out
	}
	if got := names("cluster=a"); !reflect.DeepEqual(got, []string{a.Name}) {
		t.Fatalf("tag cluster=a matched %v", got)
	}
	if got := names("cluster"); len(got) != 0 {
		t.Fatalf("tag cluster matched %v", got)
	}
	c.AddIP(&instance.IP{ID: "11111111-1111-4111-8111-111111111111", Zone: zone, Tags: []string{"cluster=a"}})
	c.AddIP(&instance.IP{ID: "22222222-2222-4222-8222-222222222222", Zone: zone, Tags: []string{"cluster=a-other"}})
	ips, err := c.ListIPs(ctx, &instance.ListIPsRequest{Zone: zone, Tags: []string{"cluster=a"}})
	if err != nil || ips.TotalCount != 1 || ips.IPs[0].ID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("ListIPs cluster=a = %+v, %v", ips, err)
	}
	c.AddVolume(&block.Volume{ID: "33333333-3333-4333-8333-333333333333", Zone: zone, Name: "loose", Status: block.VolumeStatusAvailable, Tags: []string{"cluster=a"}})
	c.AddVolume(&block.Volume{ID: "44444444-4444-4444-8444-444444444444", Zone: zone, Name: "other", Status: block.VolumeStatusAvailable, Tags: []string{"cluster=b"}})
	vols, err := c.ListVolumes(ctx, &block.ListVolumesRequest{Zone: zone, Tags: []string{"cluster=a"}})
	if err != nil || vols.TotalCount != 1 || vols.Volumes[0].Name != "loose" {
		t.Fatalf("ListVolumes cluster=a = %+v, %v", vols, err)
	}
	either, err := c.ListVolumes(ctx, &block.ListVolumesRequest{Zone: zone, Tags: []string{"cluster=a", "cluster=b"}})
	if err != nil || either.TotalCount != 2 {
		t.Fatalf("ListVolumes with one or more of cluster=a, cluster=b = %+v, %v; want both", either, err)
	}
}

func TestMultiTagFiltersAreRefusedUntilMeasured(t *testing.T) {
	c := newCloud()
	create(t, c, zone, "a", "cluster=a", "team=x")
	before := len(c.Calls())
	two := []string{"cluster=a", "team=x"}
	if _, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone, Tags: two}); err == nil || !strings.Contains(err.Error(), "more than one tag") {
		t.Fatalf("ListServers with two tags = %v, want a refusal", err)
	}
	if _, err := c.ListIPs(ctx, &instance.ListIPsRequest{Zone: zone, Tags: two}); err == nil || !strings.Contains(err.Error(), "more than one tag") {
		t.Fatalf("ListIPs with two tags = %v, want a refusal", err)
	}
	if n := len(c.Calls()) - before; n != 0 {
		t.Fatalf("%d refused multi-tag requests were recorded", n)
	}
}

func refuseEach[T any](t *testing.T, c *fake.Cloud, call func(*T) error, base func() *T, set map[string]func(*T)) {
	t.Helper()
	for field, change := range set {
		req := base()
		change(req)
		if err := call(req); err == nil || !strings.Contains(err.Error(), field+" is not modeled") {
			t.Errorf("%T with %s = %v, want a refusal naming the field", req, field, err)
		}
	}
	if n := len(c.Calls()); n != 0 {
		t.Errorf("%d refused %T were recorded", n, base())
	}
}

func setByName[T any](field string, value any) func(*T) {
	return func(req *T) { reflect.ValueOf(req).Elem().FieldByName(field).Set(reflect.ValueOf(value)) }
}

func TestUnmodelledFiltersAreRefused(t *testing.T) {
	c := newCloud()
	createServer := func(req *instance.CreateServerRequest) error {
		_, err := c.CreateServer(ctx, req)
		return err
	}
	base := func() *instance.CreateServerRequest { return createReq(zone, "nc-1") }
	refuseEach(t, c, createServer, base, map[string]func(*instance.CreateServerRequest){
		"RoutedIPEnabled":                 setByName[instance.CreateServerRequest]("RoutedIPEnabled", ptr(true)),
		"EnableIPv6":                      setByName[instance.CreateServerRequest]("EnableIPv6", ptr(false)),
		"PublicIP":                        setByName[instance.CreateServerRequest]("PublicIP", ptr(imageID)),
		"PublicIPs":                       func(r *instance.CreateServerRequest) { r.PublicIPs = &[]string{imageID} },
		"BootType":                        func(r *instance.CreateServerRequest) { r.BootType = ptr(instance.BootTypeLocal) },
		"Organization":                    setByName[instance.CreateServerRequest]("Organization", ptr(imageID)),
		"PlacementGroup":                  func(r *instance.CreateServerRequest) { r.PlacementGroup = ptr(imageID) },
		"AdminPasswordEncryptionSSHKeyID": func(r *instance.CreateServerRequest) { r.AdminPasswordEncryptionSSHKeyID = ptr(imageID) },
	})
	refuseEach(t, c, createServer, base, map[string]func(*instance.CreateServerRequest){
		"ID":           func(r *instance.CreateServerRequest) { r.Volumes["0"].ID = ptr(imageID) },
		"BaseSnapshot": func(r *instance.CreateServerRequest) { r.Volumes["0"].BaseSnapshot = ptr(imageID) },
		"Organization": func(r *instance.CreateServerRequest) { r.Volumes["0"].Organization = ptr(imageID) },
		"Project":      func(r *instance.CreateServerRequest) { r.Volumes["0"].Project = ptr(imageID) },
	})
	refuseEach(t, c, func(req *instance.ServerActionRequest) error {
		_, err := c.ServerAction(ctx, req)
		return err
	}, func() *instance.ServerActionRequest {
		return &instance.ServerActionRequest{Zone: zone, ServerID: imageID, Action: instance.ServerActionPoweron}
	}, map[string]func(*instance.ServerActionRequest){
		"Name": func(r *instance.ServerActionRequest) { r.Name = ptr("backup") },
		"Volumes": func(r *instance.ServerActionRequest) {
			r.Volumes = map[string]*instance.ServerActionRequestVolumeBackupTemplate{imageID: {}}
		},
		"DisableIPv6": func(r *instance.ServerActionRequest) { r.DisableIPv6 = ptr(true) },
	})
	refuseEach(t, c, func(req *instance.CreatePrivateNICRequest) error {
		_, err := c.CreatePrivateNIC(ctx, req)
		return err
	}, func() *instance.CreatePrivateNICRequest {
		return &instance.CreatePrivateNICRequest{Zone: zone, ServerID: imageID, PrivateNetworkID: imageID}
	}, map[string]func(*instance.CreatePrivateNICRequest){
		"IPIDs":     setByName[instance.CreatePrivateNICRequest]("IPIDs", &[]string{imageID}),
		"IpamIPIDs": func(r *instance.CreatePrivateNICRequest) { r.IpamIPIDs = []string{imageID} },
	})
	refuseEach(t, c, func(req *instance.ListServersRequest) error {
		_, err := c.ListServers(ctx, req)
		return err
	}, func() *instance.ListServersRequest { return &instance.ListServersRequest{Zone: zone} }, map[string]func(*instance.ListServersRequest){
		"Organization":         func(r *instance.ListServersRequest) { r.Organization = ptr("o") },
		"Project":              func(r *instance.ListServersRequest) { r.Project = ptr("p") },
		"WithoutIP":            func(r *instance.ListServersRequest) { r.WithoutIP = ptr(true) },
		"WithIP":               func(r *instance.ListServersRequest) { r.WithIP = ptr(net.IPv4(10, 0, 0, 1)) },
		"CommercialType":       func(r *instance.ListServersRequest) { r.CommercialType = ptr("DEV1-S") },
		"State":                func(r *instance.ListServersRequest) { r.State = ptr(instance.ServerStateRunning) },
		"PrivateNetwork":       func(r *instance.ListServersRequest) { r.PrivateNetwork = ptr(imageID) },
		"PrivateNetworks":      func(r *instance.ListServersRequest) { r.PrivateNetworks = []string{imageID} },
		"PrivateNicMacAddress": func(r *instance.ListServersRequest) { r.PrivateNicMacAddress = ptr("de:00:00:00:00:01") },
		"Servers":              func(r *instance.ListServersRequest) { r.Servers = []string{imageID} },
	})
	refuseEach(t, c, func(req *instance.ListIPsRequest) error {
		_, err := c.ListIPs(ctx, req)
		return err
	}, func() *instance.ListIPsRequest { return &instance.ListIPsRequest{Zone: zone} }, map[string]func(*instance.ListIPsRequest){
		"Project":      func(r *instance.ListIPsRequest) { r.Project = ptr("p") },
		"Organization": func(r *instance.ListIPsRequest) { r.Organization = ptr("o") },
		"Name":         func(r *instance.ListIPsRequest) { r.Name = ptr("n") },
		"Type":         func(r *instance.ListIPsRequest) { r.Type = ptr("routed_ipv4") },
		"Detached":     func(r *instance.ListIPsRequest) { r.Detached = ptr(true) },
	})
	refuseEach(t, c, func(req *block.ListVolumesRequest) error {
		_, err := c.ListVolumes(ctx, req)
		return err
	}, func() *block.ListVolumesRequest { return &block.ListVolumesRequest{Zone: zone} }, map[string]func(*block.ListVolumesRequest){
		"ProjectID":         func(r *block.ListVolumesRequest) { r.ProjectID = ptr("p") },
		"OrganizationID":    func(r *block.ListVolumesRequest) { r.OrganizationID = ptr("o") },
		"ProductResourceID": func(r *block.ListVolumesRequest) { r.ProductResourceID = ptr(imageID) },
		"IncludeDeleted":    func(r *block.ListVolumesRequest) { r.IncludeDeleted = true },
		"VolumeType":        func(r *block.ListVolumesRequest) { r.VolumeType = ptr("sbs_15k") },
		"VolumeIDs":         func(r *block.ListVolumesRequest) { r.VolumeIDs = []string{imageID} },
	})
	type productsRequest = productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest
	refuseEach(t, c, func(req *productsRequest) error {
		_, err := c.ListPublicCatalogProducts(ctx, req)
		return err
	}, func() *productsRequest { return &productsRequest{} }, map[string]func(*productsRequest){
		"Global":     func(r *productsRequest) { r.Global = ptr(true) },
		"Region":     func(r *productsRequest) { r.Region = ptr(scw.RegionFrPar) },
		"Datacenter": func(r *productsRequest) { r.Datacenter = ptr("par1") },
		"Status": func(r *productsRequest) {
			r.Status = []productcatalog.ListPublicCatalogProductsRequestStatus{productcatalog.ListPublicCatalogProductsRequestStatusUnknownStatus}
		},
		"APIIDs": func(r *productsRequest) { r.APIIDs = []string{imageID} },
	})
}

func TestCreateServerRefusesWhatTheAPIWouldNotDoAsAsked(t *testing.T) {
	c := newCloud()
	for name, tc := range map[string]struct {
		change func(*instance.CreateServerRequest)
		want   string
	}{
		"no volumes, which gives a local root": {func(r *instance.CreateServerRequest) { r.Volumes = nil }, "volume 0"},
		"no volume 0":                          {func(r *instance.CreateServerRequest) { r.Volumes["1"] = r.Volumes["0"]; delete(r.Volumes, "0") }, "volume 0"},
		"a nil volume":                         {func(r *instance.CreateServerRequest) { r.Volumes["1"] = nil }, "volume 1"},
		"an empty volume type, which the SDK sends as l_ssd": {func(r *instance.CreateServerRequest) { r.Volumes["0"].VolumeType = "" }, "l_ssd"},
		"a local volume":                  {func(r *instance.CreateServerRequest) { r.Volumes["0"].VolumeType = instance.VolumeVolumeTypeLSSD }, "l_ssd"},
		"no volume size":                  {func(r *instance.CreateServerRequest) { r.Volumes["0"].Size = nil }, "size"},
		"no name, which the SDK replaces": {func(r *instance.CreateServerRequest) { r.Name = "" }, "name"},
	} {
		req := createReq(zone, "nc-1")
		tc.change(req)
		if _, err := c.CreateServer(ctx, req); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "not modeled") {
			t.Errorf("CreateServer with %s = %v, want a refusal naming %q", name, err, tc.want)
		}
	}
	if len(c.Calls()) != 0 || len(c.Servers(zone)) != 0 {
		t.Fatalf("refused creates left %d calls and %d servers", len(c.Calls()), len(c.Servers(zone)))
	}
}

func TestMissingArgumentsAnswerTheRecorded400(t *testing.T) {
	missing := func(names ...string) []scw.InvalidArgumentsErrorDetail {
		var out []scw.InvalidArgumentsErrorDetail
		for _, name := range names {
			out = append(out, scw.InvalidArgumentsErrorDetail{ArgumentName: name, Reason: "required", HelpMessage: "required key not provided"})
		}
		return out
	}
	c := newCloud()
	for name, tc := range map[string]struct {
		change func(*instance.CreateServerRequest)
		want   []scw.InvalidArgumentsErrorDetail
	}{
		"type, image and volumes": {func(r *instance.CreateServerRequest) { r.CommercialType, r.Image, r.Volumes = "", nil, nil }, missing("commercial_type", "image", "volumes")},
		"type":                    {func(r *instance.CreateServerRequest) { r.CommercialType = "" }, missing("commercial_type")},
		"image":                   {func(r *instance.CreateServerRequest) { r.Image = nil }, missing("image")},
	} {
		req := createReq(zone, "nc-1")
		tc.change(req)
		_, err := c.CreateServer(ctx, req)
		var invalid *scw.InvalidArgumentsError
		if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Details, tc.want) {
			t.Errorf("CreateServer without %s = %v, want the recorded 400 %+v", name, err, tc.want)
		}
	}
	if n := len(c.CalledWith("CreateServer")); n != 3 || len(c.Servers(zone)) != 0 {
		t.Fatalf("%d calls and %d servers, want 3 answered calls and no server", n, len(c.Servers(zone)))
	}
	s := create(t, c, zone, "nc-1")
	_, err := c.CreatePrivateNIC(ctx, &instance.CreatePrivateNICRequest{Zone: zone, ServerID: s.ID})
	var invalid *scw.InvalidArgumentsError
	if !errors.As(err, &invalid) || !reflect.DeepEqual(invalid.Details, missing("private_network_id")) || len(get(t, c, s).PrivateNics) != 0 {
		t.Fatalf("CreatePrivateNIC without a network = %v, want a 400 naming private_network_id", err)
	}
}

func TestVolumesAnswerAsRecorded(t *testing.T) {
	c := newCloud()
	req := createReq(zone, "nc-1")
	req.Volumes["0"].Name = nil
	req.Volumes["1"] = &instance.VolumeServerTemplate{Name: ptr("boot"), Size: ptr(15 * scw.GB), VolumeType: instance.VolumeVolumeTypeSbsVolume, Boot: ptr(true)}
	resp, err := c.CreateServer(ctx, req)
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	if resp.Server.Volumes["0"].Boot || !resp.Server.Volumes["1"].Boot {
		t.Fatalf("boot of volumes 0 and 1 = %v, %v; want the template's own false, true", resp.Server.Volumes["0"].Boot, resp.Server.Volumes["1"].Boot)
	}
	names := map[string]string{}
	for _, v := range c.Volumes(zone) {
		names[v.ID] = v.Name
	}
	if got := names[resp.Server.Volumes["0"].ID]; got != imageID+"_sbs_volume_0" {
		t.Fatalf("a nameless volume is called %q, want it named after the image and its slot, as recorded", got)
	}
}

func TestEveryServerStateIsModelled(t *testing.T) {
	c := newCloud()
	for i, state := range instance.ServerState("").Values() {
		p := plant(c, i, state)
		var actions []string
		for _, a := range get(t, c, &instance.Server{Zone: zone, ID: p.server}).AllowedActions {
			actions = append(actions, a.String())
		}
		if state != instance.ServerStateLocked && state != instance.ServerStateStoppedInPlace {
			continue
		}
		if len(actions) != 0 {
			t.Errorf("a %s server allows %v, want nothing until it is measured", state, actions)
		}
		var refused *scw.ResponseError
		for _, a := range []instance.ServerAction{instance.ServerActionPoweron, instance.ServerActionPoweroff, instance.ServerActionTerminate} {
			if _, err := c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: p.server, Action: a}); !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest {
				t.Errorf("%s of a %s server = %v, want a 400", a, state, err)
			}
		}
		if err := c.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone, ServerID: p.server}); !errors.As(err, &refused) {
			t.Errorf("DeleteServer of a %s server = %v, want a 400", state, err)
		}
	}
	if n := len(c.Servers(zone)); n != 6 {
		t.Fatalf("%d servers planted, want one for each of the six states", n)
	}
	requirePanic(t, "AddServer in an unknown state", "not modeled", func() { plant(c, 9, "exploded") })
}

func TestThePrivateIPFilterIsHonoured(t *testing.T) {
	c := newCloud()
	for i, ip := range []*string{nil, ptr("10.0.0.1"), ptr("10.0.0.10")} {
		c.AddServer(&instance.Server{ID: fmt.Sprintf("00000000-0000-4000-8000-5000000000%02d", i), Name: fmt.Sprintf("ip-%d", i), Zone: zone, State: instance.ServerStateRunning, PrivateIP: ip})
	}
	for want, ip := range map[string]net.IP{"ip-1": net.IPv4(10, 0, 0, 1), "ip-2": net.IPv4(10, 0, 0, 10), "": net.IPv4(10, 0, 0, 2)} {
		req := &instance.ListServersRequest{Zone: zone}
		setByName[instance.ListServersRequest]("PrivateIP", &ip)(req)
		resp, err := c.ListServers(ctx, req)
		if err != nil {
			t.Fatalf("ListServers: %v", err)
		}
		var got []string
		for _, s := range resp.Servers {
			got = append(got, s.Name)
		}
		if strings.Join(got, ",") != want {
			t.Errorf("servers with private IP %s = %v, want %q", ip, got, want)
		}
	}
}

func TestPlantedBlockVolumesShowNoNameOrSize(t *testing.T) {
	for field, v := range map[string]*instance.VolumeServer{
		"Name": {ID: imageID, VolumeType: instance.VolumeServerVolumeTypeSbsVolume, Name: ptr("root")},
		"Size": {ID: imageID, VolumeType: instance.VolumeServerVolumeTypeSbsVolume, Size: ptr(20 * scw.GB)},
	} {
		requirePanic(t, "AddServer with an sbs volume carrying "+field, "sbs volume", func() {
			newCloud().AddServer(&instance.Server{ID: imageID, Zone: zone, State: instance.ServerStateRunning, Volumes: map[string]*instance.VolumeServer{"0": v}})
		})
	}
}

func TestProductFiltersNarrowTheCatalog(t *testing.T) {
	server := &productcatalog.PublicCatalogProductProperties{Instance: &productcatalog.PublicCatalogProductPropertiesInstance{}}
	c := newCloud()
	c.SetProducts([]*productcatalog.PublicCatalogProduct{
		{Sku: "here", Locality: &productcatalog.PublicCatalogProductLocality{Zone: ptr(zone)}, Properties: server},
		{Sku: "elsewhere", Locality: &productcatalog.PublicCatalogProductLocality{Zone: ptr(scw.ZoneNlAms1)}, Properties: server},
		{Sku: "regional", Locality: &productcatalog.PublicCatalogProductLocality{Region: ptr(scw.RegionFrPar)}, Properties: server},
		{Sku: "nowhere", Properties: server},
		{Sku: "volume", Locality: &productcatalog.PublicCatalogProductLocality{Zone: ptr(zone)}, Properties: &productcatalog.PublicCatalogProductProperties{BlockStorage: &productcatalog.PublicCatalogProductPropertiesBlockStorage{}}},
		{Sku: "untyped", Locality: &productcatalog.PublicCatalogProductLocality{Zone: ptr(zone)}},
	})
	servers := []productcatalog.ListPublicCatalogProductsRequestProductType{productcatalog.ListPublicCatalogProductsRequestProductTypeInstance}
	for _, tc := range []struct {
		req  productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest
		want string
	}{
		{productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{}, "here elsewhere regional nowhere volume untyped"},
		{productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{Zone: ptr(zone)}, "here volume untyped"},
		{productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{ProductTypes: servers}, "here elsewhere regional nowhere"},
		{productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{Zone: ptr(zone), ProductTypes: servers}, "here"},
	} {
		resp, err := c.ListPublicCatalogProducts(ctx, &tc.req)
		if err != nil {
			t.Fatalf("ListPublicCatalogProducts: %v", err)
		}
		var got []string
		for _, p := range resp.Products {
			got = append(got, p.Sku)
		}
		if strings.Join(got, " ") != tc.want || resp.TotalCount != uint64(len(got)) {
			t.Errorf("products for zone %v and types %v = %v of %d, want %s", tc.req.Zone, tc.req.ProductTypes, got, resp.TotalCount, tc.want)
		}
	}
	before := len(c.Calls())
	_, err := c.ListPublicCatalogProducts(ctx, &productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{ProductTypes: append(servers, productcatalog.ListPublicCatalogProductsRequestProductTypeBlockStorage)})
	if err == nil || !strings.Contains(err.Error(), "block_storage") || len(c.Calls()) != before {
		t.Fatalf("product type block_storage = %v, want a refusal", err)
	}
}

func TestReturnedObjectsAreCopies(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1", "team=platform")
	s.Name, s.Tags[0] = "mutated", "mutated=1"
	c.Servers(zone)[0].Name = "mutated"
	c.Volumes(zone)[0].Name = "mutated"
	get := &instance.GetServerRequest{Zone: zone, ServerID: s.ID}
	got, err := c.GetServer(ctx, get)
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	got.Server.Name, got.Server.Tags[0] = "mutated", "mutated=1"
	got.Server.AllowedActions[0] = instance.ServerActionTerminate
	listed, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone})
	if err != nil {
		t.Fatalf("ListServers: %v", err)
	}
	listed.Servers[0].Name = "mutated"
	again, err := c.GetServer(ctx, get)
	if err != nil || again.Server.Name != "nc-1" || again.Server.Tags[0] != "team=platform" || again.Server.AllowedActions[0] != instance.ServerActionPoweron || c.Volumes(zone)[0].Name != "root-nc-1" {
		t.Fatalf("a caller changed the fake through a returned object: %+v, %v", again, err)
	}
}

func TestDeleteServerNeedsAStoppedServerAndKeepsVolumes(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	del := &instance.DeleteServerRequest{Zone: zone, ServerID: s.ID}
	var refused *scw.ResponseError
	var transient *scw.TransientStateError
	action(t, c, s, instance.ServerActionPoweron)
	if err := c.DeleteServer(ctx, del); !errors.As(err, &transient) || len(c.Servers(zone)) != 1 {
		t.Fatalf("DeleteServer of a starting server = %v", err)
	}
	c.Advance(zone, s.ID)
	if err := c.DeleteServer(ctx, del); !errors.As(err, &refused) || len(c.Servers(zone)) != 1 {
		t.Fatalf("DeleteServer of a running server = %v", err)
	}
	action(t, c, s, instance.ServerActionPoweroff)
	if err := c.DeleteServer(ctx, del); !errors.As(err, &transient) || len(c.Servers(zone)) != 1 {
		t.Fatalf("DeleteServer of a stopping server = %v", err)
	}
	c.Advance(zone, s.ID)
	if err := c.DeleteServer(ctx, del); err != nil {
		t.Fatalf("DeleteServer of a stopped server: %v", err)
	}
	vols := c.Volumes(zone)
	if len(c.Servers(zone)) != 0 || len(vols) != 1 || vols[0].Status != block.VolumeStatusAvailable || len(vols[0].References) != 0 {
		t.Fatalf("after DeleteServer servers %d, volumes %+v; want the volume kept and detached", len(c.Servers(zone)), vols)
	}
	busy := create(t, c, zone, "nc-2")
	var inUse *scw.PreconditionFailedError
	if err := c.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone, VolumeID: busy.Volumes["0"].ID}); !errors.As(err, &inUse) {
		t.Fatalf("DeleteVolume of an attached volume = %v", err)
	}
	if err := c.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone, VolumeID: vols[0].ID}); err != nil {
		t.Fatalf("DeleteVolume of a detached volume: %v", err)
	}
	if n := len(c.Volumes(zone)); n != 1 {
		t.Fatalf("%d volumes left, want only the attached one", n)
	}
	requireNotFound(t, c.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone, VolumeID: vols[0].ID}), vols[0].ID)
	requireNotFound(t, c.DeleteServer(ctx, del), s.ID)
}

func TestSeededReadsAnswer(t *testing.T) {
	c := newCloud()
	sg := &instance.SecurityGroup{ID: "44444444-4444-4444-8444-444444444444", Name: "nodes", Zone: zone}
	c.AddSecurityGroup(sg)
	got, err := c.GetSecurityGroup(ctx, &instance.GetSecurityGroupRequest{Zone: zone, SecurityGroupID: sg.ID})
	if err != nil || !reflect.DeepEqual(got.SecurityGroup, sg) {
		t.Fatalf("GetSecurityGroup = %+v, %v", got, err)
	}
	_, err = c.GetSecurityGroup(ctx, &instance.GetSecurityGroupRequest{Zone: scw.ZoneNlAms1, SecurityGroupID: sg.ID})
	requireNotFound(t, err, sg.ID)
	types := map[string]*instance.ServerType{"POP2-2C-8G": {Ncpus: 2, RAM: 8 << 30}, "DEV1-S": {Ncpus: 2, RAM: 2 << 30}}
	c.SetServerTypes(zone, types)
	listed, err := c.ListServersTypes(ctx, &instance.ListServersTypesRequest{Zone: zone})
	if err != nil || listed.TotalCount != 2 || !reflect.DeepEqual(listed.Servers, types) {
		t.Fatalf("ListServersTypes = %+v, %v", listed, err)
	}
	avail := map[string]*instance.GetServerTypesAvailabilityResponseAvailability{"POP2-2C-8G": {Availability: instance.ServerTypesAvailabilityShortage}}
	c.SetAvailability(zone, avail)
	a, err := c.GetServerTypesAvailability(ctx, &instance.GetServerTypesAvailabilityRequest{Zone: zone})
	if err != nil || a.TotalCount != 1 || !reflect.DeepEqual(a.Servers, avail) {
		t.Fatalf("GetServerTypesAvailability = %+v, %v", a, err)
	}
	products := []*productcatalog.PublicCatalogProduct{{Sku: "/compute/pop2_2c_8g/run_par1", Product: "POP2-2C-8G"}}
	c.SetProducts(products)
	p, err := c.ListPublicCatalogProducts(ctx, &productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{})
	if err != nil || p.TotalCount != 1 || !reflect.DeepEqual(p.Products, products) {
		t.Fatalf("ListPublicCatalogProducts = %+v, %v", p, err)
	}
	ip := &instance.IP{ID: "55555555-5555-4555-8555-555555555555", Zone: zone}
	c.AddIP(ip)
	if err := c.DeleteIP(ctx, &instance.DeleteIPRequest{Zone: zone, IP: ip.ID}); err != nil || len(c.IPs(zone)) != 0 {
		t.Fatalf("DeleteIP = %v, %d left", err, len(c.IPs(zone)))
	}
	requireNotFound(t, c.DeleteIP(ctx, &instance.DeleteIPRequest{Zone: zone, IP: ip.ID}), ip.ID)
}

func TestCreateServerRefusesAnImageLabel(t *testing.T) {
	c := newCloud()
	for _, image := range []string{"ubuntu_noble", "../../servers", strings.Repeat("a", 10000), imageID + "\n", ""} {
		req := createReq(zone, "nc-1")
		req.Image = ptr(image)
		_, err := c.CreateServer(ctx, req)
		var label *scwapi.ImageNotUUIDError
		var notFound *scw.ResourceNotFoundError
		if !errors.As(err, &label) || errors.As(err, &notFound) {
			t.Fatalf("CreateServer with image %.20q = %v, want *scwapi.ImageNotUUIDError", image, err)
		}
	}
	upper := createReq(zone, "nc-upper")
	upper.Image = ptr(strings.ToUpper(imageID))
	if _, err := c.CreateServer(ctx, upper); err != nil {
		t.Fatalf("CreateServer with an upper-case UUID, which the SDK treats as a UUID: %v", err)
	}
	if got := methods(c); !reflect.DeepEqual(got, []string{"CreateServer"}) || len(c.Servers(zone)) != 1 {
		t.Fatalf("calls %v and %d servers, want only the UUID request", got, len(c.Servers(zone)))
	}
}

func TestLocalImagesResolveSeededLabels(t *testing.T) {
	c := newCloud()
	arm := &marketplace.LocalImage{ID: "66666666-6666-4666-8666-666666666666", Label: "ubuntu_noble", Zone: zone, Type: marketplace.LocalImageTypeInstanceSbs, Arch: "arm64", CompatibleCommercialTypes: []string{"COPARM1-2C-8G"}}
	x86 := &marketplace.LocalImage{ID: imageID, Label: "ubuntu_noble", Zone: zone, Type: marketplace.LocalImageTypeInstanceSbs, Arch: "x86_64", CompatibleCommercialTypes: []string{"DEV1-S", "POP2-2C-8G"}}
	elsewhere := &marketplace.LocalImage{ID: "77777777-7777-4777-8777-777777777777", Label: "ubuntu_noble", Zone: scw.ZoneNlAms1, Type: marketplace.LocalImageTypeInstanceSbs, CompatibleCommercialTypes: []string{"POP2-2C-8G"}}
	for _, img := range []*marketplace.LocalImage{arm, x86, elsewhere} {
		c.AddLocalImage(img)
	}
	resolve := func(z scw.Zone, commercialType, label string) (*marketplace.LocalImage, error) {
		return c.GetLocalImageByLabel(ctx, &marketplace.GetLocalImageByLabelRequest{Zone: z, CommercialType: commercialType, ImageLabel: label, Type: marketplace.LocalImageTypeInstanceSbs})
	}
	got, err := resolve(zone, "pop2-2c-8g", "ubuntu_noble")
	if err != nil || !reflect.DeepEqual(got, x86) {
		t.Fatalf("label ubuntu_noble for POP2-2C-8G in %s = %+v, %v; want %+v", zone, got, err, x86)
	}
	got.ID = "mutated"
	if again, err := resolve(zone, "POP2-2C-8G", "ubuntu_noble"); err != nil || again.ID != imageID {
		t.Fatalf("a caller changed the seeded image through a returned copy: %+v, %v", again, err)
	}
	if other, err := resolve(scw.ZoneNlAms1, "POP2-2C-8G", "ubuntu_noble"); err != nil || other.ID != elsewhere.ID {
		t.Fatalf("label in %s = %+v, %v", scw.ZoneNlAms1, other, err)
	}
	for _, miss := range []struct {
		zone           scw.Zone
		commercialType string
		label          string
	}{
		{zone, "POP2-2C-8G", "ubuntu_jammy"},
		{zone, "GP1-XS", "ubuntu_noble"},
		{scw.ZonePlWaw1, "POP2-2C-8G", "ubuntu_noble"},
		{zone, "POP2-2C-8G", "ubuntu_noble&zone=nl-ams-1"},
		{zone, "POP2-2C-8G", "ubuntu_nobl"},
	} {
		_, err := resolve(miss.zone, miss.commercialType, miss.label)
		var sdkErr *sdkerrors.Error
		if !errors.As(err, &sdkErr) || !strings.Contains(err.Error(), "couldn't find a local image") {
			t.Fatalf("label %q for %s in %s = %v, want the SDK's not-found refusal", miss.label, miss.commercialType, miss.zone, err)
		}
	}
	before := len(c.Calls())
	if _, err := c.GetLocalImageByLabel(ctx, &marketplace.GetLocalImageByLabelRequest{Zone: zone, CommercialType: "POP2-2C-8G", ImageLabel: "ubuntu_noble"}); err == nil || !strings.Contains(err.Error(), "type") {
		t.Fatalf("a lookup without type instance_sbs = %v, want a refusal", err)
	}
	if n := len(c.Calls()) - before; n != 0 {
		t.Fatalf("%d refused lookups were recorded", n)
	}
	if got := len(c.CalledWith("GetLocalImageByLabel")); got != 8 {
		t.Fatalf("%d label lookups recorded, want 8", got)
	}
}

func TestPrivateNICJoinsTheServer(t *testing.T) {
	c := newCloud()
	s := create(t, c, zone, "nc-1")
	resp, err := c.CreatePrivateNIC(ctx, &instance.CreatePrivateNICRequest{Zone: zone, ServerID: s.ID, PrivateNetworkID: "66666666-6666-4666-8666-666666666666"})
	if err != nil || resp.PrivateNic.ServerID != s.ID || !uuidRE.MatchString(resp.PrivateNic.ID) {
		t.Fatalf("CreatePrivateNIC = %+v, %v", resp, err)
	}
	got, err := c.GetServer(ctx, &instance.GetServerRequest{Zone: zone, ServerID: s.ID})
	if err != nil || len(got.Server.PrivateNics) != 1 || got.Server.PrivateNics[0].PrivateNetworkID != "66666666-6666-4666-8666-666666666666" {
		t.Fatalf("server NICs = %+v, %v", got, err)
	}
	_, err = c.CreatePrivateNIC(ctx, &instance.CreatePrivateNICRequest{Zone: zone, ServerID: "missing", PrivateNetworkID: "66666666-6666-4666-8666-666666666666"})
	requireNotFound(t, err, "missing")
}

func TestUnknownMethodNamesPanic(t *testing.T) {
	for name, inject := range map[string]func(*fake.Cloud){
		"NextError":  func(c *fake.Cloud) { c.NextError("CreateSever", errors.New("x")) },
		"LoseAnswer": func(c *fake.Cloud) { c.LoseAnswer("CreateSever", fake.ErrLostAnswer) },
		"CalledWith": func(c *fake.Cloud) { c.CalledWith("CreateSever") },
	} {
		t.Run(name, func(t *testing.T) {
			requirePanic(t, name+" with a misspelled method", "CreateSever", func() { inject(newCloud()) })
		})
	}
}

func churn(c *fake.Cloud, name string, terminate bool) error {
	resp, err := c.CreateServer(ctx, createReq(zone, name, "cluster=a"))
	if err != nil {
		return err
	}
	s := resp.Server
	listed, err := c.ListServers(ctx, &instance.ListServersRequest{Zone: zone, Tags: []string{"cluster=a"}})
	if err != nil {
		return err
	}
	if listed.TotalCount == 0 || len(c.Servers(zone)) == 0 || len(c.Volumes(zone)) == 0 || len(c.Calls()) == 0 {
		return fmt.Errorf("%s: its own server is not visible", name)
	}
	act := func(a instance.ServerAction) error {
		_, err := c.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: s.ID, Action: a})
		return err
	}
	if err := act(instance.ServerActionPoweron); err != nil {
		return err
	}
	c.Advance(zone, s.ID)
	stop := instance.ServerActionPoweroff
	if terminate {
		stop = instance.ServerActionTerminate
	}
	if err := act(stop); err != nil {
		return err
	}
	c.Advance(zone, s.ID)
	if terminate {
		return nil
	}
	return c.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone, ServerID: s.ID})
}

func TestConcurrentCallsAreSafe(t *testing.T) {
	const workers, rounds = 8, 6
	c := newCloud()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for r := range rounds {
				if err := churn(c, fmt.Sprintf("w%d-r%d", w, r), r%2 == 0); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if n := len(c.Servers(zone)); n != 0 {
		t.Fatalf("%d servers left after every worker deleted its own", n)
	}
	vols := c.Volumes(zone)
	if len(vols) != workers*rounds {
		t.Fatalf("%d volumes, want %d detached roots", len(vols), workers*rounds)
	}
	ids := map[string]bool{}
	for _, v := range vols {
		if ids[v.ID] || v.Status != block.VolumeStatusAvailable || len(v.References) != 0 {
			t.Fatalf("volume %s duplicated or still attached", v.ID)
		}
		ids[v.ID] = true
	}
	count := map[string]int{}
	for _, m := range methods(c) {
		count[m]++
	}
	n := workers * rounds
	want := map[string]int{"CreateServer": n, "ListServers": n, "ServerAction": 2 * n, "DeleteServer": n / 2}
	if !reflect.DeepEqual(count, want) {
		t.Fatalf("calls per method = %v, want %v", count, want)
	}
}
