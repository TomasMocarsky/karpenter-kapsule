package catalog_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	instance "github.com/scaleway/scaleway-sdk-go/api/instance/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/catalog"
)

func kapsuleClass(sizeGB int32, zones ...scw.Zone) *v1alpha1.KapsuleNodeClass {
	class := &v1alpha1.KapsuleNodeClass{}
	for _, zone := range zones {
		class.Spec.Zones = append(class.Spec.Zones, v1alpha1.KapsuleZone{Name: string(zone)})
	}
	class.Spec.RootVolume = v1alpha1.KapsuleRootVolume{Type: "sbs_5k", SizeGB: v1alpha1.VolumeSizeGB(sizeGB)}
	return class
}

func (w *world) kapsule(t *testing.T, class *v1alpha1.KapsuleNodeClass) map[string]*cloudprovider.InstanceType {
	t.Helper()
	its, err := w.catalog.KapsuleTypes(class)
	if err != nil {
		t.Fatalf("KapsuleTypes: %v", err)
	}
	out := map[string]*cloudprovider.InstanceType{}
	for _, it := range its {
		out[it.Name] = it
	}
	return out
}

func availableIn(it *cloudprovider.InstanceType) []string {
	out := []string{}
	for _, o := range it.Offerings.Available() {
		out = append(out, o.Zone())
	}
	slices.Sort(out)
	return out
}

func TestKapsuleOffersEachTypeInEachZoneOfTheClass(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.zone(par2, fixture())
	if _, err := w.catalog.KapsuleTypes(kapsuleClass(50, par1)); !errors.Is(err, catalog.ErrNoCatalog) {
		t.Fatalf("before the first read: %v, want ErrNoCatalog", err)
	}
	w.refresh(t, par1, par2)
	types := w.kapsule(t, kapsuleClass(50, par1, par2))
	if got := availableIn(types[pop2]); !slices.Equal(got, []string{string(par1), string(par2)}) {
		t.Errorf("%s is available in %q", pop2, got)
	}
	for _, small := range []string{"STARDUST1-S", "DEV1-S", "PLAY2-PICO", "POP2-2C-8G-WIN", "ARM-UNKNOWN-4C"} {
		if types[small] != nil {
			t.Errorf("%s is listed", small)
		}
	}
	for _, retired := range []string{"GP1-XS", "START1-M"} {
		if types[retired] == nil || len(types[retired].Offerings) != 2 || len(availableIn(types[retired])) != 0 {
			t.Errorf("%s must stay listed as not available: %+v", retired, types[retired])
		}
	}
	if types[pop2].VolumeAttachmentLimits[catalog.VolumeDriver] != 15 {
		t.Errorf("volume limits = %v", types[pop2].VolumeAttachmentLimits)
	}
}

func TestKapsuleListsNoGPUTypes(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	gpu := uint64(1)
	w.cloud.SetServerTypes(par1, map[string]*instance.ServerType{
		"GPU-3070-S": {Ncpus: 8, RAM: 16 * gib, Arch: instance.ArchX86_64, Gpu: &gpu, Sku: sku(pop2, par1)},
		pop2:         {Ncpus: 2, RAM: 8 * gib, Arch: instance.ArchX86_64, Sku: sku(pop2, par1)},
	})
	w.refresh(t, par1)
	if types := w.kapsule(t, kapsuleClass(50, par1)); len(types) != 1 || types[pop2] == nil {
		t.Fatalf("types = %v, want %s only", types, pop2)
	}
}

func TestAStockRefreshChangesTheStockOnly(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	w.cloud.SetProducts(nil)
	w.clock.Step(5 * time.Minute)
	w.stock(par1, map[string]instance.ServerTypesAvailability{pop2: instance.ServerTypesAvailabilityShortage, "BASIC2-A2C-4G": instance.ServerTypesAvailabilityScarce})
	if err := w.catalog.RefreshStock(t.Context(), par1); err != nil {
		t.Fatalf("RefreshStock: %v", err)
	}
	types := w.kapsule(t, kapsuleClass(50, par1))
	if len(availableIn(types[pop2])) != 0 || len(availableIn(types["BASIC2-A2C-4G"])) != 1 || len(availableIn(types["COPARM1-2C-8G"])) != 0 {
		t.Errorf("stock was not taken over")
	}
	if !w.catalog.LastStock(par1).Equal(w.clock.Now()) {
		t.Errorf("LastStock = %s", w.catalog.LastStock(par1))
	}
	w.stock(par1, nil)
	if err := w.catalog.RefreshStock(t.Context(), par1); err == nil {
		t.Error("an empty stock answer is accepted")
	}
	if len(availableIn(w.kapsule(t, kapsuleClass(50, par1))["BASIC2-A2C-4G"])) != 1 {
		t.Error("a failed refresh changed the stock")
	}
}

func TestATypeNeverVanishesFromTheList(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	w.cloud.SetServerTypes(par1, map[string]*instance.ServerType{"BASIC2-A2C-4G": {Ncpus: 2, RAM: 4 * gib, Arch: instance.ArchX86_64, Sku: sku("BASIC2-A2C-4G", par1)}})
	w.clock.Step(12 * time.Hour)
	w.refresh(t, par1)
	types := w.kapsule(t, kapsuleClass(50, par1))
	if types[pop2] == nil || len(types[pop2].Offerings) != 1 || len(availableIn(types[pop2])) != 0 || len(availableIn(types["BASIC2-A2C-4G"])) != 1 {
		t.Fatalf("%s = %+v, want it listed as not available", pop2, types[pop2])
	}
}

func TestTheFirstNodeSizeIsNeverAboveAMeasuredOne(t *testing.T) {
	measured := map[string]struct {
		cpu       uint32
		ramGiB    uint64
		memoryMiB int64
	}{"PRO2-XXS": {2, 8, 6300}, "PRO2-XS": {4, 16, 14351}, "PRO2-S": {8, 32, 29942}, "PRO2-M": {16, 64, 61123}}
	w := newWorld()
	var rows []row
	for name, m := range measured {
		rows = append(rows, row{name: name, cpu: m.cpu, ram: m.ramGiB * gib, arch: instance.ArchX86_64, nanos: 50_000_000, unit: hour, status: available})
	}
	w.zone(par1, rows)
	w.refresh(t, par1)
	types := w.kapsule(t, kapsuleClass(20, par1))
	for name, m := range measured {
		free := types[name].Allocatable()
		if got := free.Memory().Value() >> 20; got > m.memoryMiB || got < m.memoryMiB*9/10 {
			t.Errorf("%s: %d MiB, measured %d", name, got, m.memoryMiB)
		}
		if got := free.StorageEphemeral().Value(); got > 18_200_000_000 || got < 14_000_000_000 {
			t.Errorf("%s: %d bytes of disk, measured 18.2 GB", name, got)
		}
		if got := free.Cpu().MilliValue(); got != int64(m.cpu)*1000-200 {
			t.Errorf("%s: %dm CPU", name, got)
		}
	}
}

func TestARealNodeReplacesTheEstimateAndTheSmallestCounts(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.refresh(t, par1)
	node := func(capacity, allocatable string) corev1.NodeStatus {
		list := func(memory string) corev1.ResourceList {
			return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse(memory), corev1.ResourcePods: resource.MustParse("110"), corev1.ResourceEphemeralStorage: resource.MustParse("40G")}
		}
		return corev1.NodeStatus{Capacity: list(capacity), Allocatable: list(allocatable)}
	}
	memory := func(disk int32) string {
		free := w.kapsule(t, kapsuleClass(disk, par1))[pop2].Allocatable()
		return free.Memory().String()
	}
	estimate := memory(50)
	w.catalog.Learn("pop2_2c_8g", 50, corev1.NodeStatus{})
	if memory(50) != estimate {
		t.Fatal("a node without sizes changed the estimate")
	}
	w.catalog.Learn("pop2_2c_8g", 50, node("7Gi", "5Gi"))
	w.catalog.Learn(pop2, 50, node("7Gi", "6Gi"))
	if memory(50) != "5Gi" || memory(100) != estimate {
		t.Fatalf("memory = %s with 50 GB and %s with 100 GB, want 5Gi and the estimate %s", memory(50), memory(100), estimate)
	}
}

func TestATypeSetAsideComesBack(t *testing.T) {
	w := newWorld()
	w.zone(par1, fixture())
	w.zone(par2, fixture())
	w.refresh(t, par1, par2)
	w.catalog.SetAside(pop2, par1, 15*time.Minute)
	class := kapsuleClass(50, par1, par2)
	if got := availableIn(w.kapsule(t, class)[pop2]); !slices.Equal(got, []string{string(par2)}) {
		t.Fatalf("available in %q, want %s only", got, par2)
	}
	w.clock.Step(15 * time.Minute)
	if got := availableIn(w.kapsule(t, class)[pop2]); len(got) != 2 {
		t.Fatalf("available in %q after 15 minutes", got)
	}
}
