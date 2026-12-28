# Tests on a real cluster

They order up to three `DEV1-M` at once, and you pay for them. You need a `KapsuleNodeClass` named `default`, with more
than one zone for test 6. Test 8 needs your zone and security group in the file. Delete each test before you start the next:

```bash
kubectl apply -f test/e2e/0-pool.yaml
kubectl apply -f test/e2e/1-basic.yaml
kubectl delete -f test/e2e/1-basic.yaml
```

| File | What must happen |
|---|---|
| `1-basic.yaml` | One node appears and the pod runs |
| `2-scale-out.yaml` | Three pods run on three nodes |
| `3-too-much-memory.yaml` | The pod keeps waiting, no node appears |
| `4-too-much-cpu.yaml` | The pod keeps waiting, no node appears |
| `5-consolidation.yaml` | 20 pods run. Scale to 2, and only one node stays |
| `6-zone-spread.yaml` | The pods are spread over the zones |
| `7-no-toleration.yaml` | The pod keeps waiting, no node appears |
| `8-two-teams.yaml` | `app1` and `app2` each get their own node, with their own disk size. Scale `app1` to 2: the new pod keeps waiting, because its pool is at its limit |

Remove everything. The servers are gone when the second command shows nothing:

```bash
kubectl delete -f test/e2e/0-pool.yaml
kubectl get nodeclaims -l 'karpenter.sh/nodepool in (karpenter-test, app1, app2)'
```
