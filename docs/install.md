# Installation

> [!WARNING]
> **Pre-production only. Do not use it in production.**

You need `scw` (logged in), `kubectl`, `helm` and `jq`. Run all steps in one terminal. Replace every value
that starts with `YOUR_`.

```bash
git clone --branch v0.1.0 https://github.com/TomasMocarsky/karpenter-kapsule.git
cd karpenter-kapsule
export REGION=YOUR_REGION ZONE=YOUR_ZONE NAME=YOUR_CLUSTER_NAME
```

## 1. Project and network

```bash
export PROJECT_ID=$(scw account project create name=$NAME -o json | jq -r .id)
export NETWORK_ID=$(scw vpc private-network create name=$NAME project-id=$PROJECT_ID region=$REGION -o json | jq -r .id)
export GATEWAY_ID=$(scw vpc-gw gateway create name=$NAME project-id=$PROJECT_ID zone=$ZONE -o json | jq -r .id)
```

Wait until `scw vpc-gw gateway get $GATEWAY_ID zone=$ZONE` shows `running`, then connect it:

```bash
scw vpc-gw gateway-network create gateway-id=$GATEWAY_ID private-network-id=$NETWORK_ID \
  enable-masquerade=true push-default-route=true zone=$ZONE

export GATEWAY_IP=$(scw vpc-gw gateway get $GATEWAY_ID zone=$ZONE -o json | jq -r .ipv4.address)
echo "$GATEWAY_IP"
```

The last line must print an address.

## 2. Cluster

A security group covers one zone. For more zones, create one in each and add it to `zones` in step 5:

```bash
export GROUP_ID=$(scw instance security-group create name=$NAME-karpenter project-id=$PROJECT_ID zone=$ZONE \
  inbound-default-action=drop stateless=false -o json | jq -r '.security_group.id // .id')

export CLUSTER_ID=$(scw k8s cluster create name=$NAME type=kapsule cni=cilium project-id=$PROJECT_ID region=$REGION \
  private-network-id=$NETWORK_ID auto-upgrade.enable=false \
  pools.0.name=fixed pools.0.node-type=DEV1-M pools.0.size=2 pools.0.zone=$ZONE \
  pools.0.autoscaling=false pools.0.autohealing=true \
  pools.0.public-ip-disabled=true pools.0.security-group-id=$GROUP_ID -o json | jq -r .id)

scw k8s cluster wait $CLUSTER_ID region=$REGION wait-for-pools=true
```

Karpenter itself runs on the pool `fixed` and never changes it. Keep automatic upgrades off: Kapsule could otherwise
upgrade all nodes at once.

Let only your address and the gateway reach the cluster:

```bash
scw k8s acl set cluster-id=$CLUSTER_ID region=$REGION acls.0.ip=YOUR_IP/32 acls.1.ip=$GATEWAY_IP/32
scw k8s kubeconfig install $CLUSTER_ID region=$REGION
kubectl get nodes
```

Go on when both nodes are `Ready`.

## 3. API key

> [!CAUTION]
> This key can delete every cluster in its Project. Use a Project of its own.

> [!NOTE]
> Scaleway IAM does not support OIDC (workload identity federation) for pods, so Karpenter needs an API key.

Choose an end date and write it as `YYYY-MM-DDT00:00:00Z`. After that day Karpenter can no longer create or delete
nodes.

```bash
export EXPIRES=YOUR_END_DATE

export APP_ID=$(scw iam application create name=$NAME-karpenter -o json | jq -r .id)
scw iam policy create name=$NAME-karpenter application-id=$APP_ID rules.0.project-ids.0=$PROJECT_ID \
  rules.0.permission-set-names.0=KubernetesFullAccess \
  rules.0.permission-set-names.1=InstancesServerRead \
  rules.0.permission-set-names.2=InstancesServerList \
  rules.0.permission-set-names.3=InstancesSecurityGroupRead \
  rules.0.permission-set-names.4=BlockStorageReadOnly \
  rules.0.permission-set-names.5=VPCGatewayReadOnly \
  "rules.0.condition=request.ip == \"$GATEWAY_IP\""
```

Store the key in the cluster:

```bash
kubectl create namespace karpenter
kubectl label namespace karpenter pod-security.kubernetes.io/enforce=restricted

umask 077
KEYS=$(mktemp -d)
scw iam api-key create application-id=$APP_ID default-project-id=$PROJECT_ID expires-at=$EXPIRES \
  description=karpenter -o json > $KEYS/key.json
jq -rj .access_key $KEYS/key.json > $KEYS/SCW_ACCESS_KEY
jq -rj .secret_key $KEYS/key.json > $KEYS/SCW_SECRET_KEY
kubectl create secret generic karpenter-key -n karpenter \
  --from-file=$KEYS/SCW_ACCESS_KEY --from-file=$KEYS/SCW_SECRET_KEY
rm -r $KEYS
```

## 4. Karpenter

Save this as `my-values.yaml`. `echo $PROJECT_ID $CLUSTER_ID` prints the two IDs:

```yaml
credentialsSecret: karpenter-key
settings:
  clusterName: YOUR_CLUSTER_NAME
  clusterID: YOUR_CLUSTER_ID
  region: YOUR_REGION
  projectID: YOUR_PROJECT_ID
```

```bash
helm install karpenter ./chart -n karpenter -f my-values.yaml
kubectl get pods -n karpenter
```

All other settings are in `chart/values.yaml`.

If the pods do not become `Ready`, look at `kubectl describe pods -n karpenter` and
`kubectl logs -n karpenter deployment/karpenter`.

## 5. Nodes

Save this as `nodes.yaml`. `echo $GROUP_ID` prints the security group:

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

```bash
kubectl apply -f nodes.yaml
kubectl get nodepools
```

Go on when `READY` is `True`. This takes about a minute.

## 6. Test

Save this as `test.yaml`:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: karpenter-test
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels:
      app: karpenter-test
  template:
    metadata:
      labels:
        app: karpenter-test
    spec:
      nodeSelector:
        karpenter.sh/nodepool: default
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.10
          resources:
            requests:
              cpu: "1"
              memory: 1Gi
```

```bash
kubectl apply -f test.yaml
kubectl get nodeclaims -w
```

A node appears. Run `kubectl delete -f test.yaml`, and it goes away after about 10 minutes.

## Without a gateway

For a test, every node can have a public address instead, which costs extra. Change these steps:

- Step 1: run only the first two commands.
- Step 2: set `pools.0.public-ip-disabled=false` and skip `scw k8s acl set`. Every address can then reach the cluster.
- Step 3: use the public addresses of both `fixed` nodes in the last line of the policy. `kubectl get nodes -o wide`
  shows them:

  ```bash
  "rules.0.condition=request.ip == \"YOUR_NODE_IP_1\" || request.ip == \"YOUR_NODE_IP_2\""
  ```

- Step 5: add `publicIP: true` under `spec` of the `KapsuleNodeClass`.

When a `fixed` node is replaced, its address changes. Update the policy, or Scaleway refuses the key.

## Replace broken nodes

Karpenter can replace a node that is not `Ready` for 30 minutes. This is off by default. To turn it on:

```bash
helm upgrade karpenter ./chart -n karpenter -f my-values.yaml --set settings.featureGates.nodeRepair=true
```

Add the setting to `my-values.yaml` too, or the next upgrade turns it off again.

Pods get 10 minutes to leave the node. After that they are stopped, even if a `PodDisruptionBudget` forbids it. If more
than 20 % of the nodes of a `NodePool`, rounded up, are broken, Karpenter replaces none of them. It also waits while
creation is paused or the disruption budget is used up.

## Pause

To stop new nodes, set the limit of every `NodePool` to 0. Karpenter still removes nodes that are empty or whose pods fit
on other nodes:

```bash
kubectl patch nodepool default --type merge -p '{"spec":{"limits":{"cpu":"0"}}}'
```

Do not scale the Karpenter deployment to 0 for this. Nodes are then not removed either, and you keep paying for them.

## Change the key

Do this before the end date. Create a new key for the same application:

```bash
export EXPIRES=YOUR_END_DATE
export OLD_KEY=$(kubectl get secret karpenter-key -n karpenter -o jsonpath='{.data.SCW_ACCESS_KEY}' | base64 -d)
export APP_ID=$(scw iam api-key get $OLD_KEY -o json | jq -r .application_id)

umask 077
KEYS=$(mktemp -d)
scw iam api-key create application-id=$APP_ID default-project-id=YOUR_PROJECT_ID expires-at=$EXPIRES \
  description=karpenter -o json > $KEYS/key.json
jq -rj .access_key $KEYS/key.json > $KEYS/SCW_ACCESS_KEY
jq -rj .secret_key $KEYS/key.json > $KEYS/SCW_SECRET_KEY
kubectl create secret generic karpenter-key-2 -n karpenter \
  --from-file=$KEYS/SCW_ACCESS_KEY --from-file=$KEYS/SCW_SECRET_KEY
rm -r $KEYS
```

Set `credentialsSecret: karpenter-key-2` in `my-values.yaml` and install it:

```bash
helm upgrade karpenter ./chart -n karpenter -f my-values.yaml
kubectl rollout status -n karpenter deployment/karpenter
```

When the rollout is done, delete the old key:

```bash
scw iam api-key delete $OLD_KEY
kubectl delete secret karpenter-key -n karpenter
```

## Upgrade

Get the new version of this repository with `git fetch --tags` and `git checkout YOUR_VERSION`. The chart uses the image of the same version. Then:

```bash
kubectl apply --server-side --force-conflicts -f chart/crds
helm upgrade karpenter ./chart -n karpenter -f my-values.yaml
```

## Remove

These steps delete all `NodePools` and their nodes. First check that `kubectl config current-context` names this cluster.

Keep this order, or the nodes stay and you keep paying for them:

1. `kubectl delete nodepools --all`, then wait until `kubectl get nodeclaims` is empty.
2. `scw k8s pool list cluster-id=YOUR_CLUSTER_ID region=YOUR_REGION` must show only your own pools. If a pool whose name
   starts with `karpenter-` is left, delete it in the Scaleway console.
3. `kubectl delete kapsulenodeclasses --all`
4. `helm uninstall karpenter -n karpenter`
5. `kubectl delete -f chart/crds`
6. Delete the API key, the application and the policy in the Scaleway console.

The cluster, its pool `fixed` and the gateway still cost money. Delete them in the console if you no longer need them.

## Troubleshooting

| You see | Do |
|---|---|
| `this controller does not run in the cluster named by --cluster-id` | Set `clusterID` to the ID of this cluster |
| `a file of the Scaleway API key is missing or holds no valid key` | [Store a new key](#change-the-key). The names must be `SCW_ACCESS_KEY` and `SCW_SECRET_KEY` |
| A `KapsuleNodeClass` is not ready | `kubectl describe kapsulenodeclass default` names the reason |
| A Karpenter pod stays `Pending` | Two copies need two nodes in the pool `fixed`. Add one or set `replicas: 1` |
| `ImagePullBackOff` | Check `image` in `my-values.yaml` |
| Nodes never become `Ready`, event `ServerNotJoined` | Check that the gateway runs and that its address may reach the cluster. After a few failures Karpenter waits up to 2 hours before it tries again. To try at once, run `kubectl rollout restart deployment/karpenter -n karpenter` |
| Your pod stays `Pending` | `kubectl describe pod YOUR_POD` and `kubectl describe nodeclaims` name the reason |
| A node is not removed | `kubectl describe node YOUR_NODE` names the reason, such as a `PodDisruptionBudget` |
| Event `CreationPaused` on a `KapsuleNodeClass` | Too many servers failed. The event says why and Karpenter tries again by itself |
| Event `LaunchFailed` | A new pool was changed or deleted before its server was ready. The event says what happened |
| Event `PoolKept` or `PoolLocked` | Karpenter may not delete this pool. The event says why. Delete it in the console, or you keep paying |
| Event `ServerLeft` | A server outlived its pool. Delete it in the console |
| Event `PoolDeleted` | Someone deleted the pool of a node. Karpenter moves the pods by itself |
| Event `PoolChanged` | Undo the change that the event names: the size, the autoscaling or the `karpenter-` tags |
| Event `NoNodeClaim` on a node | Drain the node and delete it. Karpenter then deletes its server |
| Event `KeyRefused` | [Store a new key](#change-the-key) |

To see the events, run `kubectl get events -n default --field-selector type=Warning`.
