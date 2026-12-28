// +kubebuilder:object:generate=true
// +groupName=autoscaling.pepecloud.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
)

var SchemeGroupVersion = schema.GroupVersion{Group: "autoscaling.pepecloud.io", Version: "v1alpha1"}

func init() {
	scheme.Scheme.AddKnownTypes(SchemeGroupVersion, &ScalewayNodeClass{}, &ScalewayNodeClassList{}, &KapsuleNodeClass{}, &KapsuleNodeClassList{})
	metav1.AddToGroupVersion(scheme.Scheme, SchemeGroupVersion)
}
