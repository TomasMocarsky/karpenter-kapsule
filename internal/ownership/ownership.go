package ownership

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
)

const (
	KeyCluster      = "karpenter-cluster"
	KeyClusterUID   = "karpenter-cluster-uid"
	KeyNodeClaim    = "karpenter-nodeclaim"
	KeyNodeClaimUID = "karpenter-nodeclaim-uid"
	KeyNodePool     = "karpenter-nodepool"
	KeyNodeClass    = "karpenter-nodeclass"
)

const (
	TagPattern   = `^[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?=([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$`
	TagMaxLength = 127
	kubeSystem   = "kube-system"
)

var (
	ErrClusterName  = errors.New("the cluster name must be a Kubernetes label value of 1 to 63 characters")
	ErrNoClusterUID = errors.New("the kube-system namespace has no UID")
	ErrClassTag     = errors.New("NodeClass tag refused")
	ErrOwnershipTag = errors.New("an ownership tag has no valid value")
)

var (
	tagSyntax        = regexp.MustCompile(TagPattern)
	uuidSyntax       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	reservedPrefixes = []string{"noprefix=", "taint=", "karpenter-"}
)

type Identity struct {
	ClusterName string
	ClusterUID  types.UID
}

func ReadIdentity(ctx context.Context, r client.Reader, clusterName string) (Identity, error) {
	if clusterName == "" || len(validation.IsValidLabelValue(clusterName)) > 0 {
		return Identity{}, ErrClusterName
	}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: kubeSystem}, ns); err != nil {
		return Identity{}, fmt.Errorf("read the %s namespace for the cluster UID: %w", kubeSystem, err)
	}
	if ns.UID == "" {
		return Identity{}, ErrNoClusterUID
	}
	return Identity{ClusterName: clusterName, ClusterUID: ns.UID}, nil
}

func Tags(id Identity, nc *karpv1.NodeClaim, classTags []v1alpha1.Tag) ([]string, error) {
	var class string
	if nc.Spec.NodeClassRef != nil {
		class = nc.Spec.NodeClassRef.Name
	}
	tags := []string{
		KeyCluster + "=" + id.ClusterName,
		KeyClusterUID + "=" + string(id.ClusterUID),
		KeyNodeClaim + "=" + nc.Name,
		KeyNodeClaimUID + "=" + string(nc.UID),
		KeyNodePool + "=" + nc.Labels[karpv1.NodePoolLabelKey],
		KeyNodeClass + "=" + class,
	}
	for _, tag := range tags {
		key, value, _ := strings.Cut(tag, "=")
		if !tagSyntax.MatchString(tag) || (value == "" && key != KeyNodePool) || (key == KeyNodeClaimUID && !uuidSyntax.MatchString(value)) {
			return nil, fmt.Errorf("%w: %s", ErrOwnershipTag, key)
		}
	}
	for _, tag := range classTags {
		if CheckClassTag(string(tag)) == nil {
			tags = append(tags, string(tag))
		}
	}
	return tags, nil
}

func Owned(id Identity, tags []string) (types.UID, bool) {
	values := map[string][]string{}
	for _, tag := range tags {
		if key, value, ok := strings.Cut(tag, "="); ok {
			values[key] = append(values[key], value)
		}
	}
	cluster, claim := values[KeyClusterUID], values[KeyNodeClaimUID]
	if id.ClusterUID == "" || len(cluster) != 1 || cluster[0] != string(id.ClusterUID) || len(claim) != 1 || !uuidSyntax.MatchString(claim[0]) {
		return "", false
	}
	return types.UID(claim[0]), true
}

func VolumeName(id Identity, ncUID types.UID) string {
	return "karpenter-" + string(id.ClusterUID) + "-" + string(ncUID)
}

func CheckClassTag(tag string) error {
	if len(tag) > TagMaxLength || !tagSyntax.MatchString(tag) {
		return fmt.Errorf("%w: it must be key=value with a label key and a label value", ErrClassTag)
	}
	for _, prefix := range reservedPrefixes {
		if strings.HasPrefix(tag, prefix) {
			return fmt.Errorf("%w: it must not start with %s", ErrClassTag, prefix)
		}
	}
	return nil
}
