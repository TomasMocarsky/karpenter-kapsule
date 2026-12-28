package bootstrap_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/api/v1alpha1"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/bootstrap"
	"github.com/TomasMocarsky/karpenter-kapsule/internal/testenv"
)

const hold = "test.pepecloud.io/hold"

var (
	env          *testenv.Environment
	start        = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	idSyntax     = regexp.MustCompile(`^[a-z0-9]{6}$`)
	secretSyntax = regexp.MustCompile(`^[a-z0-9]{16}$`)
	errInjected  = errors.New("injected failure")
	errRead      = errors.New("the provider read a Secret")
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	e, err := testenv.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env = e
	defer func() {
		if stopErr := env.Stop(); stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()
	return m.Run()
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func seeded(name string) io.Reader {
	return mathrand.NewChaCha8(sha256.Sum256([]byte(name)))
}

func split(t *testing.T, token bootstrap.Token) (id, secret string) {
	t.Helper()
	id, secret, ok := strings.Cut(token.Value(), ".")
	if !ok {
		t.Fatalf("token value has no dot: %d characters", len(token.Value()))
	}
	return id, secret
}

func newNodeClaim(ctx context.Context, t *testing.T, name string, finalizers ...string) *karpv1.NodeClaim {
	t.Helper()
	nc := &karpv1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: finalizers},
		Spec: karpv1.NodeClaimSpec{
			NodeClassRef: &karpv1.NodeClassReference{Group: "autoscaling.pepecloud.io", Kind: "ScalewayNodeClass", Name: "default"},
			Requirements: []karpv1.NodeSelectorRequirementWithMinValues{{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"amd64"}}},
		},
	}
	if err := env.Client.Create(ctx, nc); err != nil {
		t.Fatalf("create NodeClaim %s: %v", name, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		latest := &karpv1.NodeClaim{}
		if err := env.Client.Get(cleanupCtx, client.ObjectKey{Name: name}, latest); err != nil {
			if !apierrors.IsNotFound(err) {
				t.Errorf("read NodeClaim %s for cleanup: %v", name, err)
			}
			return
		}
		if len(latest.Finalizers) > 0 {
			latest.Finalizers = nil
			if err := env.Client.Update(cleanupCtx, latest); err != nil {
				t.Errorf("drop the finalizers of %s: %v", name, err)
			}
		}
		if err := client.IgnoreNotFound(env.Client.Delete(cleanupCtx, latest)); err != nil {
			t.Errorf("delete NodeClaim %s: %v", name, err)
		}
	})
	return nc
}

func fresh(ctx context.Context, t *testing.T, nc *karpv1.NodeClaim) *karpv1.NodeClaim {
	t.Helper()
	latest := &karpv1.NodeClaim{}
	if err := env.Client.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
		t.Fatalf("read NodeClaim %s: %v", nc.Name, err)
	}
	return latest
}

func annotate(ctx context.Context, t *testing.T, nc *karpv1.NodeClaim, value string) *karpv1.NodeClaim {
	t.Helper()
	latest := fresh(ctx, t, nc)
	metav1.SetMetaDataAnnotation(&latest.ObjectMeta, bootstrap.AnnotationTokenID, value)
	if err := env.Client.Update(ctx, latest); err != nil {
		t.Fatalf("annotate NodeClaim %s: %v", nc.Name, err)
	}
	return latest
}

func setRegistered(ctx context.Context, t *testing.T, nc *karpv1.NodeClaim) {
	t.Helper()
	latest := fresh(ctx, t, nc)
	latest.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	if err := env.Client.Status().Update(ctx, latest); err != nil {
		t.Fatalf("mark NodeClaim %s Registered: %v", nc.Name, err)
	}
}

func secretOf(ctx context.Context, t *testing.T, id string) (*corev1.Secret, bool) {
	t.Helper()
	s := &corev1.Secret{}
	err := env.Client.Get(ctx, client.ObjectKey{Namespace: bootstrap.Namespace, Name: bootstrap.NamePrefix + id}, s)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read Secret of token %s: %v", id, err)
	}
	return s, true
}

func forgetSecret(t *testing.T, id string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: bootstrap.Namespace, Name: bootstrap.NamePrefix + id}}
		if err := client.IgnoreNotFound(env.Client.Delete(ctx, s)); err != nil {
			t.Errorf("delete Secret of token %s: %v", id, err)
		}
	})
}

func secretsOf(ctx context.Context, t *testing.T, kube client.Client, uid types.UID) []corev1.Secret {
	t.Helper()
	var list corev1.SecretList
	if err := kube.List(ctx, &list, client.InNamespace(bootstrap.Namespace), client.MatchingLabels{bootstrap.LabelNodeClaimUID: string(uid)}); err != nil {
		t.Fatalf("list Secrets: %v", err)
	}
	return list.Items
}

func isSecret(obj runtime.Object) bool {
	gvk, err := apiutil.GVKForObject(obj, scheme.Scheme)
	return err != nil || (gvk.Group == "" && (gvk.Kind == "Secret" || gvk.Kind == "SecretList"))
}

type spy struct {
	client.Client
	mu        sync.Mutex
	forbidden []string
	creates   []string
	deletes   []string
	calls     int
	failPatch bool
	onPatch   func()
}

func (s *spy) note(obj runtime.Object, op, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if !isSecret(obj) {
		return false
	}
	switch op {
	case "create":
		s.creates = append(s.creates, name)
		return false
	case "delete":
		s.deletes = append(s.deletes, name)
		return false
	}
	s.forbidden = append(s.forbidden, op+" "+name)
	return true
}

func (s *spy) patchFails() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onPatch != nil {
		s.onPatch()
	}
	return s.failPatch
}

func (s *spy) report() (forbidden, creates, deletes []string, calls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.forbidden), slices.Clone(s.creates), slices.Clone(s.deletes), s.calls
}

func newSpy(t *testing.T) *spy {
	t.Helper()
	inner, err := client.NewWithWatch(env.Config, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatalf("build a client: %v", err)
	}
	s := &spy{}
	s.Client = interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if s.note(obj, "get", key.Name) {
				return errRead
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if s.note(list, "list", "") {
				return errRead
			}
			return c.List(ctx, list, opts...)
		},
		Watch: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
			if s.note(list, "watch", "") {
				return nil, errRead
			}
			return c.Watch(ctx, list, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			s.note(obj, "create", obj.GetName())
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			s.note(obj, "delete", obj.GetName())
			return c.Delete(ctx, obj, opts...)
		},
		DeleteAllOf: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
			if s.note(obj, "deletecollection", "") {
				return errRead
			}
			return c.DeleteAllOf(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if s.note(obj, "update", obj.GetName()) {
				return errRead
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if s.note(obj, "patch", obj.GetName()) {
				return errRead
			}
			if s.patchFails() {
				return errInjected
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	return s
}

func TestMintMakesOneLabeledSecretThatExpiresInTwentyMinutes(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "mint-one")
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	id, secret := split(t, token)
	secrets := secretsOf(ctx, t, env.Client, nc.UID)
	if len(secrets) != 1 {
		t.Fatalf("Secrets with the NodeClaim UID label = %d, want exactly 1", len(secrets))
	}
	s := secrets[0]
	data := map[string]string{}
	for k, v := range s.Data {
		data[k] = string(v)
	}
	want := map[string]string{
		"token-id":                       id,
		"token-secret":                   secret,
		"expiration":                     "2026-12-24T10:20:00Z",
		"usage-bootstrap-authentication": "true",
		"auth-extra-groups":              "system:bootstrappers:kubeadm:default-node-token",
	}
	if s.Name != "bootstrap-token-"+id || s.Namespace != "kube-system" || s.Type != corev1.SecretTypeBootstrapToken {
		t.Errorf("Secret = %s/%s of type %q, want kube-system/bootstrap-token-%s of type bootstrap.kubernetes.io/token", s.Namespace, s.Name, s.Type, id)
	}
	if !reflect.DeepEqual(s.Labels, map[string]string{"autoscaling.pepecloud.io/nodeclaim-uid": string(nc.UID)}) || len(s.Annotations) != 0 {
		t.Errorf("Secret labels %v, annotations %v; want only the NodeClaim UID label", s.Labels, s.Annotations)
	}
	if !reflect.DeepEqual(data, want) {
		t.Errorf("Secret data = %v, want %v", data, want)
	}
	if got := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; got != id {
		t.Errorf("NodeClaim token annotation = %q, want the token ID %q", got, id)
	}
}

func TestAThousandMintsAreWellFormedAndDistinct(t *testing.T) {
	ctx := testContext(t)
	var created []*corev1.Secret
	kube := interceptor.NewClient(clientfake.NewClientBuilder().WithScheme(scheme.Scheme).Build(), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			s, ok := obj.(*corev1.Secret)
			if !ok {
				return fmt.Errorf("created a %T", obj)
			}
			created = append(created, s.DeepCopy())
			return nil
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return nil
		},
	})
	claims := make([]*karpv1.NodeClaim, 1000)
	for i := range claims {
		claims[i] = &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("claim-%04d", i), UID: types.UID(fmt.Sprintf("00000000-0000-4000-8000-%012d", i))}}
	}
	rnd, clk := seeded(t.Name()), clocktesting.NewFakeClock(start)
	ids, secrets := map[string]bool{}, map[string]bool{}
	byUID := map[string]bootstrap.Token{}
	for _, nc := range claims {
		token, err := bootstrap.Mint(ctx, kube, nc, rnd, clk)
		if err != nil {
			t.Fatalf("Mint %s: %v", nc.Name, err)
		}
		id, secret := split(t, token)
		if token.ID != id || !idSyntax.MatchString(id) || !secretSyntax.MatchString(secret) {
			t.Fatalf("token for %s has the form %q.%q; want [a-z0-9]{6}.[a-z0-9]{16}", nc.Name, id, secret)
		}
		if ids[id] || secrets[secret] {
			t.Fatalf("token for %s repeats an earlier ID or secret", nc.Name)
		}
		ids[id], secrets[secret] = true, true
		byUID[string(nc.UID)] = token
	}
	if len(created) != len(claims) {
		t.Fatalf("Secrets created = %d, want one per mint (%d)", len(created), len(claims))
	}
	for _, s := range created {
		token, ok := byUID[s.Labels[bootstrap.LabelNodeClaimUID]]
		if !ok || s.Name != "bootstrap-token-"+token.ID || string(s.Data["token-id"])+"."+string(s.Data["token-secret"]) != token.Value() {
			t.Fatalf("Secret %s does not hold the token of the NodeClaim in its label", s.Name)
		}
	}
}

func TestAStubReaderGivesTheExpectedToken(t *testing.T) {
	ctx := testContext(t)
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "stub", UID: "00000000-0000-4000-8000-000000000001"}}
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nc).Build()
	stub := []byte{255, 0, 1, 2, 3, 4, 252, 5, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40, 41, 7, 8, 9, 10}
	token, err := bootstrap.Mint(ctx, kube, nc, bytes.NewReader(stub), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if token.ID != "abcdef" || token.Value() != "abcdef.0123456789abcdef" {
		t.Fatalf("token from the stub = %q, want abcdef.0123456789abcdef: the accepted bytes in order, bytes from 252 up skipped", token.Value())
	}
	stored := secretsOf(ctx, t, kube, nc.UID)
	if len(stored) != 1 || string(stored[0].Data["token-id"]) != "abcdef" || string(stored[0].Data["token-secret"]) != "0123456789abcdef" {
		t.Fatalf("stored Secret does not hold the stub token")
	}
}

func TestABrokenRandomSourceMintsNothing(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "broken-random")
	biased := io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{255}, 4096)), seeded(t.Name()))
	sources := map[string]io.Reader{
		"empty":                bytes.NewReader(nil),
		"failing":              iotest.ErrReader(errInjected),
		"short":                bytes.NewReader([]byte{0, 1, 2, 3, 4}),
		"only rejected values": biased,
	}
	for name, rnd := range sources {
		s := newSpy(t)
		token, err := bootstrap.Mint(ctx, s, nc, rnd, clocktesting.NewFakeClock(start))
		if err == nil || token != (bootstrap.Token{}) {
			t.Errorf("%s: Mint = %v, %v; want an error and no token", name, token, err)
		}
		if name == "only rejected values" && !errors.Is(err, bootstrap.ErrRandom) {
			t.Errorf("%s: error = %v, want ErrRandom after a bounded number of reads", name, err)
		}
		if _, _, _, calls := s.report(); calls != 0 {
			t.Errorf("%s: Mint made %d API calls before it had a token", name, calls)
		}
	}
	if _, ok := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; ok {
		t.Fatal("a failed mint annotated the NodeClaim")
	}
}

func TestEachAttemptMintsANewTokenAndDeletesTheOld(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "mint-again")
	rnd, clk := seeded(t.Name()), clocktesting.NewFakeClock(start)
	first, err := bootstrap.Mint(ctx, env.Client, nc, rnd, clk)
	if err != nil {
		t.Fatalf("first Mint: %v", err)
	}
	forgetSecret(t, first.ID)
	clk.Step(time.Minute)
	second, err := bootstrap.Mint(ctx, env.Client, fresh(ctx, t, nc), rnd, clk)
	if err != nil {
		t.Fatalf("second Mint: %v", err)
	}
	forgetSecret(t, second.ID)
	if second.ID == first.ID || second.Value() == first.Value() {
		t.Fatal("the second attempt reused the first token")
	}
	if _, ok := secretOf(ctx, t, first.ID); ok {
		t.Fatalf("the first token's Secret survived the second attempt")
	}
	s, ok := secretOf(ctx, t, second.ID)
	if !ok || string(s.Data["expiration"]) != "2026-12-24T10:21:00Z" {
		t.Fatalf("the second token's Secret is missing or does not expire 20 minutes after the second attempt")
	}
	if got := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; got != second.ID {
		t.Fatalf("NodeClaim token annotation = %q, want the second token ID %q", got, second.ID)
	}
	if n := len(secretsOf(ctx, t, env.Client, nc.UID)); n != 1 {
		t.Fatalf("Secrets for the NodeClaim = %d, want 1", n)
	}
}

func TestTheProviderNeverReadsSecrets(t *testing.T) {
	ctx := testContext(t)
	s := newSpy(t)
	nc := newNodeClaim(ctx, t, "no-reads")
	rnd, clk := seeded(t.Name()), clocktesting.NewFakeClock(start)
	first, err := bootstrap.Mint(ctx, s, nc, rnd, clk)
	if err != nil {
		t.Fatalf("first Mint: %v", err)
	}
	forgetSecret(t, first.ID)
	second, err := bootstrap.Mint(ctx, s, fresh(ctx, t, nc), rnd, clk)
	if err != nil {
		t.Fatalf("second Mint: %v", err)
	}
	forgetSecret(t, second.ID)
	setRegistered(ctx, t, nc)
	if _, err = bootstrap.NewController(s).Reconcile(ctx, fresh(ctx, t, nc)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err = bootstrap.Delete(ctx, s, second.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	forbidden, creates, deletes, _ := s.report()
	if len(forbidden) != 0 {
		t.Fatalf("the provider did %v on Secrets; it may only create and delete them", forbidden)
	}
	wantCreates := []string{"bootstrap-token-" + first.ID, "bootstrap-token-" + second.ID}
	wantDeletes := []string{"bootstrap-token-" + first.ID, "bootstrap-token-" + second.ID, "bootstrap-token-" + second.ID}
	if !slices.Equal(creates, wantCreates) || !slices.Equal(deletes, wantDeletes) {
		t.Fatalf("Secret creates %v, deletes %v; want %v and %v", creates, deletes, wantCreates, wantDeletes)
	}
}

func TestARegisteredNodeClaimLosesItsToken(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "registered")
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	if _, ok := secretOf(ctx, t, token.ID); !ok {
		t.Fatal("Mint made no Secret")
	}
	setRegistered(ctx, t, nc)
	if _, err = bootstrap.NewController(env.Client).Reconcile(ctx, fresh(ctx, t, nc)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, ok := secretOf(ctx, t, token.ID); ok {
		t.Fatal("the token Secret of a Registered NodeClaim survived one reconcile")
	}
	if _, ok := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; ok {
		t.Fatal("the token annotation survived on a Registered NodeClaim")
	}
}

func TestADeletingNodeClaimLosesItsToken(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "deleting", hold)
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	if _, ok := secretOf(ctx, t, token.ID); !ok {
		t.Fatal("Mint made no Secret")
	}
	if err = env.Client.Delete(ctx, fresh(ctx, t, nc)); err != nil {
		t.Fatalf("delete NodeClaim: %v", err)
	}
	if _, err = bootstrap.NewController(env.Client).Reconcile(ctx, fresh(ctx, t, nc)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, ok := secretOf(ctx, t, token.ID); ok {
		t.Fatal("the token Secret of a deleted NodeClaim survived one reconcile")
	}
}

func TestALaunchingNodeClaimKeepsItsToken(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "launching")
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	for _, state := range []struct {
		name string
		set  func(nc *karpv1.NodeClaim) bool
	}{
		{"Unknown, as core writes it while the node joins", func(nc *karpv1.NodeClaim) bool {
			return nc.StatusConditions().SetUnknownWithReason(karpv1.ConditionTypeRegistered, "NodeNotFound", "Node not registered with cluster")
		}},
		{"False, as core writes it for two nodes with one provider ID", func(nc *karpv1.NodeClaim) bool {
			return nc.StatusConditions().SetFalse(karpv1.ConditionTypeRegistered, "MultipleNodesFound", "Invariant violated, matched multiple nodes")
		}},
	} {
		latest := fresh(ctx, t, nc)
		if !state.set(latest) {
			t.Fatalf("Registered %s was set before", state.name)
		}
		if err = env.Client.Status().Update(ctx, latest); err != nil {
			t.Fatalf("mark NodeClaim not Registered: %v", err)
		}
		if _, err = bootstrap.NewController(env.Client).Reconcile(ctx, fresh(ctx, t, nc)); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if _, ok := secretOf(ctx, t, token.ID); !ok {
			t.Fatalf("Registered %s: the token Secret of a NodeClaim that is still joining was deleted", state.name)
		}
		if got := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; got != token.ID {
			t.Fatalf("Registered %s: token annotation = %q, want %q", state.name, got, token.ID)
		}
	}
}

func TestAFailedSecretDeleteKeepsTheAnnotation(t *testing.T) {
	ctx := testContext(t)
	const id = "abc123"
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "delete-fails", Annotations: map[string]string{bootstrap.AnnotationTokenID: id}}}
	nc.StatusConditions().SetTrue(karpv1.ConditionTypeRegistered)
	kube := interceptor.NewClient(clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nc).Build(), interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errInjected
		},
	})
	latest := &karpv1.NodeClaim{}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
		t.Fatalf("read the NodeClaim: %v", err)
	}
	if _, err := bootstrap.NewController(kube).Reconcile(ctx, latest); !errors.Is(err, errInjected) {
		t.Errorf("Reconcile = %v, want the failed delete, so that core tries again", err)
	}
	if err := kube.Get(ctx, client.ObjectKeyFromObject(nc), latest); err != nil {
		t.Fatalf("read the NodeClaim: %v", err)
	}
	if got := latest.Annotations[bootstrap.AnnotationTokenID]; got != id {
		t.Fatalf("token annotation = %q, want %q: without it the retry cannot name the Secret", got, id)
	}
}

type recordingCache struct {
	cache.Cache
	mu    sync.Mutex
	kinds map[string]bool
}

func (r *recordingCache) note(obj runtime.Object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gvk, err := apiutil.GVKForObject(obj, scheme.Scheme)
	if err != nil {
		r.kinds["unknown"] = true
		return
	}
	r.kinds[strings.TrimSuffix(gvk.Kind, "List")] = true
}

func (r *recordingCache) seen() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for k, v := range r.kinds {
		out[k] = v
	}
	return out
}

func (r *recordingCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	r.note(obj)
	return r.Cache.GetInformer(ctx, obj, opts...)
}

func (r *recordingCache) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	r.mu.Lock()
	r.kinds[strings.TrimSuffix(gvk.Kind, "List")] = true
	r.mu.Unlock()
	return r.Cache.GetInformerForKind(ctx, gvk, opts...)
}

func (r *recordingCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.note(obj)
	return r.Cache.Get(ctx, key, obj, opts...)
}

func (r *recordingCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	r.note(list)
	return r.Cache.List(ctx, list, opts...)
}

func TestTheControllerWatchesNodeClaimsAndNoSecrets(t *testing.T) {
	ctx := testContext(t)
	rec := &recordingCache{kinds: map[string]bool{}}
	mgr, err := manager.New(env.Config, manager.Options{
		Scheme:                 scheme.Scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: ptr.To(true)},
		NewCache: func(cfg *rest.Config, opts cache.Options) (cache.Cache, error) {
			inner, cacheErr := cache.New(cfg, opts)
			rec.Cache = inner
			return rec, cacheErr
		},
	})
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	if err = bootstrap.NewController(mgr.GetClient()).Register(ctx, mgr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(runCtx) }()
	stop := func() {
		cancel()
		if startErr := <-done; startErr != nil {
			t.Errorf("manager: %v", startErr)
		}
	}
	nc := newNodeClaim(ctx, t, "managed")
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		stop()
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	setRegistered(ctx, t, nc)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, ok := secretOf(ctx, t, token.ID); !ok {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("the registered controller did not delete the token Secret within 20 s")
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop()
	if got := rec.seen(); !reflect.DeepEqual(got, map[string]bool{"NodeClaim": true}) {
		t.Fatalf("the controller read or watched %v; want NodeClaims only, never Secrets", got)
	}
}

func searchEverything(ctx context.Context, t *testing.T, needles []string, allowed string) []string {
	t.Helper()
	lists := map[string]client.ObjectList{
		"NodeClaim":         &karpv1.NodeClaimList{},
		"NodePool":          &karpv1.NodePoolList{},
		"Node":              &corev1.NodeList{},
		"Event":             &corev1.EventList{},
		"events.k8s.io":     &eventsv1.EventList{},
		"ConfigMap":         &corev1.ConfigMapList{},
		"ScalewayNodeClass": &v1alpha1.ScalewayNodeClassList{},
		"Secret":            &corev1.SecretList{},
	}
	var hits []string
	for kind, list := range lists {
		if err := env.Client.List(ctx, list); err != nil {
			t.Fatalf("list %s: %v", kind, err)
		}
		items, err := listItems(list)
		if err != nil {
			t.Fatalf("items of %s: %v", kind, err)
		}
		for _, item := range items {
			if kind == "Secret" && item.GetName() == allowed && item.GetNamespace() == bootstrap.Namespace {
				continue
			}
			raw, err := json.Marshal(item)
			if err != nil {
				t.Fatalf("marshal %s %s: %v", kind, item.GetName(), err)
			}
			for _, needle := range needles {
				if bytes.Contains(raw, []byte(needle)) {
					hits = append(hits, kind+" "+item.GetNamespace()+"/"+item.GetName())
				}
			}
		}
	}
	return hits
}

func listItems(list client.ObjectList) ([]client.Object, error) {
	raw, err := meta.ExtractList(list)
	if err != nil {
		return nil, err
	}
	out := make([]client.Object, 0, len(raw))
	for _, obj := range raw {
		o, ok := obj.(client.Object)
		if !ok {
			return nil, fmt.Errorf("%T is no client.Object", obj)
		}
		out = append(out, o)
	}
	return out, nil
}

func TestTheTokenIsInNoNodeClaimNodeEventOrConfigMap(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "no-copies")
	rnd, clk := seeded(t.Name()), clocktesting.NewFakeClock(start)
	first, err := bootstrap.Mint(ctx, env.Client, nc, rnd, clk)
	if err != nil {
		t.Fatalf("first Mint: %v", err)
	}
	forgetSecret(t, first.ID)
	_, firstSecret := split(t, first)
	if hits := searchEverything(ctx, t, []string{first.Value(), firstSecret}, bootstrap.NamePrefix+first.ID); len(hits) != 0 {
		t.Fatalf("after the first mint the token is also in %v", hits)
	}
	second, err := bootstrap.Mint(ctx, env.Client, fresh(ctx, t, nc), rnd, clk)
	if err != nil {
		t.Fatalf("second Mint: %v", err)
	}
	forgetSecret(t, second.ID)
	_, secondSecret := split(t, second)
	if hits := searchEverything(ctx, t, []string{first.Value(), firstSecret, second.Value(), secondSecret}, bootstrap.NamePrefix+second.ID); len(hits) != 0 {
		t.Fatalf("after the second mint a token is also in %v", hits)
	}
	setRegistered(ctx, t, nc)
	if _, err = bootstrap.NewController(env.Client).Reconcile(ctx, fresh(ctx, t, nc)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if hits := searchEverything(ctx, t, []string{first.Value(), firstSecret, second.Value(), secondSecret}, ""); len(hits) != 0 {
		t.Fatalf("after registration a token is still in %v", hits)
	}
}

func TestDeleteRefusesAHostileTokenID(t *testing.T) {
	ctx := testContext(t)
	for _, id := range []string{"", "abcde", "abcdefg", "ABCDEF", "abc/ef", "../abc", "abcde\n", "abc.ef", "kube-root-ca.crt", " abcde", "abcde\x00", "abcdef.0123456789abcdef"} {
		s := newSpy(t)
		err := bootstrap.Delete(ctx, s, id)
		if !errors.Is(err, bootstrap.ErrInvalidTokenID) || err.Error() != bootstrap.ErrInvalidTokenID.Error() {
			t.Errorf("Delete(%q) = %v, want exactly ErrInvalidTokenID with no echo of the value", id, err)
		}
		if _, _, _, calls := s.report(); calls != 0 {
			t.Errorf("Delete(%q) made %d API calls", id, calls)
		}
	}
}

func TestAMalformedAnnotationNamesNoSecret(t *testing.T) {
	ctx := testContext(t)
	for i, value := range []string{"../../kube-root-ca", "kube-root-ca.crt", "ABCDEF", "abcdef\n", ""} {
		nc := newNodeClaim(ctx, t, fmt.Sprintf("hostile-%d", i))
		s := newSpy(t)
		token, err := bootstrap.Mint(ctx, s, annotate(ctx, t, nc, value), seeded(t.Name()+value), clocktesting.NewFakeClock(start))
		if err != nil {
			t.Fatalf("Mint over annotation %q: %v", value, err)
		}
		forgetSecret(t, token.ID)
		if _, _, deletes, _ := s.report(); len(deletes) != 0 {
			t.Errorf("Mint over annotation %q deleted %v", value, deletes)
		}
		if got := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; got != token.ID {
			t.Errorf("annotation after Mint = %q, want the new token ID", got)
		}
		annotate(ctx, t, nc, value)
		setRegistered(ctx, t, nc)
		cleaner := newSpy(t)
		if _, err = bootstrap.NewController(cleaner).Reconcile(ctx, fresh(ctx, t, nc)); err != nil {
			t.Fatalf("Reconcile over annotation %q: %v", value, err)
		}
		if _, _, deletes, _ := cleaner.report(); len(deletes) != 0 {
			t.Errorf("cleanup over annotation %q deleted %v", value, deletes)
		}
		if _, ok := fresh(ctx, t, nc).Annotations[bootstrap.AnnotationTokenID]; ok {
			t.Errorf("cleanup kept the invalid annotation %q", value)
		}
	}
}

func TestMintRefusesANodeClaimWithoutIdentity(t *testing.T) {
	ctx := testContext(t)
	claims := map[string]*karpv1.NodeClaim{
		"nil":         nil,
		"no UID":      {ObjectMeta: metav1.ObjectMeta{Name: "no-uid"}},
		"no name":     {ObjectMeta: metav1.ObjectMeta{UID: "00000000-0000-4000-8000-000000000002"}},
		"UID too odd": {ObjectMeta: metav1.ObjectMeta{Name: "odd-uid", UID: "bad uid\n"}},
	}
	for name, nc := range claims {
		s := newSpy(t)
		if _, err := bootstrap.Mint(ctx, s, nc, seeded(name), clocktesting.NewFakeClock(start)); !errors.Is(err, bootstrap.ErrNoNodeClaim) {
			t.Errorf("%s: Mint error = %v, want ErrNoNodeClaim", name, err)
		}
		if _, _, _, calls := s.report(); calls != 0 {
			t.Errorf("%s: Mint made %d API calls", name, calls)
		}
	}
}

func TestMintLeavesTheCallersNodeClaimAlone(t *testing.T) {
	ctx := testContext(t)
	nc := fresh(ctx, t, newNodeClaim(ctx, t, "caller-copy"))
	before := nc.DeepCopy()
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	if !reflect.DeepEqual(nc, before) {
		t.Fatal("Mint changed the caller's NodeClaim; core patches that object later")
	}
}

func TestAFailedAnnotationLeavesNoNewSecret(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "patch-fails")
	s := newSpy(t)
	s.failPatch = true
	token, err := bootstrap.Mint(ctx, s, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if !errors.Is(err, errInjected) || token != (bootstrap.Token{}) {
		t.Fatalf("Mint with a failing annotation = %v, %v; want the patch error and no token", token, err)
	}
	_, creates, deletes, _ := s.report()
	if len(creates) != 1 || !slices.Equal(deletes, creates) {
		t.Fatalf("Secret creates %v, deletes %v; the new Secret must be deleted again", creates, deletes)
	}
	if _, ok := secretOf(ctx, t, strings.TrimPrefix(creates[0], bootstrap.NamePrefix)); ok {
		forgetSecret(t, strings.TrimPrefix(creates[0], bootstrap.NamePrefix))
		t.Fatal("the new Secret survived a failed annotation")
	}
}

func TestCleanupAfterAFailedAnnotationSurvivesACanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	nc := newNodeClaim(ctx, t, "patch-canceled")
	s := newSpy(t)
	s.onPatch = cancel
	token, err := bootstrap.Mint(ctx, s, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if !errors.Is(err, context.Canceled) || token != (bootstrap.Token{}) {
		t.Fatalf("Mint canceled during its patch = %v, %v; want a canceled error and no token", token, err)
	}
	_, creates, _, _ := s.report()
	if len(creates) != 1 {
		t.Fatalf("Secret creates %v, want one", creates)
	}
	id := strings.TrimPrefix(creates[0], bootstrap.NamePrefix)
	forgetSecret(t, id)
	if _, ok := secretOf(testContext(t), t, id); ok {
		t.Fatal("the new Secret of a canceled mint stays until it expires")
	}
}

func TestCleanupAfterAFailedAnnotationIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kube := interceptor.NewClient(clientfake.NewClientBuilder().WithScheme(scheme.Scheme).Build(), interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return errInjected
			},
			Delete: func(ctx context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
				<-ctx.Done()
				return ctx.Err()
			},
		})
		nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "delete-hangs", UID: "00000000-0000-4000-8000-000000000005"}}
		began := time.Now()
		_, err := bootstrap.Mint(context.Background(), kube, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
		if took := time.Since(began); !errors.Is(err, errInjected) || !errors.Is(err, context.DeadlineExceeded) || took != bootstrap.CleanupTimeout || took > 10*time.Second {
			t.Fatalf("Mint with a hung cleanup = %v after %v, want both errors after %v", err, took, bootstrap.CleanupTimeout)
		}
	})
}

func TestAPatchConflictIsRetriedQuietly(t *testing.T) {
	ctx := testContext(t)
	nc := newNodeClaim(ctx, t, "conflict")
	token, err := bootstrap.Mint(ctx, env.Client, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	forgetSecret(t, token.ID)
	setRegistered(ctx, t, nc)
	stale, latest := fresh(ctx, t, nc), fresh(ctx, t, nc)
	latest.Labels = map[string]string{"team": "platform"}
	if err = env.Client.Update(ctx, latest); err != nil {
		t.Fatalf("update NodeClaim: %v", err)
	}
	c := bootstrap.NewController(env.Client)
	if res, err := c.Reconcile(ctx, stale); err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > time.Minute {
		t.Fatalf("Reconcile of a stale NodeClaim = %+v, %v; want a quiet retry", res, err)
	}
	if res, err := c.Reconcile(ctx, fresh(ctx, t, nc)); err != nil || res.RequeueAfter != 0 {
		t.Fatalf("the retry = %+v, %v; want it done", res, err)
	}
	after := fresh(ctx, t, nc)
	if _, ok := after.Annotations[bootstrap.AnnotationTokenID]; ok || after.Labels["team"] != "platform" {
		t.Fatalf("after the retry: annotations %v, labels %v; want the token gone and the other write kept", after.Annotations, after.Labels)
	}
}

func TestATokenNeverPrintsItsSecret(t *testing.T) {
	ctx := testContext(t)
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "printer", UID: "00000000-0000-4000-8000-000000000003"}}
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nc).Build()
	token, err := bootstrap.Mint(ctx, kube, nc, seeded(t.Name()), clocktesting.NewFakeClock(start))
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	_, secret := split(t, token)
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("minted", "token", token)
	slog.New(slog.NewTextHandler(&logs, nil)).Info("minted", "token", token)
	raw, err := json.Marshal(token)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	outputs := map[string]string{
		"Sprint":   fmt.Sprint(token),
		"verbs":    fmt.Sprintf("%v %+v %#v %s %q %x %X %d", token, token, token, token, token, token, token, token),
		"pointer":  fmt.Sprintf("%v %+v", &token, &token),
		"error":    fmt.Errorf("mint failed for %v", token).Error(),
		"json":     string(raw),
		"slog":     logs.String(),
		"in slice": fmt.Sprintf("%v", []bootstrap.Token{token}),
	}
	type parent struct {
		token bootstrap.Token
		list  []bootstrap.Token
		named map[string]bootstrap.Token
	}
	hidden := parent{token: token, list: []bootstrap.Token{token}, named: map[string]bootstrap.Token{"a": token}}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X"} {
		outputs["hidden in a struct with "+verb] = fmt.Sprintf(verb, hidden)
		outputs["hidden behind a pointer with "+verb] = fmt.Sprintf(verb, &hidden)
	}
	for name, out := range outputs {
		if out = strings.ToLower(out); strings.Contains(out, secret) || strings.Contains(out, hex.EncodeToString([]byte(secret))) {
			t.Errorf("%s output holds the token secret", name)
		}
	}
	if !strings.Contains(fmt.Sprint(token), token.ID) {
		t.Errorf("Sprint(token) = %q, want the public token ID in it", fmt.Sprint(token))
	}
}
