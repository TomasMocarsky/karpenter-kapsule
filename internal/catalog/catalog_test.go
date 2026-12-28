package catalog_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/disruption"
	disruptionutils "sigs.k8s.io/karpenter/pkg/utils/disruption"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
	provider "github.com/TomasMocarsky/karpenter-kapsule/internal/cloudprovider"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi/fake"
)

var t0 = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

const (
	gib  = uint64(1) << 30
	par1 = scw.ZoneFrPar1
	par2 = scw.ZoneFrPar2
	pop2 = "POP2-2C-8G"

	hour      = productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitHour
	minute    = productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitMinute
	available = productcatalog.PublicCatalogProductStatusGeneralAvailability
)

type row struct {
	name   string
	cpu    uint32
	ram    uint64
	arch   instance.Arch
	eos    bool
	nanos  int32
	unit   productcatalog.PublicCatalogProductUnitOfMeasureCountableUnit
	status productcatalog.PublicCatalogProductStatus
}

func fixture() []row {
	x86, arm := instance.ArchX86_64, instance.ArchArm64
	return []row{
		{name: pop2, cpu: 2, ram: 8 * gib, arch: x86, nanos: 73_500_000, unit: hour, status: available},
		{name: "BASIC2-A2C-4G", cpu: 2, ram: 4 * gib, arch: x86, nanos: 39_600_000, unit: hour, status: available},
		{name: "COPARM1-2C-8G", cpu: 2, ram: 8 * gib, arch: arm, nanos: 42_600_000, unit: hour, status: available},
		{name: "L4-1-24G", cpu: 8, ram: 48 * gib, arch: x86, nanos: 13_125_000, unit: minute, status: available},
		{name: "POP2-2C-8G-WIN", cpu: 2, ram: 8 * gib, arch: x86, nanos: 165_000_000, unit: hour, status: available},
		{name: "STARDUST1-S", cpu: 1, ram: 1 * gib, arch: x86, nanos: 460_000, unit: hour, status: available},
		{name: "DEV1-S", cpu: 2, ram: 2 * gib, arch: x86, nanos: 8_976_000, unit: hour, status: available},
		{name: "PLAY2-PICO", cpu: 1, ram: 2 * gib, arch: x86, nanos: 14_000_000, unit: hour, status: available},
		{name: "GP1-XS", cpu: 4, ram: 16 * gib, arch: x86, nanos: 91_000_000, unit: hour, status: productcatalog.PublicCatalogProductStatusRetired},
		{name: "START1-M", cpu: 4, ram: 4 * gib, arch: x86, eos: true, nanos: 30_000_000, unit: hour, status: available},
		{name: "ARM-UNKNOWN-4C", cpu: 4, ram: 8 * gib, arch: instance.ArchUnknownArch, nanos: 50_000_000, unit: hour, status: available},
	}
}

func eligible() []string {
	return []string{"BASIC2-A2C-4G", "COPARM1-2C-8G", "GP1-XS", "L4-1-24G", pop2}
}

func onSale() []string {
	return []string{"BASIC2-A2C-4G", "COPARM1-2C-8G", "L4-1-24G", pop2}
}

func sku(name string, zone scw.Zone) string {
	return "/compute/" + strings.ToLower(strings.ReplaceAll(name, "-", "_")) + "/run_" + strings.ReplaceAll(strings.TrimPrefix(string(zone), "fr-"), "-", "")
}

type world struct {
	cloud    *fake.Cloud
	clock    *clocktesting.FakeClock
	memory   *catalog.Unavailable
	catalog  *catalog.Catalog
	products []*productcatalog.PublicCatalogProduct
}

func newWorld(opts ...catalog.Option) *world {
	clk := clocktesting.NewFakeClock(t0)
	cloud := fake.New(clk.Now)
	memory := catalog.NewUnavailable(clk)
	return &world{cloud: cloud, clock: clk, memory: memory, catalog: catalog.New(cloud, clk, memory, opts...)}
}

func newWorldOn(api scwapi.API) *world {
	clk := clocktesting.NewFakeClock(t0)
	memory := catalog.NewUnavailable(clk)
	return &world{clock: clk, memory: memory, catalog: catalog.New(api, clk, memory)}
}

func (w *world) zone(zone scw.Zone, rows []row) {
	types := map[string]*instance.ServerType{}
	stock := map[string]*instance.GetServerTypesAvailabilityResponseAvailability{}
	for _, r := range rows {
		types[r.name] = &instance.ServerType{Ncpus: r.cpu, RAM: r.ram, Arch: r.arch, EndOfService: r.eos, Sku: sku(r.name, zone)}
		stock[r.name] = &instance.GetServerTypesAvailabilityResponseAvailability{Availability: instance.ServerTypesAvailabilityAvailable}
		w.products = append(w.products, product(r, zone))
	}
	w.cloud.SetServerTypes(zone, types)
	w.cloud.SetAvailability(zone, stock)
	w.cloud.SetProducts(w.products)
}

func product(r row, zone scw.Zone) *productcatalog.PublicCatalogProduct {
	return &productcatalog.PublicCatalogProduct{
		Sku:           sku(r.name, zone),
		Product:       r.name,
		Locality:      &productcatalog.PublicCatalogProductLocality{Zone: &zone},
		Properties:    &productcatalog.PublicCatalogProductProperties{Instance: &productcatalog.PublicCatalogProductPropertiesInstance{}},
		Price:         &productcatalog.PublicCatalogProductPrice{RetailPrice: &scw.Money{CurrencyCode: "EUR", Nanos: r.nanos}},
		UnitOfMeasure: &productcatalog.PublicCatalogProductUnitOfMeasure{Unit: r.unit, Size: 1},
		Status:        r.status,
	}
}

func (w *world) product(t *testing.T, name string, zone scw.Zone) *productcatalog.PublicCatalogProduct {
	t.Helper()
	for _, p := range w.products {
		if p.Sku == sku(name, zone) {
			return p
		}
	}
	t.Fatalf("no product %s in %s", name, zone)
	return nil
}

func (w *world) stock(zone scw.Zone, levels map[string]instance.ServerTypesAvailability) {
	stock := map[string]*instance.GetServerTypesAvailabilityResponseAvailability{}
	for name, level := range levels {
		stock[name] = &instance.GetServerTypesAvailabilityResponseAvailability{Availability: level}
	}
	w.cloud.SetAvailability(zone, stock)
}

func (w *world) refresh(t *testing.T, zones ...scw.Zone) {
	t.Helper()
	for _, zone := range zones {
		if err := w.catalog.Refresh(context.Background(), zone); err != nil {
			t.Fatalf("Refresh(%s) = %v", zone, err)
		}
	}
}

func class(zone scw.Zone) *v1alpha1.ScalewayNodeClass {
	return &v1alpha1.ScalewayNodeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "standard"},
		Spec: v1alpha1.ScalewayNodeClassSpec{
			Zone: string(zone), Image: "ubuntu_noble", SecurityGroupID: "11111111-1111-4111-8111-111111111111",
			RootVolume: v1alpha1.RootVolume{SizeGB: 30},
		},
	}
}

func (w *world) types(t *testing.T, zone scw.Zone) map[string]*cloudprovider.InstanceType {
	t.Helper()
	its, err := w.catalog.InstanceTypes(context.Background(), class(zone))
	if err != nil {
		t.Fatalf("InstanceTypes(%s) = %v", zone, err)
	}
	out := map[string]*cloudprovider.InstanceType{}
	for _, it := range its {
		if _, twice := out[it.Name]; twice {
			t.Fatalf("type %s listed twice", it.Name)
		}
		out[it.Name] = it
	}
	return out
}

type offer struct {
	zone      string
	capacity  string
	price     float64
	available bool
}

func offers(it *cloudprovider.InstanceType) []offer {
	if it == nil {
		return nil
	}
	var out []offer
	for _, o := range it.Offerings {
		out = append(out, offer{zone: o.Zone(), capacity: o.CapacityType(), price: o.Price, available: o.Available})
	}
	return out
}

func describe(it *cloudprovider.InstanceType) string {
	keys := slices.Sorted(func(yield func(string) bool) {
		for key := range it.Requirements.Keys() {
			if !yield(key) {
				return
			}
		}
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%s offers=%v", it.Name, offers(it))
	for _, key := range keys {
		req := it.Requirements.Get(key)
		fmt.Fprintf(&b, " %s %s %v", key, req.Operator(), sortedValues(req.Values()))
	}
	return b.String()
}

func sortedValues(values []string) []string {
	slices.Sort(values)
	return values
}

func values(it *cloudprovider.InstanceType, key string) []string {
	if it == nil || !it.Requirements.Has(key) {
		return nil
	}
	return sortedValues(it.Requirements.Get(key).Values())
}

func offered(types map[string]*cloudprovider.InstanceType) []string {
	var out []string
	for name, it := range types {
		if len(it.Offerings) > 0 {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func launchable(types map[string]*cloudprovider.InstanceType) []string {
	var out []string
	for name, it := range types {
		if len(it.Offerings.Launchable()) > 0 {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func names(types map[string]*cloudprovider.InstanceType) []string {
	var out []string
	for name := range types {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func fixtureNames(rows []row) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.name)
	}
	slices.Sort(out)
	return out
}

func markOffering(t *testing.T, u *catalog.Unavailable, name string) {
	t.Helper()
	if err := u.MarkOffering(name, par1); err != nil {
		t.Errorf("MarkOffering(%s, %s): %v", name, par1, err)
	}
}

func TestAMarkedOfferingIsUnavailableAndTheTypeStaysListed(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.zone(par2, fixture())
	w.refresh(t, par1, par2)
	before := w.types(t, par1)
	markOffering(t, w.memory, pop2)
	after := w.types(t, par1)
	it, listed := after[pop2]
	if !listed {
		t.Fatalf("%s is no longer listed after its offering was marked; listed: %v", pop2, names(after))
	}
	if got, want := offers(it), []offer{{zone: string(par1), capacity: karpv1.CapacityTypeOnDemand, price: 0.0735}}; !slices.Equal(got, want) {
		t.Fatalf("offerings of %s after the mark = %v, want %v", pop2, got, want)
	}
	for name, it := range before {
		if name != pop2 && describe(after[name]) != describe(it) {
			t.Errorf("mark on %s changed %s:\nbefore %s\nafter  %s", pop2, name, describe(it), describe(after[name]))
		}
	}
	other := w.types(t, par2)[pop2]
	if got, want := offers(other), []offer{{zone: string(par2), capacity: karpv1.CapacityTypeOnDemand, price: 0.0735, available: true}}; !slices.Equal(got, want) {
		t.Fatalf("offerings of %s in %s = %v, want %v", pop2, par2, got, want)
	}
	w.clock.Step(catalog.OfferingTTL)
	if got := offers(w.types(t, par1)[pop2]); len(got) != 1 || !got[0].available {
		t.Fatalf("offering of %s after the TTL = %v, want available", pop2, got)
	}
}

func TestAMarkExpiresAfterThreeMinutes(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	u := catalog.NewUnavailable(clk)
	if catalog.OfferingTTL != 3*time.Minute {
		t.Fatalf("OfferingTTL = %v, want 3m (card A-10)", catalog.OfferingTTL)
	}
	markOffering(t, u, pop2)
	clk.SetTime(t0.Add(3*time.Minute - time.Second))
	if !u.IsUnavailable(pop2, par1) {
		t.Fatal("available at 2m59s, want unavailable")
	}
	if u.IsUnavailable(pop2, par2) || u.IsUnavailable("DEV1-S", par1) {
		t.Fatal("the mark spread to another zone or another type")
	}
	clk.SetTime(t0.Add(3 * time.Minute))
	if u.IsUnavailable(pop2, par1) {
		t.Fatal("unavailable at 3m, want available")
	}
}

func TestAMarkWithoutAZoneIsRefused(t *testing.T) {
	u := catalog.NewUnavailable(clocktesting.NewFakeClock(t0))
	if err := u.MarkOffering(pop2, ""); !errors.Is(err, catalog.ErrNoZone) {
		t.Errorf("MarkOffering without a zone = %v, want ErrNoZone", err)
	}
	if u.IsUnavailable(pop2, par1) || u.IsUnavailable(pop2, par2) || u.Len() != 0 {
		t.Fatalf("a mark without a zone made %s unavailable in every zone, %d marks", pop2, u.Len())
	}
}

func TestASecondMarkMovesTheEnd(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	u := catalog.NewUnavailable(clk)
	markOffering(t, u, pop2)
	clk.SetTime(t0.Add(2 * time.Minute))
	markOffering(t, u, pop2)
	clk.SetTime(t0.Add(5*time.Minute - time.Second))
	if !u.IsUnavailable(pop2, par1) {
		t.Fatal("available at 4m59s after a second mark at 2m, want unavailable")
	}
	clk.SetTime(t0.Add(5 * time.Minute))
	if u.IsUnavailable(pop2, par1) {
		t.Fatal("unavailable at 5m, want available")
	}
}

func TestMarkTypeCoversEveryZoneAndNeverShortens(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	u := catalog.NewUnavailable(clk)
	u.MarkType(pop2, catalog.QuotaTTL)
	clk.SetTime(t0.Add(time.Minute))
	u.MarkType(pop2, time.Minute)
	markOffering(t, u, pop2)
	clk.SetTime(t0.Add(catalog.QuotaTTL - time.Second))
	if !u.IsUnavailable(pop2, par1) || !u.IsUnavailable(pop2, par2) {
		t.Fatal("a type mark does not cover every zone until its end")
	}
	if u.IsUnavailable("DEV1-S", par1) {
		t.Fatal("a type mark spread to another type")
	}
	clk.SetTime(t0.Add(catalog.QuotaTTL))
	if u.IsUnavailable(pop2, par1) || u.IsUnavailable(pop2, par2) {
		t.Fatal("the type mark outlived its TTL")
	}
	if catalog.QuotaTTL != 30*time.Minute {
		t.Fatalf("QuotaTTL = %v, want 30m (OD18 (a))", catalog.QuotaTTL)
	}
}

func TestShortageIsUnavailableWithoutAMemoryEntry(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.stock(par1, map[string]instance.ServerTypesAvailability{
		pop2:            instance.ServerTypesAvailabilityShortage,
		"BASIC2-A2C-4G": instance.ServerTypesAvailabilityScarce,
		"COPARM1-2C-8G": instance.ServerTypesAvailabilityAvailable,
	})
	w.refresh(t, par1)
	types := w.types(t, par1)
	want := map[string]bool{pop2: false, "BASIC2-A2C-4G": true, "COPARM1-2C-8G": true, "L4-1-24G": true}
	for name, avail := range want {
		got := offers(types[name])
		if len(got) != 1 || got[0].available != avail {
			t.Errorf("%s offerings = %v, want one with available=%v", name, got, avail)
		}
	}
	if n := w.memory.Len(); n != 0 {
		t.Fatalf("the stock-out memory holds %d entries after an API shortage, want 0", n)
	}
}

func TestTheMemoryEmptiesAfterExpiry(t *testing.T) {
	clk := clocktesting.NewFakeClock(t0)
	u := catalog.NewUnavailable(clk)
	mark := func() {
		for i := range 1000 {
			markOffering(t, u, fmt.Sprintf("TYPE-%d", i))
		}
	}
	mark()
	if n := u.Len(); n != 1000 {
		t.Fatalf("Len after 1,000 marks = %d", n)
	}
	clk.Step(catalog.OfferingTTL)
	if u.IsUnavailable("TYPE-1", par1) {
		t.Fatal("an expired mark still counts")
	}
	if n := u.Len(); n != 0 {
		t.Fatalf("Len after every mark expired and a read = %d, want 0", n)
	}
	mark()
	clk.Step(catalog.OfferingTTL)
	markOffering(t, u, pop2)
	if n := u.Len(); n != 1 {
		t.Fatalf("Len after 1,000 expiries and one new mark = %d, want 1", n)
	}
}

func TestPricesArePerHour(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	types := w.types(t, par1)
	for name, want := range map[string]float64{"L4-1-24G": 0.7875, pop2: 0.0735} {
		got := offers(types[name])
		if len(got) != 1 || math.Abs(got[0].price-want) > 1e-9 {
			t.Errorf("%s offerings = %v, want one at %v EUR per hour", name, got, want)
		}
	}
}

func TestATypeThatNeverHadAPriceKeepsAnUnavailableOfferingAtZero(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.product(t, pop2, par1).Price.RetailPrice.Nanos = 0
	w.product(t, "COPARM1-2C-8G", par1).Price.RetailPrice.Nanos = -1
	w.products = slices.DeleteFunc(w.products, func(p *productcatalog.PublicCatalogProduct) bool { return p.Sku == sku("BASIC2-A2C-4G", par1) })
	w.cloud.SetProducts(w.products)
	w.refresh(t, par1)
	types := w.types(t, par1)
	want := []offer{{zone: string(par1), capacity: karpv1.CapacityTypeOnDemand}}
	for _, name := range []string{pop2, "COPARM1-2C-8G", "BASIC2-A2C-4G"} {
		if got := offers(types[name]); !slices.Equal(got, want) {
			t.Errorf("%s offerings = %v, want %v: listed, unavailable, and 0 as core's own unknown price", name, got, want)
		}
	}
	if got := launchable(types); !slices.Equal(got, []string{"L4-1-24G"}) {
		t.Fatalf("launchable = %v, want only L4-1-24G", got)
	}
}

type listing struct {
	*provider.CloudProvider
	catalog *catalog.Catalog
}

func (l listing) GetInstanceTypes(ctx context.Context, _ *karpv1.NodePool) ([]*cloudprovider.InstanceType, error) {
	return l.catalog.InstanceTypes(ctx, class(par1))
}

func (w *world) coreReadsARunningNode(t *testing.T) (price float64, drift string) {
	t.Helper()
	nc := &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "running", CreationTimestamp: metav1.NewTime(w.clock.Now().Add(-2 * time.Hour)),
			Labels: map[string]string{
				karpv1.NodePoolLabelKey: "general", karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
				corev1.LabelInstanceTypeStable: pop2, corev1.LabelTopologyZone: string(par1),
			},
		},
		Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{Group: v1alpha1.SchemeGroupVersion.Group, Kind: "ScalewayNodeClass", Name: "standard"}},
	}
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeLaunched)
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithStatusSubresource(nc).
		WithObjects(nc, &karpv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "general"}}).Build()
	if err := kube.Get(context.Background(), client.ObjectKeyFromObject(nc), nc); err != nil {
		t.Fatalf("read the NodeClaim: %v", err)
	}
	core := disruption.NewController(w.clock, kube, listing{CloudProvider: provider.New(kube, w.cloud, nil), catalog: w.catalog})
	if _, err := core.Reconcile(context.Background(), nc); err != nil {
		t.Fatalf("core's drift check: %v", err)
	}
	if cond := nc.StatusConditions().Get(karpv1.ConditionTypeDrifted); cond.IsTrue() {
		drift = cond.Reason
	}
	return disruptionutils.ResolveOfferingPrice(nc.Labels, w.types(t, par1)[pop2]), drift
}

func TestCoreKeepsARunningNodeWhoseTypeCannotBeBought(t *testing.T) {
	off := func(status productcatalog.PublicCatalogProductStatus) func(*testing.T, *world) {
		return func(t *testing.T, w *world) {
			p := w.product(t, pop2, par1)
			p.Status, p.Price.RetailPrice.Nanos = status, 70_000_000
		}
	}
	cases := []struct {
		name   string
		change func(*testing.T, *world)
		price  float64
	}{
		{"end of new features", off(productcatalog.PublicCatalogProductStatusEndOfNewFeatures), 0.07},
		{"end of growth", off(productcatalog.PublicCatalogProductStatusEndOfGrowth), 0.07},
		{"end of sale", off(productcatalog.PublicCatalogProductStatusEndOfSale), 0.07},
		{"retired", off(productcatalog.PublicCatalogProductStatusRetired), 0.07},
		{"zero price", func(t *testing.T, w *world) { w.product(t, pop2, par1).Price.RetailPrice.Nanos = 0 }, 0.0735},
		{"two prices", func(_ *testing.T, w *world) {
			w.products = append(w.products, product(row{name: pop2, nanos: 80_000_000, unit: hour, status: available}, par1))
		}, 0.0735},
		{"no product", func(_ *testing.T, w *world) {
			w.products = slices.DeleteFunc(w.products, func(p *productcatalog.PublicCatalogProduct) bool { return p.Sku == sku(pop2, par1) })
		}, 0.0735},
		{"shortage", func(_ *testing.T, w *world) {
			w.stock(par1, map[string]instance.ServerTypesAvailability{pop2: instance.ServerTypesAvailabilityShortage})
		}, 0.0735},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld()
			w.zone(par1, fixture())
			w.refresh(t, par1)
			tc.change(t, w)
			w.cloud.SetProducts(w.products)
			w.refresh(t, par1, par1)
			if got, want := offers(w.types(t, par1)[pop2]), []offer{{zone: string(par1), capacity: karpv1.CapacityTypeOnDemand, price: tc.price}}; !slices.Equal(got, want) {
				t.Errorf("offerings = %v, want %v: kept, unavailable, at the last price known", got, want)
			}
			if price, drift := w.coreReadsARunningNode(t); price != tc.price || drift != "" {
				t.Errorf("core reads the running node at %v and replaces it for %q, want %v and no replacement", price, drift, tc.price)
			}
			w.products = nil
			w.zone(par1, fixture())
			w.product(t, pop2, par1).Price.RetailPrice.Nanos = 90_000_000
			w.cloud.SetProducts(w.products)
			w.refresh(t, par1)
			if got, want := offers(w.types(t, par1)[pop2]), []offer{{zone: string(par1), capacity: karpv1.CapacityTypeOnDemand, price: 0.09, available: true}}; !slices.Equal(got, want) {
				t.Errorf("offerings once it is sold again = %v, want %v", got, want)
			}
		})
	}
	gone := newWorld()
	gone.zone(par1, fixture()[1:])
	gone.refresh(t, par1)
	if _, drift := gone.coreReadsARunningNode(t); drift != string(disruption.InstanceTypeNotFound) {
		t.Fatalf("core's drift check for a type the API no longer lists = %q, want %q", drift, disruption.InstanceTypeNotFound)
	}
}

func TestAPriceTheCatalogCannotReadIsNoPrice(t *testing.T) {
	x86 := instance.ArchX86_64
	rows := []row{
		{name: "PRO2-XXS", cpu: 2, ram: 8 * gib, arch: x86, nanos: 55_000_000, unit: hour, status: available},
		{name: "PRO2-XS", cpu: 4, ram: 16 * gib, arch: x86, nanos: 110_000_000, unit: hour, status: available},
		{name: "PRO2-S", cpu: 8, ram: 32 * gib, arch: x86, nanos: 220_000_000, unit: hour, status: available},
		{name: "PRO2-M", cpu: 16, ram: 64 * gib, arch: x86, nanos: 440_000_000, unit: hour, status: available},
		{name: "PRO2-L", cpu: 32, ram: 128 * gib, arch: x86, nanos: 880_000_000, unit: hour, status: available},
		{name: "POP2-4C-16G", cpu: 4, ram: 16 * gib, arch: x86, nanos: 147_000_000, unit: hour, status: available},
		{name: "POP2-8C-32G", cpu: 8, ram: 32 * gib, arch: x86, nanos: 294_000_000, unit: hour, status: available},
		{name: "POP2-16C-64G", cpu: 16, ram: 64 * gib, arch: x86, nanos: 588_000_000, unit: hour, status: available},
		{name: "POP2-32C-128G", cpu: 32, ram: 128 * gib, arch: x86, nanos: 1_176_000_000, unit: hour, status: available},
		{name: "POP2-HC-2C-4G", cpu: 2, ram: 4 * gib, arch: x86, nanos: 53_000_000, unit: hour, status: available},
		{name: "POP2-HC-4C-8G", cpu: 4, ram: 8 * gib, arch: x86, nanos: 106_000_000, unit: hour, status: available},
		{name: "POP2-HC-8C-16G", cpu: 8, ram: 16 * gib, arch: x86, nanos: 212_000_000, unit: hour, status: available},
	}
	w := newWorld()
	w.zone(par1, rows)
	w.product(t, "PRO2-XXS", par1).Price.RetailPrice.CurrencyCode = "USD"
	w.product(t, "PRO2-XS", par1).UnitOfMeasure.Unit = productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitMonth
	w.product(t, "PRO2-S", par1).UnitOfMeasure.Size = 2
	w.product(t, "PRO2-M", par1).Price = nil
	w.product(t, "PRO2-L", par1).UnitOfMeasure = nil
	twin := product(rows[5], par1)
	twin.Price.RetailPrice.Nanos++
	w.products = append(w.products, twin)
	w.product(t, "POP2-8C-32G", par1).Status = productcatalog.PublicCatalogProductStatusEndOfLife
	w.product(t, "POP2-16C-64G", par1).Status = productcatalog.PublicCatalogProductStatusEndOfSale
	w.product(t, "POP2-32C-128G", par1).Price.RetailPrice = nil
	w.product(t, "POP2-HC-4C-8G", par1).UnitOfMeasure.Size = 0
	w.product(t, "POP2-HC-8C-16G", par1).Sku = ""
	w.cloud.SetProducts(w.products)
	types := map[string]*instance.ServerType{}
	for _, r := range rows {
		types[r.name] = &instance.ServerType{Ncpus: r.cpu, RAM: r.ram, Arch: r.arch, Sku: sku(r.name, par1)}
	}
	types["POP2-HC-8C-16G"].Sku = ""
	w.cloud.SetServerTypes(par1, types)
	w.refresh(t, par1)
	listed := w.types(t, par1)
	if got := names(listed); !slices.Equal(got, fixtureNames(rows)) {
		t.Fatalf("listed = %v, want every type", got)
	}
	if got := offered(listed); !slices.Equal(got, fixtureNames(rows)) {
		t.Fatalf("offered = %v, want every type: core replaces the nodes of a type that has no offering", got)
	}
	if got := launchable(listed); !slices.Equal(got, []string{"POP2-HC-2C-4G"}) {
		t.Fatalf("launchable = %v, want only POP2-HC-2C-4G: a USD, monthly, per-2-hours, missing, unitless, ambiguous, end-of-life, end-of-sale, unpriced, sizeless or SKU-less price is no price", got)
	}
}

func TestOnlyASellableProductCanBeBought(t *testing.T) {
	statuses := append(productcatalog.PublicCatalogProductStatus("").Values(), "", "a_status_added_later")
	var rows []row
	for _, status := range statuses {
		rows = append(rows, row{name: "POP2-" + strings.ToUpper(string(status)), cpu: 2, ram: 8 * gib, arch: instance.ArchX86_64, nanos: 73_500_000, unit: hour, status: status})
	}
	w := newWorld()
	w.zone(par1, rows)
	w.refresh(t, par1)
	types := w.types(t, par1)
	if got, want := launchable(types), []string{"POP2-GENERAL_AVAILABILITY"}; !slices.Equal(got, want) {
		t.Fatalf("launchable = %v, want %v: any other status is not sold for new servers", got, want)
	}
	for name, it := range types {
		if got := offers(it); len(got) != 1 || got[0].price != 0.0735 {
			t.Errorf("%s offerings = %v, want one at the 0.0735 its product lists, also right after a start", name, got)
		}
	}
}

func TestARetiredTwinNeitherHidesNorRepricesAProductOnSale(t *testing.T) {
	want := []offer{{zone: string(par1), capacity: karpv1.CapacityTypeOnDemand, price: 0.0735, available: true}}
	for name, at := range map[string]func(w *world) int{
		"twin listed first": func(*world) int { return 0 },
		"twin listed last":  func(w *world) int { return len(w.products) },
	} {
		w := newWorld()
		w.zone(par1, fixture())
		twin := product(row{name: pop2, nanos: 50_000_000, unit: hour, status: productcatalog.PublicCatalogProductStatusRetired}, par1)
		w.cloud.SetProducts(slices.Insert(w.products, at(w), twin))
		w.refresh(t, par1)
		if got := offers(w.types(t, par1)[pop2]); !slices.Equal(got, want) {
			t.Errorf("%s: offerings = %v, want %v", name, got, want)
		}
	}
}

func TestNoPriceAtAllIsAnError(t *testing.T) {
	for name, strip := range map[string]func(w *world){
		"every price zero": func(w *world) {
			for _, p := range w.products {
				p.Price.RetailPrice.Nanos = 0
			}
		},
		"no product known": func(w *world) { w.products = nil },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld()
			w.zone(par1, fixture())
			strip(w)
			w.cloud.SetProducts(w.products)
			if err := w.catalog.Refresh(context.Background(), par1); !errors.Is(err, catalog.ErrNoPrices) {
				t.Fatalf("Refresh = %v, want ErrNoPrices", err)
			}
			its, err := w.catalog.InstanceTypes(context.Background(), class(par1))
			if !errors.Is(err, catalog.ErrNoCatalog) || its != nil {
				t.Fatalf("InstanceTypes = %d types, %v; want ErrNoCatalog", len(its), err)
			}
		})
	}
}

func TestOnlyEligibleTypesAreOffered(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	types := w.types(t, par1)
	if got := names(types); !slices.Equal(got, fixtureNames(fixture())) {
		t.Fatalf("listed = %v, want every type of the fixture", got)
	}
	if got := offered(types); !slices.Equal(got, eligible()) {
		t.Fatalf("offered = %v, want %v (OD5 (x): 2 vCPU, 4 GiB, Linux, not at end of service)", got, eligible())
	}
	if got := launchable(types); !slices.Equal(got, onSale()) {
		t.Fatalf("launchable = %v, want %v: a retired type keeps its offering but cannot be bought", got, onSale())
	}
}

func TestEveryTypeDefinesEachWellKnownLabel(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	types := w.types(t, par1)
	for name, it := range types {
		for key := range karpv1.WellKnownLabels {
			if key == karpv1.NodePoolLabelKey {
				if it.Requirements.Has(key) {
					t.Errorf("%s sets %s, which core adds from the NodePool", name, key)
				}
				continue
			}
			if !it.Requirements.Has(key) {
				t.Errorf("%s does not define %s", name, key)
			}
		}
		if op := it.Requirements.Get(corev1.LabelWindowsBuild).Operator(); op != corev1.NodeSelectorOpDoesNotExist {
			t.Errorf("%s windows-build operator = %s, want DoesNotExist", name, op)
		}
		for _, o := range it.Offerings {
			for key := range karpv1.WellKnownLabelsForOfferings {
				if !o.Requirements.Has(key) {
					t.Errorf("an offering of %s does not define %s", name, key)
				}
			}
		}
	}
	want := map[string]map[string][]string{
		pop2:            {corev1.LabelArchStable: {karpv1.ArchitectureAmd64}},
		"COPARM1-2C-8G": {corev1.LabelArchStable: {karpv1.ArchitectureArm64}},
	}
	for name, labels := range want {
		labels[corev1.LabelInstanceTypeStable] = []string{name}
		labels[corev1.LabelTopologyZone] = []string{string(par1)}
		labels[corev1.LabelTopologyRegion] = []string{"fr-par"}
		labels[corev1.LabelOSStable] = []string{string(corev1.Linux)}
		labels[karpv1.CapacityTypeLabelKey] = []string{karpv1.CapacityTypeOnDemand}
		for key, value := range labels {
			if got := values(types[name], key); !slices.Equal(got, value) {
				t.Errorf("%s %s = %v, want %v", name, key, got, value)
			}
		}
	}
}

func TestTheTypeNameIsTheAPINameByteForByte(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	types := w.types(t, par1)
	for _, r := range fixture() {
		it, ok := types[r.name]
		if !ok {
			t.Errorf("no type named exactly %q", r.name)
			continue
		}
		if got := values(it, corev1.LabelInstanceTypeStable); len(got) != 1 || got[0] != r.name || it.Name != r.name {
			t.Errorf("%s instance-type requirement = %q, want the API spelling %q", r.name, got, r.name)
		}
	}
}

func TestOfferingsOnlyInTheNodeClassZone(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.zone(par2, append(fixture(), row{name: "POP2-4C-16G", cpu: 4, ram: 16 * gib, arch: instance.ArchX86_64, nanos: 147_000_000, unit: hour, status: available}))
	w.refresh(t, par1, par2)
	for zone, want := range map[scw.Zone][]string{par1: eligible(), par2: append(eligible(), "POP2-4C-16G")} {
		types := w.types(t, zone)
		for _, it := range types {
			for _, o := range it.Offerings {
				if o.Zone() != string(zone) {
					t.Errorf("a %s NodeClass got an offering of %s in %s", zone, it.Name, o.Zone())
				}
			}
		}
		slices.Sort(want)
		if got := offered(types); !slices.Equal(got, want) {
			t.Errorf("offered for a %s NodeClass = %v, want %v", zone, got, want)
		}
	}
}

func TestASharedSKUIsPricedByItsOwnZoneAndAsAServer(t *testing.T) {
	shared := sku(pop2, par1)
	w := newWorld()
	w.zone(par1, fixture())
	w.zone(par2, fixture())
	far := w.product(t, pop2, par2)
	far.Sku, far.Price.RetailPrice.Nanos = shared, 80_000_000
	disk := product(row{name: pop2, nanos: 1_000_000, unit: hour, status: available}, par1)
	disk.Properties = &productcatalog.PublicCatalogProductProperties{BlockStorage: &productcatalog.PublicCatalogProductPropertiesBlockStorage{}}
	w.cloud.SetProducts(append(w.products, disk))
	w.cloud.SetServerTypes(par2, map[string]*instance.ServerType{pop2: {Ncpus: 2, RAM: 8 * gib, Arch: instance.ArchX86_64, Sku: shared}})
	w.refresh(t, par1, par2)
	for zone, want := range map[scw.Zone]float64{par1: 0.0735, par2: 0.08} {
		if got := offers(w.types(t, zone)[pop2]); len(got) != 1 || math.Abs(got[0].price-want) > 1e-9 {
			t.Errorf("%s in %s = %v, want one offering at %v", pop2, zone, got, want)
		}
	}
}

func quantity(list corev1.ResourceList, name corev1.ResourceName) resource.Quantity {
	return list[name]
}

func sameList(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for name, q := range a {
		other, ok := b[name]
		if !ok || q.Cmp(other) != 0 {
			return false
		}
	}
	return true
}

func checkOverhead(t *testing.T, types map[string]*cloudprovider.InstanceType, reserve func(cpu, memory resource.Quantity) catalog.Reservation) {
	t.Helper()
	if len(types) != len(fixture()) {
		t.Fatalf("%d types listed, want the %d of the fixture", len(types), len(fixture()))
	}
	ephemeral := resource.MustParse("30G")
	for name, it := range types {
		want := reserve(quantity(it.Capacity, corev1.ResourceCPU), quantity(it.Capacity, corev1.ResourceMemory)).Overhead(ephemeral)
		if it.Overhead == nil || !sameList(it.Overhead.KubeReserved, want.KubeReserved) || !sameList(it.Overhead.SystemReserved, want.SystemReserved) || !sameList(it.Overhead.EvictionThreshold, want.EvictionThreshold) {
			t.Errorf("%s overhead = %+v, want %+v", name, it.Overhead, want)
			continue
		}
		allocatable := it.Allocatable()
		for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
			expect := quantity(it.Capacity, res)
			for _, list := range []corev1.ResourceList{want.KubeReserved, want.SystemReserved, want.EvictionThreshold} {
				expect.Sub(quantity(list, res))
			}
			if got := quantity(allocatable, res); got.Cmp(expect) != 0 {
				t.Errorf("%s allocatable %s = %s, want %s", name, res, got.String(), expect.String())
			}
		}
	}
}

func TestOverheadIsTheReservationAndAllocatableIsCapacityMinusIt(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	checkOverhead(t, w.types(t, par1), catalog.Reserved)
}

func TestAnotherReservationChangesTheOverheadToo(t *testing.T) {
	variant := func(cpu, memory resource.Quantity) catalog.Reservation {
		r := catalog.Reserved(cpu, memory)
		r.KubeReserved = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("700Mi")}
		r.SystemReserved = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("150m"), corev1.ResourceMemory: resource.MustParse("300Mi")}
		r.Eviction.MemoryAvailable = resource.MustParse("500Mi")
		r.Eviction.NodeFSAvailable = 20
		return r
	}
	w := newWorld(catalog.WithReservation(variant))
	w.zone(par1, fixture())
	w.refresh(t, par1)
	types := w.types(t, par1)
	checkOverhead(t, types, variant)
	if _, ok := types[pop2]; !ok {
		t.Fatalf("%s not listed", pop2)
	}
	pop := types[pop2].Allocatable()
	if got, want := quantity(pop, corev1.ResourceCPU), resource.MustParse("1600m"); got.Cmp(want) != 0 {
		t.Fatalf("POP2-2C-8G allocatable cpu with the variant = %s, want %s", got.String(), want.String())
	}
	if got, want := quantity(pop, corev1.ResourceEphemeralStorage), resource.MustParse("24G"); got.Cmp(want) != 0 {
		t.Fatalf("POP2-2C-8G allocatable ephemeral-storage with the variant = %s, want %s", got.String(), want.String())
	}
}

func TestReservedIsTheDefaultUntilMeasured(t *testing.T) {
	r := catalog.Reserved(resource.MustParse("2"), resource.MustParse("8Gi"))
	want := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")}
	if !sameList(r.KubeReserved, want) || !sameList(r.SystemReserved, want) {
		t.Fatalf("Reserved = %+v, want kube and system reserved 100m and 256Mi (design 19.11)", r)
	}
	wantEviction := map[string]string{"memory.available": "100Mi", "nodefs.available": "10%", "imagefs.available": "15%", "nodefs.inodesFree": "5%"}
	if got := r.EvictionHard(); len(got) != len(wantEviction) || !mapsEqual(got, wantEviction) {
		t.Fatalf("EvictionHard = %v, want the kubelet defaults %v", got, wantEviction)
	}
	overhead := r.Overhead(resource.MustParse("30G"))
	if got := quantity(overhead.EvictionThreshold, corev1.ResourceEphemeralStorage); got.Cmp(resource.MustParse("3G")) != 0 {
		t.Fatalf("ephemeral-storage eviction threshold = %s, want 10%% of 30G", got.String())
	}
	if got := quantity(overhead.EvictionThreshold, corev1.ResourceMemory); got.Cmp(resource.MustParse("100Mi")) != 0 {
		t.Fatalf("memory eviction threshold = %s, want 100Mi", got.String())
	}
}

func mapsEqual(a, b map[string]string) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return len(a) == len(b)
}

func TestCapacityComesFromTheAPIAndTheRootVolume(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	pop, ok := w.types(t, par1)[pop2]
	if !ok {
		t.Fatalf("%s not listed", pop2)
	}
	want := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("2"),
		corev1.ResourceMemory:           resource.MustParse("8Gi"),
		corev1.ResourcePods:             resource.MustParse("110"),
		corev1.ResourceEphemeralStorage: resource.MustParse("30G"),
	}
	if !sameList(pop.Capacity, want) {
		t.Fatalf("capacity = %v, want %v", pop.Capacity, want)
	}
}

func TestAFailedRefreshKeepsTheLastGoodCopy(t *testing.T) {
	for _, method := range []string{"ListServersTypes", "GetServerTypesAvailability", "ListPublicCatalogProducts"} {
		t.Run(method, func(t *testing.T) {
			w := newWorld()
			w.zone(par1, fixture())
			w.refresh(t, par1)
			want := describeAll(w.types(t, par1))
			w.clock.Step(time.Minute)
			w.products = nil
			w.zone(par1, fixture()[1:])
			for _, p := range w.products {
				p.Price.RetailPrice.Nanos++
			}
			w.cloud.SetProducts(w.products)
			w.cloud.NextError(method, &scw.ResponseError{StatusCode: 500, Status: "500 Internal Server Error"})
			if err := w.catalog.Refresh(context.Background(), par1); err == nil {
				t.Fatal("Refresh succeeded through a failed call")
			}
			if got := describeAll(w.types(t, par1)); got != want {
				t.Fatalf("a failed refresh changed the catalog:\ngot  %s\nwant %s", got, want)
			}
			if at, ok := w.catalog.LastRefresh(par1); !ok || !at.Equal(t0) {
				t.Fatalf("LastRefresh = %v, %v; want the last good copy's time %v", at, ok, t0)
			}
			w.refresh(t, par1)
			if vanished := w.types(t, par1)[pop2]; vanished == nil || len(vanished.Offerings.Available()) != 0 {
				t.Fatal("a good refresh after the failure must keep the vanished type listed as not available")
			}
			if at, _ := w.catalog.LastRefresh(par1); !at.Equal(t0.Add(time.Minute)) {
				t.Fatalf("LastRefresh after a good refresh = %v", at)
			}
		})
	}
}

type short struct {
	*fake.Cloud
	method string
}

func (s *short) ListServersTypes(ctx context.Context, req *instance.ListServersTypesRequest) (*instance.ListServersTypesResponse, error) {
	resp, err := s.Cloud.ListServersTypes(ctx, req)
	if err == nil && s.method == "ListServersTypes" {
		delete(resp.Servers, pop2)
	}
	return resp, err
}

func (s *short) GetServerTypesAvailability(ctx context.Context, req *instance.GetServerTypesAvailabilityRequest) (*instance.GetServerTypesAvailabilityResponse, error) {
	resp, err := s.Cloud.GetServerTypesAvailability(ctx, req)
	if err == nil && s.method == "GetServerTypesAvailability" {
		delete(resp.Servers, pop2)
	}
	return resp, err
}

func (s *short) ListPublicCatalogProducts(ctx context.Context, req *productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest) (*productcatalog.ListPublicCatalogProductsResponse, error) {
	resp, err := s.Cloud.ListPublicCatalogProducts(ctx, req)
	if err == nil && s.method == "ListPublicCatalogProducts" {
		resp.Products = slices.DeleteFunc(resp.Products, func(p *productcatalog.PublicCatalogProduct) bool { return p.Sku == sku(pop2, par1) })
	}
	return resp, err
}

func TestAShortAnswerIsAnErrorAndKeepsTheLastGoodCopy(t *testing.T) {
	for _, method := range []string{"ListServersTypes", "GetServerTypesAvailability", "ListPublicCatalogProducts"} {
		t.Run(method, func(t *testing.T) {
			seed := newWorld()
			seed.zone(par1, fixture())
			api := &short{Cloud: seed.cloud}
			w := newWorldOn(api)
			w.refresh(t, par1)
			want := describeAll(w.types(t, par1))
			w.clock.Step(time.Minute)
			api.method = method
			if err := w.catalog.Refresh(context.Background(), par1); !errors.Is(err, catalog.ErrShortAnswer) {
				t.Errorf("Refresh with 1 of the stated %d entries missing = %v, want ErrShortAnswer", len(fixture()), err)
			}
			if got := describeAll(w.types(t, par1)); got != want {
				t.Errorf("a short answer changed the catalog:\ngot  %s\nwant %s", got, want)
			}
			if at, _ := w.catalog.LastRefresh(par1); !at.Equal(t0) {
				t.Errorf("LastRefresh = %v, want the last good copy's time %v", at, t0)
			}
		})
	}
}

func describeAll(types map[string]*cloudprovider.InstanceType) string {
	var lines []string
	for _, it := range types {
		lines = append(lines, describe(it))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func TestNoCatalogIsAnError(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	if _, err := w.catalog.InstanceTypes(context.Background(), class(par1)); !errors.Is(err, catalog.ErrNoCatalog) {
		t.Fatalf("InstanceTypes before any refresh = %v, want ErrNoCatalog", err)
	}
	w.cloud.NextError("ListServersTypes", &scw.ResponseError{StatusCode: 503, Status: "503 Service Unavailable"})
	if err := w.catalog.Refresh(context.Background(), par1); err == nil {
		t.Fatal("Refresh succeeded through a failed call")
	}
	if _, err := w.catalog.InstanceTypes(context.Background(), class(par1)); !errors.Is(err, catalog.ErrNoCatalog) {
		t.Fatalf("InstanceTypes after a failed first refresh = %v, want ErrNoCatalog", err)
	}
	if _, ok := w.catalog.LastRefresh(par1); ok {
		t.Fatal("LastRefresh reports a copy that never was")
	}
	w.refresh(t, par1)
	if _, err := w.catalog.InstanceTypes(context.Background(), class(par2)); !errors.Is(err, catalog.ErrNoCatalog) {
		t.Fatalf("InstanceTypes for a zone never refreshed = %v, want ErrNoCatalog", err)
	}
}

func TestRefreshReadsEveryPage(t *testing.T) {
	var rows []row
	var inStock []string
	stock := map[string]instance.ServerTypesAvailability{}
	for i := range 230 {
		name := fmt.Sprintf("POP2-T%03d", i)
		rows = append(rows, row{name: name, cpu: 2, ram: 8 * gib, arch: instance.ArchX86_64, nanos: int32(1_000_000 + i), unit: hour, status: available})
		stock[name] = instance.ServerTypesAvailabilityShortage
		if i%2 == 0 {
			stock[name] = instance.ServerTypesAvailabilityAvailable
			inStock = append(inStock, name)
		}
	}
	w := newWorld()
	w.zone(par1, rows)
	w.stock(par1, stock)
	w.refresh(t, par1)
	types := w.types(t, par1)
	if got := offered(types); !slices.Equal(got, fixtureNames(rows)) {
		t.Fatalf("offered %d of %d types: a page of the types was not read", len(got), len(rows))
	}
	if got := launchable(types); !slices.Equal(got, inStock) {
		t.Fatalf("launchable %d types, want the %d in stock: a page of the stock or the prices was not read", len(got), len(inStock))
	}
	calls := w.cloud.CalledWith("ListPublicCatalogProducts")
	if len(calls) != 3 {
		t.Fatalf("%d product pages read, want 3", len(calls))
	}
	for i, got := range calls {
		zone := par1
		var want any = &productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{
			Page: scw.Int32Ptr(int32(i + 1)), PageSize: scw.Uint32Ptr(100), Zone: &zone,
			ProductTypes: []productcatalog.ListPublicCatalogProductsRequestProductType{productcatalog.ListPublicCatalogProductsRequestProductTypeInstance},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("product page %d asked %+v, want only servers in %s", i+1, got, par1)
		}
	}
}

type endless struct {
	*fake.Cloud
	mu    sync.Mutex
	pages int
}

func (e *endless) ListPublicCatalogProducts(ctx context.Context, req *productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest) (*productcatalog.ListPublicCatalogProductsResponse, error) {
	e.mu.Lock()
	e.pages++
	e.mu.Unlock()
	resp, err := e.Cloud.ListPublicCatalogProducts(ctx, &productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{PageSize: req.PageSize})
	if err != nil {
		return nil, err
	}
	resp.TotalCount = math.MaxUint64
	return resp, nil
}

func TestRefreshStopsOnAnAPIThatNeverEnds(t *testing.T) {
	seed := newWorld()
	seed.zone(par1, fixture())
	api := &endless{Cloud: seed.cloud}
	w := newWorldOn(api)
	err := w.catalog.Refresh(context.Background(), par1)
	if !errors.Is(err, catalog.ErrTooManyPages) {
		t.Fatalf("Refresh against an endless API = %v, want ErrTooManyPages", err)
	}
	if api.pages > catalog.MaxPages {
		t.Fatalf("read %d pages, want at most %d", api.pages, catalog.MaxPages)
	}
}

type hung struct {
	scwapi.API
}

func (hung) ListServersTypes(ctx context.Context, _ *instance.ListServersTypesRequest) (*instance.ListServersTypesResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAHungRefreshEndsAtTheRefreshTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		err := newWorldOn(hung{}).catalog.Refresh(context.Background(), par1)
		if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || took != catalog.RefreshTimeout || took > 5*time.Minute {
			t.Fatalf("Refresh against a hung API = %v after %v, want a deadline error after %v", err, took, catalog.RefreshTimeout)
		}
	})
}

type held struct {
	*fake.Cloud
	calls            atomic.Int32
	reached, release chan struct{}
}

func (h *held) ListServersTypes(ctx context.Context, req *instance.ListServersTypesRequest) (*instance.ListServersTypesResponse, error) {
	resp, err := h.Cloud.ListServersTypes(ctx, req)
	if h.calls.Add(1) == 1 {
		close(h.reached)
		<-h.release
	}
	return resp, err
}

func TestAnOlderRefreshNeverReplacesANewerCopy(t *testing.T) {
	seed := newWorld()
	seed.zone(par1, fixture())
	api := &held{Cloud: seed.cloud, reached: make(chan struct{}), release: make(chan struct{})}
	w := newWorldOn(api)
	slow := make(chan error, 1)
	go func() { slow <- w.catalog.Refresh(context.Background(), par1) }()
	<-api.reached
	w.clock.Step(time.Minute)
	seed.products = nil
	seed.zone(par1, fixture()[1:])
	w.refresh(t, par1)
	close(api.release)
	if err := <-slow; err != nil {
		t.Fatalf("the slow refresh = %v", err)
	}
	if at, ok := w.catalog.LastRefresh(par1); !ok || !at.Equal(t0.Add(time.Minute)) {
		t.Fatalf("LastRefresh = %v, %v; want the newer copy's %v", at, ok, t0.Add(time.Minute))
	}
	if _, listed := w.types(t, par1)[pop2]; listed {
		t.Fatalf("%s is listed: a refresh that began earlier replaced the newer copy", pop2)
	}
}

func TestInstanceTypesHonorsACanceledContext(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if its, err := w.catalog.InstanceTypes(ctx, class(par1)); !errors.Is(err, context.Canceled) || its != nil {
		t.Fatalf("InstanceTypes with a canceled context = %d types, %v", len(its), err)
	}
}

func TestTheCatalogIsSafeForConcurrentUse(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 8 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			if err := w.catalog.Refresh(ctx, par1); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := w.catalog.InstanceTypes(ctx, class(par1)); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			markOffering(t, w.memory, fmt.Sprintf("TYPE-%d", i))
			w.memory.IsUnavailable(pop2, par1)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
