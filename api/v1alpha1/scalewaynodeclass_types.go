package v1alpha1

import (
	"github.com/awslabs/operatorpkg/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const BootstrapKubeadm = "kubeadm"

type ScalewayNodeClassSpec struct {
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^[a-z]{2}-[a-z]{3}-[1-9]$`
	Zone string `json:"zone"`

	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-z0-9]+(_[a-z0-9]+)*|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`
	Image string `json:"image"`

	SecurityGroupID UUID `json:"securityGroupID"`

	PrivateNetworkID UUID `json:"privateNetworkID"`

	// +kubebuilder:validation:XValidation:rule="!self",message="must not be true: nodes get no public IPv4 address"
	PublicIP bool `json:"publicIP,omitempty"`

	// +kubebuilder:default={}
	RootVolume RootVolume `json:"rootVolume,omitempty"`

	// +kubebuilder:default={}
	Bootstrap Bootstrap `json:"bootstrap,omitempty"`

	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.all(t, !t.startsWith('noprefix=') && !t.startsWith('taint=') && !t.startsWith('karpenter-'))",message="a tag must not start with noprefix= or taint=, and its key must not start with karpenter-"
	Tags []Tag `json:"tags,omitempty"`
}

// +kubebuilder:validation:MaxLength=36
// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
type UUID string

// +kubebuilder:validation:MaxLength=127
// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?=([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$`
type Tag string

type RootVolume struct {
	// +kubebuilder:default=30
	SizeGB VolumeSizeGB `json:"sizeGB,omitempty"`
}

// +kubebuilder:validation:Minimum=20
// +kubebuilder:validation:Maximum=10000
type VolumeSizeGB int32

type Bootstrap struct {
	// +kubebuilder:validation:Enum=kubeadm
	// +kubebuilder:default=kubeadm
	Type string `json:"type,omitempty"`
}

type ScalewayNodeClassStatus struct {
	// +listType=map
	// +listMapKey=type
	Conditions []status.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
type ScalewayNodeClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ScalewayNodeClassSpec   `json:"spec"`
	Status ScalewayNodeClassStatus `json:"status,omitempty"`
}

type ScalewayNodeClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScalewayNodeClass `json:"items"`
}

func (in *ScalewayNodeClass) StatusConditions(opts ...status.ForOption) status.ConditionSet {
	return status.NewReadyConditions().For(in, opts...)
}

func (in *ScalewayNodeClass) GetConditions() []status.Condition {
	return in.Status.Conditions
}

func (in *ScalewayNodeClass) SetConditions(conditions []status.Condition) {
	in.Status.Conditions = conditions
}

func (in *ScalewayNodeClass) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

func (in *ScalewayNodeClassList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
