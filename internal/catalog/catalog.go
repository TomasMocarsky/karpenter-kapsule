package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	productcatalog "github.com/scaleway/scaleway-sdk-go/api/product_catalog/v2alpha1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/clock"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/scwapi"
)

const (
	MaxPages       = 500
	RefreshTimeout = 2 * time.Minute
	perPage        = 100
	maxPods        = 110
	minCPU         = 2
	minMemory      = 4 << 30
	windows        = "-WIN"
	currency       = "EUR"
)

var (
	ErrNoCatalog    = errors.New("no instance type catalog for this zone yet")
	ErrNoPrices     = errors.New("no instance type has a price above zero")
	ErrTooManyPages = errors.New("the API kept returning pages")
	ErrShortAnswer  = errors.New("the API sent fewer entries than it stated")
	ErrNoZone       = errors.New("a stock-out mark needs a zone")
)

var sellable = map[productcatalog.PublicCatalogProductStatus]bool{
	productcatalog.PublicCatalogProductStatusGeneralAvailability: true,
}

var perHour = map[productcatalog.PublicCatalogProductUnitOfMeasureCountableUnit]float64{
	productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitHour:   1,
	productcatalog.PublicCatalogProductUnitOfMeasureCountableUnitMinute: 60,
}

type Option func(*Catalog)

func WithReservation(reserve func(cpu, memory resource.Quantity) Reservation) Option {
	return func(c *Catalog) {
		c.reserve = reserve
	}
}

type Catalog struct {
	api         scwapi.API
	clock       clock.PassiveClock
	unavailable *Unavailable
	reserve     func(cpu, memory resource.Quantity) Reservation
	mu          sync.RWMutex
	zones       map[scw.Zone]*snapshot
	learned     map[sizeKey]nodeSize
}

type snapshot struct {
	zone      scw.Zone
	region    scw.Region
	at        time.Time
	stockAt   time.Time
	names     []string
	types     map[string]*instance.ServerType
	stock     map[string]instance.ServerTypesAvailability
	prices    map[string]float64
	lastKnown map[string]float64
}

func New(api scwapi.API, clk clock.PassiveClock, u *Unavailable, opts ...Option) *Catalog {
	c := &Catalog{api: api, clock: clk, unavailable: u, reserve: Reserved, zones: map[scw.Zone]*snapshot{}, learned: map[sizeKey]nodeSize{}}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func (c *Catalog) Refresh(ctx context.Context, zone scw.Zone) error {
	ctx, cancel := context.WithTimeout(ctx, RefreshTimeout)
	defer cancel()
	snap, err := c.fetch(ctx, zone)
	if err != nil {
		return fmt.Errorf("refresh the instance type catalog of %s: %w", zone, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.zones[zone]; !ok || !old.at.After(snap.at) {
		if ok {
			lastKnown := maps.Clone(old.lastKnown)
			maps.Copy(lastKnown, snap.lastKnown)
			snap.lastKnown = lastKnown
			keepVanished(old, snap)
		}
		c.zones[zone] = snap
	}
	return nil
}

func (c *Catalog) LastRefresh(zone scw.Zone) (time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snap, ok := c.zones[zone]
	if !ok {
		return time.Time{}, false
	}
	return snap.at, true
}

func (c *Catalog) InstanceTypes(ctx context.Context, class *v1alpha1.ScalewayNodeClass) ([]*cloudprovider.InstanceType, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list instance types: %w", err)
	}
	zone := scw.Zone(class.Spec.Zone)
	c.mu.RLock()
	snap, ok := c.zones[zone]
	c.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoCatalog, zone)
	}
	ephemeral := *resource.NewQuantity(int64(class.Spec.RootVolume.SizeGB)*1_000_000_000, resource.DecimalSI)
	out := make([]*cloudprovider.InstanceType, 0, len(snap.names))
	for _, name := range snap.names {
		out = append(out, c.instanceType(snap, name, ephemeral))
	}
	return out, nil
}

func (c *Catalog) instanceType(snap *snapshot, name string, ephemeral resource.Quantity) *cloudprovider.InstanceType {
	st := snap.types[name]
	cpu := *resource.NewQuantity(int64(st.Ncpus), resource.DecimalSI)
	memory := bytesOf(st.RAM)
	var offerings cloudprovider.Offerings
	if eligible(name, st) {
		_, onSale := snap.prices[st.Sku]
		offerings = append(offerings, &cloudprovider.Offering{
			Requirements: scheduling.NewLabelRequirements(map[string]string{
				corev1.LabelTopologyZone:    string(snap.zone),
				karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
			}),
			Price:     snap.lastKnown[st.Sku],
			Available: onSale && snap.stock[name] != instance.ServerTypesAvailabilityShortage && !c.unavailable.IsUnavailable(name, snap.zone),
		})
	}
	return &cloudprovider.InstanceType{
		Name:         name,
		Requirements: requirements(snap, name, st, offerings),
		Offerings:    offerings,
		Capacity: corev1.ResourceList{
			corev1.ResourceCPU:              cpu,
			corev1.ResourceMemory:           memory,
			corev1.ResourcePods:             *resource.NewQuantity(maxPods, resource.DecimalSI),
			corev1.ResourceEphemeralStorage: ephemeral,
		},
		Overhead: c.reserve(cpu, memory).Overhead(ephemeral),
	}
}

func requirements(snap *snapshot, name string, st *instance.ServerType, offerings cloudprovider.Offerings) scheduling.Requirements {
	var zones, capacityTypes []string
	for _, o := range offerings.Available() {
		zones = append(zones, o.Zone())
		capacityTypes = append(capacityTypes, o.CapacityType())
	}
	return scheduling.NewRequirements(
		scheduling.NewRequirement(corev1.LabelInstanceTypeStable, corev1.NodeSelectorOpIn, name),
		scheduling.NewRequirement(corev1.LabelArchStable, corev1.NodeSelectorOpIn, arches(st.Arch)...),
		scheduling.NewRequirement(corev1.LabelOSStable, corev1.NodeSelectorOpIn, string(corev1.Linux)),
		scheduling.NewRequirement(corev1.LabelTopologyRegion, corev1.NodeSelectorOpIn, string(snap.region)),
		scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zones...),
		scheduling.NewRequirement(karpv1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, capacityTypes...),
		scheduling.NewRequirement(corev1.LabelWindowsBuild, corev1.NodeSelectorOpDoesNotExist),
	)
}

func eligible(name string, st *instance.ServerType) bool {
	switch {
	case st.EndOfService:
		return false
	case strings.HasSuffix(strings.ToUpper(name), windows):
		return false
	case st.Ncpus < minCPU || st.RAM < minMemory:
		return false
	}
	return len(arches(st.Arch)) == 1
}

func arches(arch instance.Arch) []string {
	switch arch {
	case instance.ArchX86_64:
		return []string{karpv1.ArchitectureAmd64}
	case instance.ArchArm64:
		return []string{karpv1.ArchitectureArm64}
	}
	return nil
}

func bytesOf(n uint64) resource.Quantity {
	if n > math.MaxInt64 {
		n = math.MaxInt64
	}
	return *resource.NewQuantity(int64(n), resource.BinarySI)
}

func (c *Catalog) fetch(ctx context.Context, zone scw.Zone) (*snapshot, error) {
	region, err := zone.Region()
	if err != nil {
		return nil, fmt.Errorf("zone: %w", err)
	}
	snap := &snapshot{
		zone: zone, region: region, at: c.clock.Now(), stockAt: c.clock.Now(),
		types:     map[string]*instance.ServerType{},
		stock:     map[string]instance.ServerTypesAvailability{},
		prices:    map[string]float64{},
		lastKnown: map[string]float64{},
	}
	if err := c.readTypes(ctx, snap); err != nil {
		return nil, err
	}
	if err := c.readStock(ctx, snap); err != nil {
		return nil, err
	}
	if err := c.readPrices(ctx, snap); err != nil {
		return nil, err
	}
	if len(snap.prices) == 0 {
		return nil, ErrNoPrices
	}
	snap.names = slices.Sorted(maps.Keys(snap.types))
	return snap, nil
}

func (c *Catalog) readTypes(ctx context.Context, snap *snapshot) error {
	var seen uint64
	return eachPage(func(page int32) (bool, error) {
		resp, err := c.api.ListServersTypes(ctx, &instance.ListServersTypesRequest{Zone: snap.zone, Page: &page, PerPage: scw.Uint32Ptr(perPage)})
		if err != nil {
			return false, err
		}
		for name, st := range resp.Servers {
			seen++
			if st != nil {
				snap.types[name] = st
			}
		}
		return more(len(resp.Servers), seen, uint64(resp.TotalCount))
	})
}

func (c *Catalog) readStock(ctx context.Context, snap *snapshot) error {
	var seen uint64
	return eachPage(func(page int32) (bool, error) {
		resp, err := c.api.GetServerTypesAvailability(ctx, &instance.GetServerTypesAvailabilityRequest{Zone: snap.zone, Page: &page, PerPage: scw.Uint32Ptr(perPage)})
		if err != nil {
			return false, err
		}
		for name, stock := range resp.Servers {
			seen++
			if stock != nil {
				snap.stock[name] = stock.Availability
			}
		}
		return more(len(resp.Servers), seen, uint64(resp.TotalCount))
	})
}

func (c *Catalog) readPrices(ctx context.Context, snap *snapshot) error {
	wanted := map[string]bool{}
	for _, st := range snap.types {
		if st.Sku != "" {
			wanted[st.Sku] = true
		}
	}
	ambiguous := map[string]bool{}
	var seen uint64
	err := eachPage(func(page int32) (bool, error) {
		resp, err := c.api.ListPublicCatalogProducts(ctx, &productcatalog.PublicCatalogAPIListPublicCatalogProductsRequest{
			Page:         &page,
			PageSize:     scw.Uint32Ptr(perPage),
			Zone:         &snap.zone,
			ProductTypes: []productcatalog.ListPublicCatalogProductsRequestProductType{productcatalog.ListPublicCatalogProductsRequestProductTypeInstance},
		})
		if err != nil {
			return false, err
		}
		for _, p := range resp.Products {
			seen++
			if p == nil || !wanted[p.Sku] {
				continue
			}
			price, ok := hourly(p)
			if !ok {
				continue
			}
			if !sellable[p.Status] {
				snap.lastKnown[p.Sku] = price
				continue
			}
			if old, twice := snap.prices[p.Sku]; twice && old != price {
				ambiguous[p.Sku] = true
			}
			snap.prices[p.Sku] = price
		}
		return more(len(resp.Products), seen, resp.TotalCount)
	})
	for sku := range ambiguous {
		delete(snap.prices, sku)
	}
	maps.Copy(snap.lastKnown, snap.prices)
	return err
}

func hourly(p *productcatalog.PublicCatalogProduct) (float64, bool) {
	switch {
	case p.Price == nil || p.Price.RetailPrice == nil || p.Price.RetailPrice.CurrencyCode != currency:
		return 0, false
	case p.UnitOfMeasure == nil || p.UnitOfMeasure.Size != 1:
		return 0, false
	}
	factor, ok := perHour[p.UnitOfMeasure.Unit]
	if !ok {
		return 0, false
	}
	price := p.Price.RetailPrice.ToFloat() * factor
	if price <= 0 {
		return 0, false
	}
	return price, true
}

func more(entries int, seen, total uint64) (bool, error) {
	if entries == 0 && seen < total {
		return false, fmt.Errorf("%w: %d of %d", ErrShortAnswer, seen, total)
	}
	return seen < total, nil
}

func eachPage(fetch func(page int32) (bool, error)) error {
	for page := int32(1); page <= MaxPages; page++ {
		more, err := fetch(page)
		if err != nil || !more {
			return err
		}
	}
	return fmt.Errorf("%w: more than %d", ErrTooManyPages, MaxPages)
}
