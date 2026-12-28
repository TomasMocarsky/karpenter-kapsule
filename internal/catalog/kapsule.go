package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
)

const (
	VolumeDriver      = "csi.scaleway.com"
	maxVolumes        = 15
	hiddenMemory      = 1024 << 20
	reservedMemory    = 1124 << 20
	reservedMilliCPU  = 200
	diskPercent       = 85
	diskEvictPercent  = 10
	gigabyte          = 1_000_000_000
	hiddenMemoryShare = 10
)

type sizeKey struct {
	name string
	disk int32
}

type nodeSize struct {
	capacity    corev1.ResourceList
	allocatable corev1.ResourceList
}

func Normalize(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "_", "-"))
}

func (c *Catalog) KapsuleTypes(class *v1alpha1.KapsuleNodeClass) ([]*cloudprovider.InstanceType, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var snaps []*snapshot
	names := map[string]*instance.ServerType{}
	for _, zone := range class.Spec.Zones {
		snap, ok := c.zones[scw.Zone(zone.Name)]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNoCatalog, zone.Name)
		}
		snaps = append(snaps, snap)
		for name, st := range snap.types {
			if listed(name, st) {
				names[name] = st
			}
		}
	}
	out := make([]*cloudprovider.InstanceType, 0, len(names))
	for _, name := range slices.Sorted(maps.Keys(names)) {
		var offerings cloudprovider.Offerings
		for _, snap := range snaps {
			if st, ok := snap.types[name]; ok && listed(name, st) {
				offerings = append(offerings, c.kapsuleOffering(snap, name, st))
			}
		}
		size := c.kapsuleSize(name, names[name], int32(class.Spec.RootVolume.SizeGB))
		overhead := corev1.ResourceList{}
		for key, total := range size.capacity {
			if free, ok := size.allocatable[key]; ok {
				total = total.DeepCopy()
				total.Sub(free)
				overhead[key] = total
			}
		}
		out = append(out, &cloudprovider.InstanceType{
			Name:                   name,
			Requirements:           requirements(snaps[0], name, names[name], offerings),
			Offerings:              offerings,
			Capacity:               size.capacity,
			VolumeAttachmentLimits: map[string]int{VolumeDriver: maxVolumes},
			Overhead:               &cloudprovider.InstanceTypeOverhead{KubeReserved: overhead},
		})
	}
	return out, nil
}

func (c *Catalog) kapsuleOffering(snap *snapshot, name string, st *instance.ServerType) *cloudprovider.Offering {
	_, onSale := snap.prices[st.Sku]
	stock, known := snap.stock[name]
	return &cloudprovider.Offering{
		Requirements: scheduling.NewLabelRequirements(map[string]string{
			corev1.LabelTopologyZone:    string(snap.zone),
			karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
		}),
		Price:     snap.lastKnown[st.Sku],
		Available: onSale && !st.EndOfService && known && stock != instance.ServerTypesAvailabilityShortage && !c.unavailable.IsUnavailable(name, snap.zone),
	}
}

func (c *Catalog) kapsuleSize(name string, st *instance.ServerType, disk int32) nodeSize {
	if size, ok := c.learned[sizeKey{name: Normalize(name), disk: disk}]; ok {
		return nodeSize{capacity: size.capacity.DeepCopy(), allocatable: size.allocatable.DeepCopy()}
	}
	nominal := bytesOf(st.RAM)
	memory := nominal.Value() - max(nominal.Value()/hiddenMemoryShare, hiddenMemory)
	storage := int64(disk) * gigabyte * diskPercent / 100
	cpu := int64(st.Ncpus) * 1000
	return nodeSize{
		capacity: corev1.ResourceList{
			corev1.ResourceCPU:              *resource.NewMilliQuantity(cpu, resource.DecimalSI),
			corev1.ResourceMemory:           *resource.NewQuantity(memory, resource.BinarySI),
			corev1.ResourcePods:             *resource.NewQuantity(maxPods, resource.DecimalSI),
			corev1.ResourceEphemeralStorage: *resource.NewQuantity(storage, resource.DecimalSI),
		},
		allocatable: corev1.ResourceList{
			corev1.ResourceCPU:              *resource.NewMilliQuantity(cpu-reservedMilliCPU, resource.DecimalSI),
			corev1.ResourceMemory:           *resource.NewQuantity(memory-reservedMemory, resource.BinarySI),
			corev1.ResourcePods:             *resource.NewQuantity(maxPods, resource.DecimalSI),
			corev1.ResourceEphemeralStorage: *resource.NewQuantity(storage-storage*diskEvictPercent/100, resource.DecimalSI),
		},
	}
}

func (c *Catalog) Learn(name string, diskGB int32, node corev1.NodeStatus) {
	key := sizeKey{name: Normalize(name), disk: diskGB}
	seen := nodeSize{capacity: corev1.ResourceList{}, allocatable: corev1.ResourceList{}}
	for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourcePods, corev1.ResourceEphemeralStorage} {
		total, free := node.Capacity[r], node.Allocatable[r]
		if total.Sign() <= 0 || free.Sign() <= 0 {
			return
		}
		seen.capacity[r], seen.allocatable[r] = total.DeepCopy(), free.DeepCopy()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.learned[key]; ok {
		keepSmaller(seen.capacity, old.capacity)
		keepSmaller(seen.allocatable, old.allocatable)
	}
	c.learned[key] = seen
}

func keepSmaller(into, other corev1.ResourceList) {
	for key, value := range other {
		if value.Cmp(into[key]) < 0 {
			into[key] = value
		}
	}
}

func (c *Catalog) RefreshStock(ctx context.Context, zone scw.Zone) error {
	ctx, cancel := context.WithTimeout(ctx, RefreshTimeout)
	defer cancel()
	fresh := &snapshot{zone: zone, stock: map[string]instance.ServerTypesAvailability{}}
	if err := c.readStock(ctx, fresh); err != nil {
		return fmt.Errorf("refresh the stock of %s: %w", zone, err)
	}
	if len(fresh.stock) == 0 {
		return fmt.Errorf("refresh the stock of %s: %w", zone, ErrShortAnswer)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	old, ok := c.zones[zone]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoCatalog, zone)
	}
	next := *old
	next.stock, next.stockAt = fresh.stock, c.clock.Now()
	c.zones[zone] = &next
	return nil
}

func (c *Catalog) LastStock(zone scw.Zone) time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if snap, ok := c.zones[zone]; ok {
		return snap.stockAt
	}
	return time.Time{}
}

func (c *Catalog) SetAside(name string, zone scw.Zone, ttl time.Duration) {
	c.unavailable.mark(mark{instanceType: name, zone: zone}, ttl)
}

func listed(name string, st *instance.ServerType) bool {
	switch {
	case strings.HasSuffix(Normalize(name), windows):
		return false
	case st.Gpu != nil && *st.Gpu > 0:
		return false
	case st.Ncpus < minCPU || st.RAM < minMemory:
		return false
	}
	return len(arches(st.Arch)) == 1
}

func keepVanished(old, snap *snapshot) {
	for name, st := range old.types {
		if _, ok := snap.types[name]; !ok {
			snap.types[name] = st
			delete(snap.prices, st.Sku)
			snap.stock[name] = instance.ServerTypesAvailabilityShortage
		}
	}
	snap.names = slices.Sorted(maps.Keys(snap.types))
}

func (c *Catalog) SetAsideEverywhere(name string, ttl time.Duration) {
	c.unavailable.MarkType(name, ttl)
}

func (c *Catalog) KapsuleType(name string, zone scw.Zone, diskGB int32) (*cloudprovider.InstanceType, error) {
	class := &v1alpha1.KapsuleNodeClass{Spec: v1alpha1.KapsuleNodeClassSpec{
		Zones:      []v1alpha1.KapsuleZone{{Name: string(zone)}},
		RootVolume: v1alpha1.KapsuleRootVolume{SizeGB: v1alpha1.VolumeSizeGB(diskGB)},
	}}
	types, err := c.KapsuleTypes(class)
	if err != nil {
		return nil, err
	}
	for _, it := range types {
		if Normalize(it.Name) == Normalize(name) {
			return it, nil
		}
	}
	return nil, fmt.Errorf("%w: type %s in %s", ErrNoCatalog, name, zone)
}
