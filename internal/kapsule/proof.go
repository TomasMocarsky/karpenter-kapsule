package kapsule

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/TomasMocarsky/karpenter-kapsule/internal/kapsuleapi"
)

var (
	errCluster      = errors.New("the Kapsule cluster cannot be used")
	ErrWrongCluster = errors.New("this controller does not run in the cluster named by --cluster-id")
	ErrOwnNode      = errors.New("this controller runs on a node that Karpenter created; run it on a pool managed by Scaleway")
)

func Prove(ctx context.Context, reader client.Reader, api kapsuleapi.API, project, namespace, pod string) error {
	cluster, err := api.GetCluster(ctx)
	if err != nil {
		return fmt.Errorf("read the cluster: %w", err)
	}
	if unfit := usable(cluster, project); unfit != nil {
		return unfit
	}
	self := &corev1.Pod{}
	if err = reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: pod}, self); err != nil {
		return fmt.Errorf("read this controller's pod %s/%s: %w", namespace, pod, err)
	}
	node := &corev1.Node{}
	if err = reader.Get(ctx, client.ObjectKey{Name: self.Spec.NodeName}, node); err != nil {
		return fmt.Errorf("read this controller's node %s: %w", self.Spec.NodeName, err)
	}
	if _, made := node.Labels[karpv1.NodePoolLabelKey]; made {
		return ErrOwnNode
	}
	nodes, err := api.ListNodes(ctx)
	if err != nil {
		return fmt.Errorf("read the nodes of the cluster: %w", err)
	}
	for _, n := range nodes {
		if n.ProviderID != "" && n.ProviderID == node.Spec.ProviderID {
			return nil
		}
	}
	return ErrWrongCluster
}
