package bootstrap

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

const (
	TTL               = 20 * time.Minute
	CleanupTimeout    = 5 * time.Second
	Namespace         = "kube-system"
	NamePrefix        = "bootstrap-token-"
	AnnotationTokenID = "autoscaling.pepecloud.io/bootstrap-token-id"
	LabelNodeClaimUID = "autoscaling.pepecloud.io/nodeclaim-uid"
	ExtraGroups       = "system:bootstrappers:kubeadm:default-node-token"
	alphabet          = "abcdefghijklmnopqrstuvwxyz0123456789"
	unbiased          = 256 / len(alphabet) * len(alphabet)
	idLength          = 6
	secretLength      = 16
	maxRounds         = 16
)

var (
	ErrNoNodeClaim    = errors.New("a bootstrap token needs a NodeClaim with a name and a UID")
	ErrInvalidTokenID = errors.New("invalid bootstrap token ID")
	ErrRandom         = errors.New("the random source gave too few usable bytes")
	idSyntax          = regexp.MustCompile(`^[a-z0-9]{6}$`)
)

type Token struct {
	ID     string
	secret *string
}

func (t Token) Value() string {
	if t.secret == nil {
		return ""
	}
	return t.ID + "." + *t.secret
}

func (t Token) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, NamePrefix+t.ID); err != nil {
		return
	}
}

type Minter struct {
	kube client.Client
	rnd  io.Reader
	clk  clock.PassiveClock
}

func NewMinter(kube client.Client, clk clock.PassiveClock) *Minter {
	return &Minter{kube: kube, rnd: rand.Reader, clk: clk}
}

func (m *Minter) Mint(ctx context.Context, nc *karpv1.NodeClaim) (Token, error) {
	return Mint(ctx, m.kube, nc, m.rnd, m.clk)
}

func Mint(ctx context.Context, kube client.Client, nc *karpv1.NodeClaim, rnd io.Reader, clk clock.PassiveClock) (Token, error) {
	if nc == nil || nc.Name == "" || nc.UID == "" || len(validation.IsValidLabelValue(string(nc.UID))) > 0 {
		return Token{}, ErrNoNodeClaim
	}
	token, err := generate(rnd)
	if err != nil {
		return Token{}, err
	}
	if old, ok := nc.Annotations[AnnotationTokenID]; ok {
		err = Delete(ctx, kube, old)
		if errors.Is(err, ErrInvalidTokenID) {
			log.FromContext(ctx).Info("ignored an invalid bootstrap token annotation", "nodeclaim", nc.Name)
		} else if err != nil {
			return Token{}, fmt.Errorf("delete the previous bootstrap token of NodeClaim %s: %w", nc.Name, err)
		}
	}
	err = kube.Create(ctx, token.object(nc.UID, clk.Now().Add(TTL)))
	if err != nil {
		return Token{}, fmt.Errorf("create bootstrap token %s: %w", token.ID, err)
	}
	err = annotate(ctx, kube, nc.Name, token.ID)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
		defer cancel()
		return Token{}, errors.Join(err, Delete(cleanup, kube, token.ID))
	}
	return token, nil
}

func Delete(ctx context.Context, kube client.Client, tokenID string) error {
	if !idSyntax.MatchString(tokenID) {
		return ErrInvalidTokenID
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: NamePrefix + tokenID, Namespace: Namespace}}
	if err := kube.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete bootstrap token %s: %w", tokenID, err)
	}
	return nil
}

func (t Token) object(uid types.UID, expires time.Time) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      NamePrefix + t.ID,
			Namespace: Namespace,
			Labels:    map[string]string{LabelNodeClaimUID: string(uid)},
		},
		Type: corev1.SecretTypeBootstrapToken,
		Data: map[string][]byte{
			"token-id":                       []byte(t.ID),
			"token-secret":                   []byte(*t.secret),
			"expiration":                     []byte(expires.UTC().Format(time.RFC3339)),
			"usage-bootstrap-authentication": []byte("true"),
			"auth-extra-groups":              []byte(ExtraGroups),
		},
	}
}

func annotate(ctx context.Context, kube client.Client, name, tokenID string) error {
	target := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: name}}
	before := target.DeepCopy()
	target.Annotations = map[string]string{AnnotationTokenID: tokenID}
	if err := kube.Patch(ctx, target, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("annotate NodeClaim %s with its bootstrap token: %w", name, err)
	}
	return nil
}

func generate(rnd io.Reader) (Token, error) {
	id, err := draw(rnd, idLength)
	if err != nil {
		return Token{}, err
	}
	secret, err := draw(rnd, secretLength)
	if err != nil {
		return Token{}, err
	}
	return Token{ID: id, secret: &secret}, nil
}

func draw(rnd io.Reader, n int) (string, error) {
	out := make([]byte, 0, n)
	for range maxRounds {
		buf := make([]byte, n-len(out))
		if _, err := io.ReadFull(rnd, buf); err != nil {
			return "", fmt.Errorf("read the random source: %w", err)
		}
		for _, b := range buf {
			if int(b) < unbiased {
				out = append(out, alphabet[int(b)%len(alphabet)])
			}
		}
		if len(out) == n {
			return string(out), nil
		}
	}
	return "", ErrRandom
}
