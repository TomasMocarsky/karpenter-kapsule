package v1alpha1

import (
	"github.com/awslabs/operatorpkg/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type KapsuleNodeClassSpec struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3

	// +listType=map
	// +listMapKey=name
	Zones []KapsuleZone `json:"zones"`

	// +kubebuilder:default={}
	RootVolume KapsuleRootVolume `json:"rootVolume,omitempty"`

	PublicIP bool `json:"publicIP,omitempty"`

	Tags KapsuleTags `json:"tags,omitempty"`
}

type KapsuleZone struct {
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^[a-z]{2}-[a-z]{3}-[1-9]$`
	Name string `json:"name"`

	SecurityGroupID UUID `json:"securityGroupID"`
}

type KapsuleRootVolume struct {
	// +kubebuilder:validation:Enum=sbs_5k;sbs_15k
	// +kubebuilder:default=sbs_5k
	Type string `json:"type,omitempty"`

	// +kubebuilder:default=50
	SizeGB VolumeSizeGB `json:"sizeGB,omitempty"`
}

// +kubebuilder:validation:MaxItems=32
// +kubebuilder:validation:XValidation:rule="self.all(t, !t.startsWith('noprefix=') && !t.startsWith('taint=') && !t.startsWith('karpenter-') && !t.startsWith('AUTHORIZED_KEY='))",message="a tag must not start with noprefix=, taint= or AUTHORIZED_KEY=, and its key must not start with karpenter-"
type KapsuleTags []Tag

type KapsuleNodeClassStatus struct {
	// +listType=map
	// +listMapKey=type
	Conditions []status.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
type KapsuleNodeClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KapsuleNodeClassSpec   `json:"spec"`
	Status KapsuleNodeClassStatus `json:"status,omitempty"`
}

type KapsuleNodeClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []KapsuleNodeClass `json:"items"`
}

func (in *KapsuleNodeClass) StatusConditions(opts ...status.ForOption) status.ConditionSet {
	return status.NewReadyConditions().For(in, opts...)
}

func (in *KapsuleNodeClass) GetConditions() []status.Condition {
	return in.Status.Conditions
}

func (in *KapsuleNodeClass) SetConditions(conditions []status.Condition) {
	in.Status.Conditions = conditions
}

func (in *KapsuleNodeClass) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

func (in *KapsuleNodeClassList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
