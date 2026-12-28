package coreext_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/coreext"
)

func TestCoreLearnsTheVolumeZoneAndTheCiliumTaint(t *testing.T) {
	taint := &corev1.Taint{Key: coreext.CiliumAgentTaint, Value: "true", Effect: corev1.TaintEffectNoExecute}
	if scheduling.IsKnownEphemeralTaint(taint) {
		t.Fatal("core already knows the Cilium taint, so Register is not needed for it")
	}
	coreext.Register()
	coreext.Register()
	if !scheduling.IsKnownEphemeralTaint(taint) {
		t.Error("the Cilium taint still blocks a new node")
	}
	reqs := scheduling.NewLabelRequirements(map[string]string{coreext.VolumeZoneLabel: "pl-waw-1"})
	if !reqs.Get(corev1.LabelTopologyZone).Has("pl-waw-1") || reqs.Get(corev1.LabelTopologyZone).Has("pl-waw-2") {
		t.Errorf("a volume in pl-waw-1 does not bind its pod to that zone: %s", reqs)
	}
}
