package scwapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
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
)

const (
	sentinelAccess = "SCWSENTINELACCESS000"
	sentinelSecret = "00000000-5e17-4e1e-8000-5e171e5e5e5e"
	serverID       = "0b8c1b8e-3a6d-4f6e-9c1a-2d4e6f8a0b1c"
	imageID        = "11111111-2222-3333-4444-555555555555"
	zone           = scw.ZoneFrPar1
	localImages    = "/marketplace/v2/local-images"
	metadata       = "GET /metadata"
)

var _ scwapi.API = (*scwapi.Client)(nil)

type seen struct {
	method, path, query, token, contentType string
	body                                    []byte
}

func (s seen) line() string {
	return s.method + " " + s.path
}

type recorder struct {
	mu   sync.Mutex
	reqs []seen
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.reqs = append(r.reqs, seen{
		method:      req.Method,
		path:        req.URL.Path,
		query:       req.URL.RawQuery,
		token:       req.Header.Get("X-Auth-Token"),
		contentType: req.Header.Get("Content-Type"),
		body:        body,
	})
	r.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case req.Method == http.MethodDelete || strings.Contains(req.URL.Path, "/user_data/"):
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(req.URL.Path, "/servers/missing"):
		w.WriteHeader(http.StatusNotFound)
		reply(w, `{"type":"not_found","message":"resource is not found","resource":"instance_server","resource_id":"missing"}`)
	case req.URL.Path == "/metadata":
		reply(w, `{"platform":"scw","partition":"scw","domain":"scaleway.com"}`)
	case req.URL.Path == localImages:
		reply(w, `{"total_count":2,"local_images":[`+
			`{"id":"`+serverID+`","label":"ubuntu_noble","zone":"fr-par-1","type":"instance_sbs","compatible_commercial_types":["DEV1-S"]},`+
			`{"id":"`+imageID+`","label":"ubuntu_noble","zone":"fr-par-1","type":"instance_sbs","compatible_commercial_types":["POP2-2C-8G"]}]}`)
	case req.Method == http.MethodGet && req.URL.Path == "/instance/v1/zones/fr-par-1/servers":
		reply(w, `{"total_count":120,"servers":[{"id":"`+serverID+`","name":"nc-1"}]}`)
	default:
		reply(w, `{}`)
	}
}

func reply(w io.Writer, body string) {
	if _, err := io.WriteString(w, body); err != nil {
		panic(fmt.Sprintf("write test response: %v", err))
	}
}

func (r *recorder) raw() []seen {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seen(nil), r.reqs...)
}

func clientOf(t *testing.T, api http.Handler) *scwapi.Client {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	client, err := scw.NewClient(scw.WithAPIURL(srv.URL), scw.WithAuth(sentinelAccess, sentinelSecret), scw.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("scw client: %v", err)
	}
	return scwapi.New(client)
}

func newClient(t *testing.T) (*scwapi.Client, *recorder) {
	t.Helper()
	rec := &recorder{}
	return clientOf(t, rec), rec
}

type route struct {
	name   string
	call   func(context.Context, scwapi.API) error
	method string
	path   string
	then   []string
}

func routes() []route {
	return []route{
		{name: "CreateServer", method: http.MethodPost, path: "/instance/v1/zones/fr-par-1/servers", call: func(ctx context.Context, a scwapi.API) error {
			image := imageID
			_, err := a.CreateServer(ctx, &instance.CreateServerRequest{Zone: zone, Name: "nc-1", CommercialType: "POP2-2C-8G", Image: &image, Tags: []string{"karpenter-nodeclaim=nc-1"}})
			return err
		}},
		{name: "SetServerUserData", method: http.MethodPatch, path: "/instance/v1/zones/fr-par-1/servers/" + serverID + "/user_data/cloud-init", call: func(ctx context.Context, a scwapi.API) error {
			return a.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: serverID, Key: "cloud-init", Content: strings.NewReader("#cloud-config\n")})
		}},
		{name: "ServerAction", method: http.MethodPost, path: "/instance/v1/zones/fr-par-1/servers/" + serverID + "/action", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, ServerID: serverID, Action: instance.ServerActionPoweron})
			return err
		}},
		{name: "GetServer", method: http.MethodGet, path: "/instance/v1/zones/fr-par-1/servers/" + serverID, call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.GetServer(ctx, &instance.GetServerRequest{Zone: zone, ServerID: serverID})
			return err
		}},
		{name: "ListServers", method: http.MethodGet, path: "/instance/v1/zones/fr-par-1/servers", then: []string{metadata}, call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.ListServers(ctx, &instance.ListServersRequest{Zone: zone, Tags: []string{"karpenter-cluster-uid=u"}})
			return err
		}},
		{name: "DeleteServer", method: http.MethodDelete, path: "/instance/v1/zones/fr-par-1/servers/" + serverID, call: func(ctx context.Context, a scwapi.API) error {
			return a.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone, ServerID: serverID})
		}},
		{name: "CreatePrivateNIC", method: http.MethodPost, path: "/instance/v1/zones/fr-par-1/servers/" + serverID + "/private_nics", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.CreatePrivateNIC(ctx, &instance.CreatePrivateNICRequest{Zone: zone, ServerID: serverID, PrivateNetworkID: imageID})
			return err
		}},
		{name: "ListServersTypes", method: http.MethodGet, path: "/instance/v1/zones/fr-par-1/products/servers", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.ListServersTypes(ctx, &instance.ListServersTypesRequest{Zone: zone})
			return err
		}},
		{name: "GetServerTypesAvailability", method: http.MethodGet, path: "/instance/v1/zones/fr-par-1/products/servers/availability", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.GetServerTypesAvailability(ctx, &instance.GetServerTypesAvailabilityRequest{Zone: zone})
			return err
		}},
		{name: "GetSecurityGroup", method: http.MethodGet, path: "/instance/v1/zones/fr-par-1/security_groups/" + imageID, call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.GetSecurityGroup(ctx, &instance.GetSecurityGroupRequest{Zone: zone, SecurityGroupID: imageID})
			return err
		}},
		{name: "ListIPs", method: http.MethodGet, path: "/instance/v1/zones/fr-par-1/ips", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.ListIPs(ctx, &instance.ListIPsRequest{Zone: zone})
			return err
		}},
		{name: "DeleteIP", method: http.MethodDelete, path: "/instance/v1/zones/fr-par-1/ips/" + imageID, call: func(ctx context.Context, a scwapi.API) error {
			return a.DeleteIP(ctx, &instance.DeleteIPRequest{Zone: zone, IP: imageID})
		}},
		{name: "ListVolumes", method: http.MethodGet, path: "/block/v1/zones/fr-par-1/volumes", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.ListVolumes(ctx, &block.ListVolumesRequest{Zone: zone})
			return err
		}},
		{name: "DeleteVolume", method: http.MethodDelete, path: "/block/v1/zones/fr-par-1/volumes/" + imageID, call: func(ctx context.Context, a scwapi.API) error {
			return a.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone, VolumeID: imageID})
		}},
		{name: "ListPublicCatalogProducts", method: http.MethodGet, path: "/product-catalog/v2alpha1/public-catalog/products", call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.ListPublicCatalogProducts(ctx, &productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{})
			return err
		}},
		{name: "GetLocalImageByLabel", method: http.MethodGet, path: localImages, call: func(ctx context.Context, a scwapi.API) error {
			_, err := a.GetLocalImageByLabel(ctx, &marketplace.GetLocalImageByLabelRequest{Zone: zone, CommercialType: "POP2-2C-8G", ImageLabel: "ubuntu_noble", Type: marketplace.LocalImageTypeInstanceSbs})
			return err
		}},
	}
}

func lines(reqs []seen) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.line())
	}
	return out
}

func TestEachCallReachesItsEndpointWithTheGivenKey(t *testing.T) {
	for _, r := range routes() {
		t.Run(r.name, func(t *testing.T) {
			api, rec := newClient(t)
			if err := r.call(context.Background(), api); err != nil {
				t.Fatalf("%s: %v", r.name, err)
			}
			got := rec.raw()
			want := append([]string{r.method + " " + r.path}, r.then...)
			if !reflect.DeepEqual(lines(got), want) {
				t.Fatalf("%s sent %v, want exactly %v", r.name, lines(got), want)
			}
			if got[0].token != sentinelSecret {
				t.Fatalf("%s sent X-Auth-Token %q, want the sentinel secret", r.name, got[0].token)
			}
		})
	}
}

func TestEachCallHonoursTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, r := range routes() {
		t.Run(r.name, func(t *testing.T) {
			api, rec := newClient(t)
			err := r.call(ctx, api)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s with a canceled context = %v, want context.Canceled", r.name, err)
			}
			if n := len(rec.raw()); n != 0 {
				t.Fatalf("%s sent %d requests on a canceled context", r.name, n)
			}
		})
	}
}

func TestEachCallEndsWhenItsContextEndsInFlight(t *testing.T) {
	for _, r := range routes() {
		t.Run(r.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			api := clientOf(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				cancel()
				<-release
			}))
			t.Cleanup(func() { close(release) })
			done := make(chan error, 1)
			go func() { done <- r.call(ctx, api) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s canceled in flight = %v, want context.Canceled", r.name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s still waits for its answer 5 s after its context ended", r.name)
			}
		})
	}
}

func TestRequestDetailsReachTheAPI(t *testing.T) {
	api, rec := newClient(t)
	ctx := context.Background()
	for _, r := range routes() {
		if r.name == "CreateServer" || r.name == "SetServerUserData" || r.name == "ListServers" {
			if err := r.call(ctx, api); err != nil {
				t.Fatalf("%s: %v", r.name, err)
			}
		}
	}
	got := rec.raw()
	want := []string{"POST /instance/v1/zones/fr-par-1/servers", "PATCH /instance/v1/zones/fr-par-1/servers/" + serverID + "/user_data/cloud-init", "GET /instance/v1/zones/fr-par-1/servers", metadata}
	if !reflect.DeepEqual(lines(got), want) {
		t.Fatalf("sent %v, want %v", lines(got), want)
	}
	var created struct {
		Name           string   `json:"name"`
		CommercialType string   `json:"commercial_type"`
		Image          string   `json:"image"`
		Tags           []string `json:"tags"`
	}
	if err := json.Unmarshal(got[0].body, &created); err != nil {
		t.Fatalf("CreateServer body %q: %v", got[0].body, err)
	}
	if created.Name != "nc-1" || created.CommercialType != "POP2-2C-8G" || created.Image != imageID || len(created.Tags) != 1 || created.Tags[0] != "karpenter-nodeclaim=nc-1" {
		t.Fatalf("CreateServer body = %+v", created)
	}
	if string(got[1].body) != "#cloud-config\n" || got[1].contentType != "text/plain" {
		t.Fatalf("user data body %q with content type %q", got[1].body, got[1].contentType)
	}
	if !strings.Contains(got[2].query, "tags=karpenter-cluster-uid%3Du") {
		t.Fatalf("ListServers query %q lacks the tag filter", got[2].query)
	}
}

func TestListServersFetchesOnlyTheRequestedPage(t *testing.T) {
	api, rec := newClient(t)
	page, perPage := int32(2), uint32(50)
	resp, err := api.ListServers(context.Background(), &instance.ListServersRequest{Zone: zone, Page: &page, PerPage: &perPage})
	if err != nil {
		t.Fatalf("ListServers: %v", err)
	}
	got := rec.raw()
	if want := []string{"GET /instance/v1/zones/fr-par-1/servers", metadata}; !reflect.DeepEqual(lines(got), want) {
		t.Fatalf("ListServers sent %v, want the one page asked for and the SDK's metadata read", lines(got))
	}
	if !strings.Contains(got[0].query, "page=2") || !strings.Contains(got[0].query, "per_page=50") {
		t.Fatalf("ListServers query %q does not ask for page 2 of 50", got[0].query)
	}
	if resp.TotalCount != 120 || len(resp.Servers) != 1 || resp.Servers[0].ID != serverID {
		t.Fatalf("ListServers = %d of %d, want the page as answered", len(resp.Servers), resp.TotalCount)
	}
}

func TestAZonelessRequestIsRefusedBeforeSending(t *testing.T) {
	api, rec := newClient(t)
	if _, err := api.ListServers(context.Background(), &instance.ListServersRequest{}); err == nil {
		t.Fatal("ListServers without a zone succeeded")
	}
	if _, err := api.CreateServer(context.Background(), &instance.CreateServerRequest{Name: "nc-1"}); err == nil {
		t.Fatal("CreateServer without a zone succeeded")
	}
	if n := len(rec.raw()); n != 0 {
		t.Fatalf("zoneless requests sent %d HTTP requests", n)
	}
}

func TestEmptyIDsAreRefusedBeforeSending(t *testing.T) {
	api, rec := newClient(t)
	ctx := context.Background()
	cases := []struct {
		want string
		call func() error
	}{
		{"field ServerID cannot be empty in request", func() error {
			return api.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, Key: "cloud-init", Content: strings.NewReader("x")})
		}},
		{"field Key cannot be empty in request", func() error {
			return api.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: serverID, Content: strings.NewReader("x")})
		}},
		{"field Content cannot be nil in request", func() error {
			return api.SetServerUserData(ctx, &instance.SetServerUserDataRequest{Zone: zone, ServerID: serverID, Key: "cloud-init"})
		}},
		{"field ServerID cannot be empty in request", func() error {
			_, err := api.ServerAction(ctx, &instance.ServerActionRequest{Zone: zone, Action: instance.ServerActionPoweron})
			return err
		}},
		{"field ServerID cannot be empty in request", func() error {
			_, err := api.GetServer(ctx, &instance.GetServerRequest{Zone: zone})
			return err
		}},
		{"field ServerID cannot be empty in request", func() error {
			return api.DeleteServer(ctx, &instance.DeleteServerRequest{Zone: zone})
		}},
		{"field ServerID cannot be empty in request", func() error {
			_, err := api.CreatePrivateNIC(ctx, &instance.CreatePrivateNICRequest{Zone: zone, PrivateNetworkID: imageID})
			return err
		}},
		{"field SecurityGroupID cannot be empty in request", func() error {
			_, err := api.GetSecurityGroup(ctx, &instance.GetSecurityGroupRequest{Zone: zone})
			return err
		}},
		{"field IP cannot be empty in request", func() error {
			return api.DeleteIP(ctx, &instance.DeleteIPRequest{Zone: zone})
		}},
		{"field VolumeID cannot be empty in request", func() error {
			return api.DeleteVolume(ctx, &block.DeleteVolumeRequest{Zone: zone})
		}},
	}
	for i, tc := range cases {
		err := tc.call()
		var sdkErr *sdkerrors.Error
		if !errors.As(err, &sdkErr) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("case %d = %v, want the SDK's client-side refusal %q", i, err, tc.want)
		}
	}
	if n := len(rec.raw()); n != 0 {
		t.Fatalf("requests with an empty ID sent %d HTTP requests", n)
	}
}

func TestCreateServerRefusesAnImageLabelBeforeSending(t *testing.T) {
	api, rec := newClient(t)
	for _, image := range []string{"ubuntu_noble", "../../servers", strings.Repeat("a", 10000), imageID + "\n", ""} {
		req := &instance.CreateServerRequest{Zone: zone, Name: "nc-1", CommercialType: "POP2-2C-8G", Image: &image}
		_, err := api.CreateServer(context.Background(), req)
		var label *scwapi.ImageNotUUIDError
		var notFound *scw.ResourceNotFoundError
		if !errors.As(err, &label) || errors.As(err, &notFound) || !strings.Contains(err.Error(), "CreateServer") {
			t.Fatalf("CreateServer with image %.20q = %v, want *scwapi.ImageNotUUIDError", image, err)
		}
		if *req.Image != image {
			t.Fatalf("CreateServer rewrote the image to %.20q", *req.Image)
		}
	}
	if n := len(rec.raw()); n != 0 {
		t.Fatalf("CreateServer with an image label sent %v", lines(rec.raw()))
	}
}

func TestImageLabelLookupSendsOneScopedRequest(t *testing.T) {
	api, rec := newClient(t)
	got, err := api.GetLocalImageByLabel(context.Background(), &marketplace.GetLocalImageByLabelRequest{Zone: zone, CommercialType: "pop2-2c-8g", ImageLabel: "ubuntu_noble", Type: marketplace.LocalImageTypeInstanceSbs})
	if err != nil || got.ID != imageID {
		t.Fatalf("GetLocalImageByLabel = %+v, %v; want the image compatible with POP2-2C-8G", got, err)
	}
	hostile := "ubuntu_noble&zone=nl-ams-1&type=instance_local"
	if _, err := api.GetLocalImageByLabel(context.Background(), &marketplace.GetLocalImageByLabelRequest{Zone: zone, CommercialType: "POP2-2C-8G", ImageLabel: hostile, Type: marketplace.LocalImageTypeInstanceSbs}); err != nil {
		t.Fatalf("GetLocalImageByLabel with a hostile label: %v", err)
	}
	sent := rec.raw()
	if want := []string{"GET " + localImages, "GET " + localImages}; !reflect.DeepEqual(lines(sent), want) {
		t.Fatalf("two lookups sent %v, want one request each", lines(sent))
	}
	for i, label := range []string{"ubuntu_noble", hostile} {
		q, err := url.ParseQuery(sent[i].query)
		if err != nil {
			t.Fatalf("query %q: %v", sent[i].query, err)
		}
		want := url.Values{"image_label": {label}, "zone": {"fr-par-1"}, "type": {"instance_sbs"}}
		for name, values := range want {
			if !reflect.DeepEqual(q[name], values) {
				t.Fatalf("lookup %d query %s = %v, want %v (raw %q)", i, name, q[name], values, sent[i].query)
			}
		}
		if sent[i].token != sentinelSecret {
			t.Fatalf("lookup %d sent X-Auth-Token %q", i, sent[i].token)
		}
	}
}

func TestErrorsKeepTheirSDKType(t *testing.T) {
	api, _ := newClient(t)
	_, err := api.GetServer(context.Background(), &instance.GetServerRequest{Zone: zone, ServerID: "missing"})
	var notFound *scw.ResourceNotFoundError
	if !errors.As(err, &notFound) || notFound.ResourceID != "missing" {
		t.Fatalf("GetServer of a missing server = %v, want a wrapped *scw.ResourceNotFoundError", err)
	}
	if !strings.Contains(err.Error(), "GetServer") {
		t.Fatalf("error %q does not name the call", err)
	}
}
