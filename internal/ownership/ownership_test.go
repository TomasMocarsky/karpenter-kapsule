package ownership_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/ownership"
)

const (
	clusterUID   = types.UID("6b1e9a52-1c1f-4a63-9a43-3f2d8e1b7c10")
	otherCluster = types.UID("0d4f5c2e-8a7b-4c39-b1e2-9f8a7d6c5b40")
	claimUID     = types.UID("a3c4e5f6-0718-4293-8a4b-5c6d7e8f9a0b")
)

var identity = ownership.Identity{ClusterName: "prod", ClusterUID: clusterUID}

func nodeClaim(name string, uid types.UID, pool, class string) *karpv1.NodeClaim {
	return &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid, Labels: map[string]string{karpv1.NodePoolLabelKey: pool}},
		Spec: karpv1.NodeClaimSpec{NodeClassRef: &karpv1.NodeClassReference{
			Group: v1alpha1.SchemeGroupVersion.Group, Kind: "ScalewayNodeClass", Name: class,
		}},
	}
}

func ownershipTags() []string {
	return []string{
		"karpenter-cluster=prod",
		"karpenter-cluster-uid=" + string(clusterUID),
		"karpenter-nodeclaim=default-x7k2p",
		"karpenter-nodeclaim-uid=" + string(claimUID),
		"karpenter-nodepool=default",
		"karpenter-nodeclass=standard",
	}
}

func TestTagsAreTheSixOwnershipTagsThenTheCheckedClassTags(t *testing.T) {
	nc := nodeClaim("default-x7k2p", claimUID, "default", "standard")
	class := []v1alpha1.Tag{"team=platform", "noprefix=karpenter.sh/nodepool=other", "env=", "taint=noprefix=x=y:NoSchedule", "cost-center=1234"}
	got, err := ownership.Tags(identity, nc, class)
	want := append(ownershipTags(), "team=platform", "env=", "cost-center=1234")
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("Tags =\n%q, %v\nwant\n%q", got, err, want)
	}
	if got, err := ownership.Tags(identity, nc, nil); err != nil || !slices.Equal(got, ownershipTags()) {
		t.Fatalf("Tags without class tags = %q, %v; want exactly the six ownership tags", got, err)
	}
}

func TestTagsRefusesAnInvalidOwnershipTag(t *testing.T) {
	long := strings.Repeat("a", 64)
	cases := []struct {
		name   string
		key    string
		mutate func(*ownership.Identity, *karpv1.NodeClaim)
	}{
		{"cluster name over 63", ownership.KeyCluster, func(id *ownership.Identity, _ *karpv1.NodeClaim) { id.ClusterName = long }},
		{"no cluster name", ownership.KeyCluster, func(id *ownership.Identity, _ *karpv1.NodeClaim) { id.ClusterName = "" }},
		{"no cluster UID", ownership.KeyClusterUID, func(id *ownership.Identity, _ *karpv1.NodeClaim) { id.ClusterUID = "" }},
		{"NodeClaim name over 63", ownership.KeyNodeClaim, func(_ *ownership.Identity, nc *karpv1.NodeClaim) { nc.Name = long }},
		{"no NodeClaim UID", ownership.KeyNodeClaimUID, func(_ *ownership.Identity, nc *karpv1.NodeClaim) { nc.UID = "" }},
		{"NodeClaim UID that is not a UUID", ownership.KeyNodeClaimUID, func(_ *ownership.Identity, nc *karpv1.NodeClaim) { nc.UID = "default-x7k2p" }},
		{"NodePool name over 63", ownership.KeyNodePool, func(_ *ownership.Identity, nc *karpv1.NodeClaim) { nc.Labels[karpv1.NodePoolLabelKey] = long }},
		{"NodeClass name over 63", ownership.KeyNodeClass, func(_ *ownership.Identity, nc *karpv1.NodeClaim) { nc.Spec.NodeClassRef.Name = long }},
		{"no NodeClass reference", ownership.KeyNodeClass, func(_ *ownership.Identity, nc *karpv1.NodeClaim) { nc.Spec.NodeClassRef = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, nc := identity, nodeClaim("default-x7k2p", claimUID, "default", "standard")
			tc.mutate(&id, nc)
			tags, err := ownership.Tags(id, nc, []v1alpha1.Tag{"team=platform"})
			if !errors.Is(err, ownership.ErrOwnershipTag) || !strings.HasSuffix(err.Error(), ": "+tc.key) || tags != nil {
				t.Fatalf("Tags = %q, %v; want ErrOwnershipTag naming %s and no tags", tags, err, tc.key)
			}
		})
	}
	byHand := nodeClaim("by-hand", claimUID, "default", "standard")
	byHand.Labels = nil
	if tags, err := ownership.Tags(identity, byHand, nil); err != nil || !slices.Contains(tags, ownership.KeyNodePool+"=") {
		t.Fatalf("Tags of a NodeClaim outside any NodePool = %q, %v; want an empty NodePool tag", tags, err)
	}
}

var (
	ccmSplit         = regexp.MustCompile(`[:= ]+`)
	ccmQualifiedName = regexp.MustCompile(`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`)
)

func ccmLabel(tag string) (key, value string, err error) {
	if strings.HasPrefix(tag, "noprefix=") || strings.HasPrefix(tag, "taint=") {
		return "", "", errors.New("the CCM reads this tag as a raw label or a taint")
	}
	parts := ccmSplit.Split(tag, -1)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("the CCM splits it into %d parts, want key and value", len(parts))
	}
	key, value = parts[0], parts[1]
	if key+"="+value != tag {
		return "", "", errors.New("the CCM would read another key or value than the one written")
	}
	if key == "" || len(key) > 63 || !ccmQualifiedName.MatchString(key) {
		return "", "", errors.New("the CCM refuses the key")
	}
	if errs := validation.IsQualifiedName("k8s.scaleway.com/" + key); len(errs) > 0 {
		return "", "", fmt.Errorf("label key: %v", errs)
	}
	if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
		return "", "", fmt.Errorf("label value: %v", errs)
	}
	return key, value, nil
}

func TestCCMRuleHelperRefusesWhatTheCCMRefuses(t *testing.T) {
	for _, tag := range []string{"karpenter/cluster=prod", "a=b=c", "a:b", "a b=c", "noprefix=x", "taint=x=y:NoSchedule", "=v", "k=" + strings.Repeat("v", 64), "k=-v", "-k=v"} {
		if _, _, err := ccmLabel(tag); err == nil {
			t.Errorf("ccmLabel(%q) accepted", tag)
		}
	}
	if _, _, err := ccmLabel("karpenter-cluster=prod"); err != nil {
		t.Fatalf("ccmLabel refused a good tag: %v", err)
	}
}

const nameChars = "abcdefghijklmnopqrstuvwxyz0123456789"

func dnsName(r *rand.Rand, maxLen int) string {
	n := 1 + r.IntN(maxLen)
	b := make([]byte, n)
	for i := range b {
		b[i] = nameChars[r.IntN(len(nameChars))]
		if i > 0 && i < n-1 && r.IntN(5) == 0 {
			b[i] = "-."[r.IntN(2)]
		}
	}
	return string(b)
}

func uid(r *rand.Rand) types.UID {
	return types.UID(fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", r.Uint32(), r.Uint32()&0xffff, r.Uint32()&0xfff, r.Uint32()&0xfff, r.Uint64()&0xffffffffffff))
}

func TestGeneratedNamesPassTheCCMTagRule(t *testing.T) {
	r := rand.New(rand.NewPCG(2026, 12))
	name := func() string { return dnsName(r, []int{63, 253}[r.IntN(2)]) }
	refused := 0
	for i := range 1000 {
		pool, claim, class, owner := name(), name(), name(), uid(r)
		id := ownership.Identity{ClusterName: dnsName(r, 63), ClusterUID: uid(r)}
		tags, err := ownership.Tags(id, nodeClaim(claim, owner, pool, class), nil)
		if fits := max(len(pool), len(claim), len(class)) <= 63; fits != (err == nil) {
			t.Fatalf("round %d: names of %d, %d and %d characters gave %q, %v", i, len(pool), len(claim), len(class), tags, err)
		}
		if err != nil {
			refused++
			continue
		}
		if got, owned := ownership.Owned(id, tags); len(tags) != 6 || !owned || got != owner {
			t.Fatalf("round %d: %q read back as owner %q, %v; want six tags and %q", i, tags, got, owned, owner)
		}
		for _, tag := range tags {
			key, _, err := ccmLabel(tag)
			if err != nil {
				t.Fatalf("round %d: tag %q fails the CCM rule: %v", i, tag, err)
			}
			if strings.Contains(key, "/") {
				t.Fatalf("round %d: tag key %q has a slash", i, key)
			}
		}
	}
	if refused < 100 || refused > 900 {
		t.Fatalf("%d of 1000 rounds refused, the name generator is broken", refused)
	}
}

func TestOwned(t *testing.T) {
	six := ownershipTags()
	cases := []struct {
		name string
		tags []string
		want bool
	}{
		{name: "all six tags", tags: six, want: true},
		{name: "no cluster UID", tags: slices.Delete(slices.Clone(six), 1, 2)},
		{name: "another cluster's UID", tags: replace(six, 1, "karpenter-cluster-uid="+string(otherCluster))},
		{name: "cluster UID and no NodeClaim UID", tags: slices.Delete(slices.Clone(six), 3, 4)},
		{name: "right tags plus unknown ones", tags: append(slices.Clone(six), "team=platform", "karpenter-extra=1", "free text"), want: true},
		{name: "old key:value form", tags: []string{"karpenter-cluster:prod", "karpenter-cluster-uid:" + string(clusterUID), "karpenter-nodeclaim-uid:" + string(claimUID)}},
		{name: "a second cluster UID", tags: append(slices.Clone(six), "karpenter-cluster-uid="+string(otherCluster))},
		{name: "a second NodeClaim UID", tags: append(slices.Clone(six), "karpenter-nodeclaim-uid=0b9f7e6d-5c4b-4a39-8281-706f5e4d3c2b")},
		{name: "empty NodeClaim UID", tags: replace(six, 3, "karpenter-nodeclaim-uid=")},
		{name: "NodeClaim UID that is not a UUID", tags: replace(six, 3, "karpenter-nodeclaim-uid=default-x7k2p")},
		{name: "NodeClaim UID in upper case", tags: replace(six, 3, "karpenter-nodeclaim-uid="+strings.ToUpper(string(claimUID)))},
		{name: "NodeClaim UID with a head", tags: replace(six, 3, "karpenter-nodeclaim-uid=0"+string(claimUID))},
		{name: "NodeClaim UID with a tail", tags: replace(six, 3, "karpenter-nodeclaim-uid="+string(claimUID)+"\n")},
		{name: "cluster name only", tags: []string{"karpenter-cluster=prod", "karpenter-nodeclaim-uid=" + string(claimUID)}},
		{name: "no tags"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, owned := ownership.Owned(identity, tc.tags)
			if owned != tc.want {
				t.Fatalf("Owned(%q) = %q, %v; want %v", tc.tags, got, owned, tc.want)
			}
			if owned && got != claimUID {
				t.Fatalf("Owned returned NodeClaim UID %q, want %q", got, claimUID)
			}
			if !owned && got != "" {
				t.Fatalf("Owned returned UID %q with false", got)
			}
		})
	}
}

func TestAnIdentityWithoutAUIDOwnsNothing(t *testing.T) {
	tags := []string{"karpenter-cluster=prod", "karpenter-cluster-uid=", "karpenter-nodeclaim-uid=" + string(claimUID)}
	if got, owned := ownership.Owned(ownership.Identity{ClusterName: "prod"}, tags); owned || got != "" {
		t.Fatalf("an identity with an empty UID owns %q", got)
	}
}

func replace(tags []string, i int, tag string) []string {
	out := slices.Clone(tags)
	out[i] = tag
	return out
}

func TestClassTagsNeverReplaceAnOwnershipTag(t *testing.T) {
	nc := nodeClaim("default-x7k2p", claimUID, "default", "standard")
	forged := []v1alpha1.Tag{
		"karpenter-cluster-uid=" + v1alpha1.Tag(otherCluster),
		"karpenter-nodeclaim-uid=0b9f7e6d-5c4b-4a39-8281-706f5e4d3c2b",
		"karpenter-cluster=other",
		"karpenter-nodeclaim=forged",
		"karpenter-nodepool=forged",
		"karpenter-nodeclass=forged",
		"karpenter-anything=forged",
		"team=platform",
	}
	got, err := ownership.Tags(identity, nc, forged)
	if want := append(ownershipTags(), "team=platform"); err != nil || !slices.Equal(got, want) {
		t.Fatalf("Tags with forged class tags =\n%q, %v\nwant\n%q", got, err, want)
	}
	if uid, owned := ownership.Owned(identity, got); !owned || uid != claimUID {
		t.Fatalf("our own server is not owned after forged class tags: %q, %v", uid, owned)
	}
	other := ownership.Identity{ClusterName: "prod", ClusterUID: otherCluster}
	if uid, owned := ownership.Owned(other, got); owned {
		t.Fatalf("another cluster owns our server through a class tag: %q", uid)
	}
}

func TestCheckClassTag(t *testing.T) {
	refused := []string{
		"noprefix=", "noprefix=team", "noprefix=karpenter.sh/nodepool=other", "noprefix=node-role.kubernetes.io/control-plane=",
		"taint=", "taint=x", "taint=noprefix=x=y:NoSchedule",
		"karpenter-cluster-uid=forged", "karpenter-nodeclaim-uid=forged", "karpenter-cluster=other",
		"team", "=platform", "team/x=platform", "k8s.scaleway.com/team=platform", "team=a=b",
		strings.Repeat("k", 64) + "=v", "team=" + strings.Repeat("v", 64),
		"team=plat\x07form", "team=a\nb=c", "team=a\x00", "", "team=\u00e9",
	}
	for _, tag := range refused {
		if err := ownership.CheckClassTag(tag); !errors.Is(err, ownership.ErrClassTag) {
			t.Errorf("CheckClassTag(%q) = %v, want ErrClassTag", tag, err)
		}
	}
	accepted := []string{"team=platform", "noprefixed=x", "taints=x", "karpenterx=y", "env=", "Team.Name_2=A-b.c_9", strings.Repeat("k", 63) + "=" + strings.Repeat("v", 63)}
	for _, tag := range accepted {
		if err := ownership.CheckClassTag(tag); err != nil {
			t.Errorf("CheckClassTag(%q) = %v, want nil", tag, err)
		}
	}
}

func TestCheckClassTagErrorDoesNotEchoTheValue(t *testing.T) {
	hostile := "team=" + strings.Repeat("x", 200) + "\nruncmd: [sh]"
	err := ownership.CheckClassTag(hostile)
	if err == nil || strings.Contains(err.Error(), "runcmd") || len(err.Error()) > 200 {
		t.Fatalf("CheckClassTag error = %q; want a bounded error that does not echo the tag", err)
	}
}

func TestVolumeNameCarriesBothUIDs(t *testing.T) {
	want := "karpenter-6b1e9a52-1c1f-4a63-9a43-3f2d8e1b7c10-a3c4e5f6-0718-4293-8a4b-5c6d7e8f9a0b"
	if got := ownership.VolumeName(identity, claimUID); got != want {
		t.Fatalf("VolumeName = %q, want %q", got, want)
	}
	if got := ownership.VolumeName(ownership.Identity{ClusterName: "prod", ClusterUID: otherCluster}, claimUID); got == want {
		t.Fatal("two clusters name the same NodeClaim's volume alike")
	}
}

type recorder struct {
	calls []string
}

func (r *recorder) funcs(getErr error) interceptor.Funcs {
	return interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			r.calls = append(r.calls, fmt.Sprintf("get %T %s", obj, key.Name))
			if getErr != nil {
				return getErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			r.calls = append(r.calls, fmt.Sprintf("list %T", list))
			return c.List(ctx, list, opts...)
		},
	}
}

func kubeSystem(uid types.UID) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: uid}}
}

func TestReadIdentityTakesTheUIDOfKubeSystem(t *testing.T) {
	rec := &recorder{}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(kubeSystem(clusterUID), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: otherCluster}}).WithInterceptorFuncs(rec.funcs(nil)).Build()
	got, err := ownership.ReadIdentity(context.Background(), c, "prod")
	if err != nil || got != identity {
		t.Fatalf("ReadIdentity = %+v, %v; want %+v", got, err, identity)
	}
	if want := []string{"get *v1.Namespace kube-system"}; !slices.Equal(rec.calls, want) {
		t.Fatalf("calls = %q, want %q: one read of kube-system and no list", rec.calls, want)
	}
}

func TestReadIdentityRefusesAnUnreadableKubeSystem(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "kube-system", errors.New("rbac"))
	cases := []struct {
		name    string
		objects []client.Object
		getErr  error
		want    func(error) bool
	}{
		{name: "missing", want: apierrors.IsNotFound},
		{name: "forbidden", objects: []client.Object{kubeSystem(clusterUID)}, getErr: forbidden, want: apierrors.IsForbidden},
		{name: "no UID", objects: []client.Object{kubeSystem("")}, want: func(err error) bool { return errors.Is(err, ownership.ErrNoClusterUID) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{}
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tc.objects...).WithInterceptorFuncs(rec.funcs(tc.getErr)).Build()
			got, err := ownership.ReadIdentity(context.Background(), c, "prod")
			if err == nil || !tc.want(err) || got != (ownership.Identity{}) {
				t.Fatalf("ReadIdentity = %+v, %v; want a refusal and no identity", got, err)
			}
		})
	}
}

func TestReadIdentityRefusesABadClusterName(t *testing.T) {
	for _, name := range []string{"", strings.Repeat("a", 64), "prod cluster", "a=b", "a:b", "team/prod", "-prod", "prod-", "pr\nod", "\u00e9"} {
		rec := &recorder{}
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(kubeSystem(clusterUID)).WithInterceptorFuncs(rec.funcs(nil)).Build()
		got, err := ownership.ReadIdentity(context.Background(), c, name)
		if !errors.Is(err, ownership.ErrClusterName) || got != (ownership.Identity{}) {
			t.Fatalf("ReadIdentity(%q) = %+v, %v; want ErrClusterName", name, got, err)
		}
		if len(rec.calls) != 0 {
			t.Fatalf("ReadIdentity(%q) read the cluster before refusing the name: %q", name, rec.calls)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(kubeSystem(clusterUID)).Build()
	if got, err := ownership.ReadIdentity(context.Background(), c, strings.Repeat("a", 63)); err != nil || got.ClusterName != strings.Repeat("a", 63) {
		t.Fatalf("a 63-character cluster name was refused: %v", err)
	}
}
