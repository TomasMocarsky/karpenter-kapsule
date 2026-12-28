package kapsuleapi_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/scaleway/scaleway-sdk-go/api/k8s/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
)

const (
	cluster = "c1c1c1c1-0000-4000-8000-000000000001"
	base    = "/k8s/v1/regions/pl-waw/"
)

func client(t *testing.T, handler http.HandlerFunc) *kapsuleapi.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := scw.NewClient(scw.WithAPIURL(server.URL), scw.WithAuth("SCW0123456789ABCDEFG", "5e7a11ed-0000-4000-8000-00000000beef"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return kapsuleapi.New(c, scw.RegionPlWaw, cluster)
}

func answer(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		panic(err)
	}
}

func pools(from, to int) []map[string]string {
	var out []map[string]string
	for i := from; i < to; i++ {
		out = append(out, map[string]string{"id": strconv.Itoa(i)})
	}
	return out
}

func TestListPoolsReadsEveryPage(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != base+"clusters/"+cluster+"/pools" {
			t.Errorf("path = %s", r.URL.Path)
		}
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			t.Errorf("page: %v", err)
		}
		answer(w, http.StatusOK, map[string]any{"total_count": 230, "pools": pools((page-1)*100, min(page*100, 230))})
	})
	got, err := c.ListPools(t.Context())
	if err != nil || len(got) != 230 {
		t.Fatalf("ListPools = %d pools, %v; want 230", len(got), err)
	}
}

func TestAListThatChangesIsReadAgainAndNeverReturnedShort(t *testing.T) {
	calls := 0
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		n := 1
		if calls == 2 {
			n = 2
		}
		answer(w, http.StatusOK, map[string]any{"total_count": 2, "pools": pools(0, n)})
	})
	if got, err := c.ListPools(t.Context()); err != nil || len(got) != 2 || calls != 2 {
		t.Fatalf("ListPools = %d pools, %v after %d calls; want 2 after 2", len(got), err, calls)
	}
	if got, err := c.ListPools(t.Context()); !errors.Is(err, kapsuleapi.ErrUnstableList) || got != nil {
		t.Fatalf("ListPools = %v, %v; want ErrUnstableList", got, err)
	}
}

func TestAFailedPageFailsTheList(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			answer(w, http.StatusBadGateway, map[string]string{"message": "down"})
			return
		}
		answer(w, http.StatusOK, map[string]any{"total_count": 150, "nodes": pools(0, 100)})
	})
	if got, err := c.ListNodes(t.Context()); err == nil || got != nil {
		t.Fatalf("ListNodes = %d nodes, %v; want an error", len(got), err)
	}
}

func TestCreatePoolAlwaysTargetsTheConfiguredCluster(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != base+"clusters/"+cluster+"/pools" || !strings.Contains(string(body), `"name":"karpenter-x"`) {
			t.Errorf("%s %s %s, %v", r.Method, r.URL.Path, body, err)
		}
		answer(w, http.StatusOK, map[string]string{"id": "p"})
	})
	req := &k8s.CreatePoolRequest{Region: scw.RegionFrPar, ClusterID: "another", Name: "karpenter-x", Zone: scw.ZonePlWaw1, NodeType: "DEV1-M", Size: 1}
	if got, err := c.CreatePool(t.Context(), req); err != nil || got.ID != "p" {
		t.Fatalf("CreatePool = %v, %v", got, err)
	}
}

func TestDeletePoolDeletesOnePool(t *testing.T) {
	var got []string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		answer(w, http.StatusOK, map[string]string{"id": "p"})
	})
	if err := c.DeletePool(t.Context(), "p"); err != nil || !slices.Equal(got, []string{"DELETE " + base + "pools/p"}) {
		t.Fatalf("calls = %q, %v", got, err)
	}
}

func TestGatewaysAreReadInEveryZoneOfTheRegionOnly(t *testing.T) {
	var zones []string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		zones = append(zones, strings.Split(r.URL.Path, "/")[4])
		if r.URL.Query().Get("private_network_ids") != "net" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		answer(w, http.StatusOK, map[string]any{"total_count": 1, "gateway_networks": []map[string]string{{"id": r.URL.Path}}})
	})
	got, err := c.ListGatewayNetworks(t.Context(), "net")
	if err != nil || len(got) != len(zones) || !slices.Contains(zones, "pl-waw-1") || !slices.Contains(zones, "pl-waw-2") {
		t.Fatalf("gateways = %d in zones %q, %v", len(got), zones, err)
	}
	for _, zone := range zones {
		if !strings.HasPrefix(zone, "pl-waw-") {
			t.Errorf("asked zone %s of another region", zone)
		}
	}
}

func TestErrorsAreToldApart(t *testing.T) {
	for _, tc := range []struct {
		code              int
		notFound, refused bool
	}{{404, true, false}, {403, false, true}, {401, false, true}, {429, false, false}, {500, false, false}} {
		t.Run(strconv.Itoa(tc.code), func(t *testing.T) {
			c := client(t, func(w http.ResponseWriter, _ *http.Request) { answer(w, tc.code, map[string]string{"message": "no"}) })
			_, err := c.GetPool(t.Context(), "p")
			if err == nil || kapsuleapi.NotFound(err) != tc.notFound || kapsuleapi.Refused(err) != tc.refused {
				t.Fatalf("%v: not found %v, refused %v", err, kapsuleapi.NotFound(err), kapsuleapi.Refused(err))
			}
		})
	}
}

func TestTheClientStaysUnderTheRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	c := kapsuleapi.HTTPClient()
	start := time.Now()
	for i := range kapsuleapi.CallsPerSecond + 10 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took < 400*time.Millisecond {
		t.Fatalf("%d calls took %s, the limit does nothing", kapsuleapi.CallsPerSecond+10, took)
	}
}

func TestTheAPICannotDoMoreThanItNeeds(t *testing.T) {
	want := []string{"CreatePool", "DeletePool", "GetCluster", "GetPool", "ListGatewayNetworks", "ListNodes", "ListPools"}
	for _, typ := range []reflect.Type{reflect.TypeFor[kapsuleapi.API](), reflect.TypeFor[*kapsuleapi.Client]()} {
		var got []string
		for i := range typ.NumMethod() {
			got = append(got, typ.Method(i).Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s has the calls %s, want %s", typ, fmt.Sprint(got), want)
		}
	}
}
