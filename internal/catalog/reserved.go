package catalog

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
)

type Eviction struct {
	MemoryAvailable  resource.Quantity
	NodeFSAvailable  int64
	ImageFSAvailable int64
	NodeFSInodesFree int64
}

type Reservation struct {
	KubeReserved   corev1.ResourceList
	SystemReserved corev1.ResourceList
	Eviction       Eviction
}

func Reserved(_, _ resource.Quantity) Reservation {
	return Reservation{
		KubeReserved:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
		SystemReserved: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
		Eviction:       Eviction{MemoryAvailable: resource.MustParse("100Mi"), NodeFSAvailable: 10, ImageFSAvailable: 15, NodeFSInodesFree: 5},
	}
}

func (r Reservation) EvictionHard() map[string]string {
	return map[string]string{
		"memory.available":  r.Eviction.MemoryAvailable.String(),
		"nodefs.available":  percent(r.Eviction.NodeFSAvailable),
		"imagefs.available": percent(r.Eviction.ImageFSAvailable),
		"nodefs.inodesFree": percent(r.Eviction.NodeFSInodesFree),
	}
}

func (r Reservation) Overhead(ephemeralStorage resource.Quantity) *cloudprovider.InstanceTypeOverhead {
	return &cloudprovider.InstanceTypeOverhead{
		KubeReserved:   r.KubeReserved.DeepCopy(),
		SystemReserved: r.SystemReserved.DeepCopy(),
		EvictionThreshold: corev1.ResourceList{
			corev1.ResourceMemory:           r.Eviction.MemoryAvailable.DeepCopy(),
			corev1.ResourceEphemeralStorage: *resource.NewQuantity(ephemeralStorage.Value()*r.Eviction.NodeFSAvailable/100, resource.DecimalSI),
		},
	}
}

func percent(n int64) string {
	return fmt.Sprintf("%d%%", n)
}
