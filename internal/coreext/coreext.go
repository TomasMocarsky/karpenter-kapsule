package coreext

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

const (
	VolumeZoneLabel  = "topology.csi.scaleway.com/zone"
	CiliumAgentTaint = "node.cilium.io/agent-not-ready"
)

func Register() {
	karpv1.NormalizedLabels[VolumeZoneLabel] = corev1.LabelTopologyZone
	if !slices.Contains(scheduling.KnownEphemeralTaintKeyPrefixes, CiliumAgentTaint) {
		scheduling.KnownEphemeralTaintKeyPrefixes = append(scheduling.KnownEphemeralTaintKeyPrefixes, CiliumAgentTaint)
	}
}
