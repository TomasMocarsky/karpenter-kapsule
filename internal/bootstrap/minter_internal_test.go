package bootstrap

import (
	"context"
	"crypto/rand"
	"regexp"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	clocktesting "k8s.io/utils/clock/testing"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

func TestProductionMintsFromCryptoRand(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	nc := &karpv1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Name: "production", UID: "00000000-0000-4000-8000-000000000004"}}
	kube := clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(nc).Build()
	m := NewMinter(kube, clk)
	if m.rnd != rand.Reader || m.clk != clk || m.kube != kube {
		t.Fatalf("NewMinter wires the reader %T and the clock %T; want crypto/rand.Reader and the given clock and client", m.rnd, m.clk)
	}
	token, err := m.Mint(context.Background(), nc)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`).MatchString(token.Value()) {
		t.Fatalf("token from crypto/rand has %d characters and the wrong form", len(token.Value()))
	}
}
