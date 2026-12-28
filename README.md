# karpenter-kapsule

[Karpenter](https://karpenter.sh) for [Scaleway Kapsule](https://www.scaleway.com/en/kubernetes-kapsule/):

- **Watches** for pods that find no room in the cluster
- **Chooses** the cheapest Scaleway server type that fits the pods, is allowed by you and is in stock
- **Creates** the node through the Kapsule API, so Scaleway installs and joins it like any other node
- **Removes** nodes that are no longer needed, and moves pods to fewer or cheaper nodes. This is on by default

> [!WARNING]
> **Pre-production only. Do not use it in production.**

## Compatibility

| karpenter-kapsule | Kubernetes | Karpenter core |
|---|---|---|
| `0.1.0` | 1.31 or newer | 1.15.3 |

## Installation

You need a Kapsule cluster with a small pool for Karpenter itself, and a Scaleway API key. The key can delete every
cluster in its Project, so use a Project of its own. You pay for every node that Karpenter creates.

Follow the [installation guide](docs/install.md).

## Usage

Say where nodes run, which server types are allowed and how much they may add up to:

```yaml
apiVersion: autoscaling.pepecloud.io/v1alpha1
kind: KapsuleNodeClass
metadata:
  name: default
spec:
  zones:
    - name: YOUR_ZONE
      securityGroupID: YOUR_SECURITY_GROUP_ID
---
apiVersion: karpenter.sh/v1
kind: NodePool
metadata:
  name: default
spec:
  limits:
    cpu: "16"
    memory: 64Gi
  disruption:
    consolidationPolicy: WhenEmptyOrUnderutilized
    consolidateAfter: 10m
  template:
    spec:
      nodeClassRef:
        group: autoscaling.pepecloud.io
        kind: KapsuleNodeClass
        name: default
      requirements:
        - key: node.kubernetes.io/instance-type
          operator: In
          values: ["POP2-2C-8G", "POP2-4C-16G"]
```

| `KapsuleNodeClass` | Meaning | Default |
|---|---|---|
| `zones` | 1 to 3 zones, each with its security group | required |
| `rootVolume.type` | `sbs_5k` or `sbs_15k` | `sbs_5k` |
| `rootVolume.sizeGB` | Size of the disk, 20 to 10000 | `50` |
| `publicIP` | Gives every node a public address | `false` |
| `tags` | Your own tags on every pool, as `key=value` | none |

With `consolidationPolicy: WhenEmpty`, Karpenter removes only empty nodes. `NodePool` is explained in the [Karpenter documentation](https://karpenter.sh/docs/concepts/nodepools/). More examples:
[`samples/`](samples).

## Limits

- No GPU servers, and no servers with less than 2 CPUs or 4 GB of memory.
- A changed `KapsuleNodeClass` applies only to new nodes. If you remove a zone, Karpenter replaces the nodes in it.
- Nodes that stop working are replaced only if you [turn on node repair](docs/install.md#replace-broken-nodes).
- Karpenter does not check that Scaleway deleted the disks and addresses of removed servers. Look in the console.

## Development

```bash
make test
make lint
```

Tests for a real cluster are in [`test/e2e/`](test/e2e).

## License

[Apache License 2.0](LICENSE)
