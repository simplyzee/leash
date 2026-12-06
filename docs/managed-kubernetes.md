---
title: EKS, GKE and AKS
description: Which network backend Leash uses on each managed Kubernetes service, and what to set up first.
---

Leash enforces egress through your cluster's network policy engine, and that
differs between clouds. This page says which backend to use on each, and what to
turn on first.

:::caution[Not yet tested end to end]
These notes come from each provider's documentation. Leash's own tests run on
kind, with and without Cilium. If you run Leash on one of these services, please
[open an issue](https://github.com/simplyzee/leash/issues/new/choose) with what
worked and what didn't.
:::

## At a glance

| Cluster | Backend | Domain-name rules (`fqdns`) |
|---|---|---|
| EKS with the VPC CNI, or EKS Auto Mode | `kubernetes` | No |
| EKS with Cilium installed as the CNI | `cilium` | Yes |
| GKE with Dataplane V2 (all Autopilot clusters) | `kubernetes` | No |
| GKE Standard with Calico network policy | `kubernetes` | No |
| AKS, Azure CNI powered by Cilium, with ACNS | `cilium`, set explicitly | Yes |
| AKS, Azure CNI powered by Cilium, without ACNS | `kubernetes` | No |
| AKS with Azure Network Policy Manager or Calico | `kubernetes` | No |

With the `kubernetes` backend, `fqdns` rules fail closed and the policy reports
`Degraded`. Allow external services with `cidrs` instead, or reach them through
the gateway. The kill switch also can't override other network policies there.
See [How Leash works](how-it-works.md#network-backends).

The default backend, `auto`, picks these for you, except on AKS with ACNS. The
cluster gives no sign that ACNS is on, so `auto` picks `kubernetes` on every AKS
cluster running Cilium, which fails closed. With ACNS, set the backend yourself:

```sh
helm install leash simplyzee/leash -n leash-system --create-namespace \
  --set controller.networkBackend=cilium
```

The operator logs which backend it chose and why (`network backend selected`).
Leash versions before v0.5.0 pick Cilium whenever the CiliumNetworkPolicy API
exists, so on those set `controller.networkBackend=kubernetes` on GKE Dataplane
V2 and on AKS without ACNS.

## EKS

**Turn on network policy first.** The VPC CNI accepts NetworkPolicies without
enforcing them unless network policy is enabled. Leash can't tell, so agents
would run with no egress limits.

On a cluster with the VPC CNI add-on (version 1.14 or later):

```sh
aws eks update-addon --cluster-name <cluster> --addon-name vpc-cni \
  --resolve-conflicts PRESERVE \
  --configuration-values '{"enableNetworkPolicy": "true"}'
```

On EKS Auto Mode, enable the network policy controller:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: amazon-vpc-cni
  namespace: kube-system
data:
  enable-network-policy-controller: "true"
```

Leash picks the `kubernetes` backend on its own here. Optionally, set the VPC
CNI's `NETWORK_POLICY_ENFORCING_MODE` to `strict`, so new pods start with no
access until their policies are applied.

For domain-name rules, run Cilium as the cluster's CNI. That isn't available on
EKS Auto Mode.

**Amazon Bedrock:** give the gateway's ServiceAccount an IAM role with IRSA or
EKS Pod Identity, and it signs model calls itself. See
[Provider kinds](gateway.md#provider-kinds).

## GKE

**Dataplane V2**, which all Autopilot clusters use, always enforces
NetworkPolicy. It doesn't support the CiliumNetworkPolicy API, so Leash uses its `kubernetes`
backend.

**Standard clusters without Dataplane V2** need network policy enforcement
(Calico) turned on:

```sh
gcloud container clusters update <cluster> --update-addons=NetworkPolicy=ENABLED
gcloud container clusters update <cluster> --enable-network-policy
```

The second command recreates the node pools.

## AKS

**Azure CNI powered by Cilium with Advanced Container Networking Services
(ACNS)** supports domain-name rules. Set `controller.networkBackend=cilium` to
use them:

```sh
az aks create ... --network-plugin azure --network-dataplane cilium --enable-acns
```

ACNS is a paid add-on. **Without it**, AKS supports only layer 3 and 4 Cilium
policies, but Leash's Cilium policies use domain-name and DNS rules. Leash
uses its `kubernetes` backend.

**Azure Network Policy Manager or Calico:** Leash picks the `kubernetes`
backend on its own.

On Azure CNI powered by Cilium, `ipBlock` rules can't match pod or node IPs. Use
`endpoints`, not `cidrs`, for anything inside the cluster.

**Azure OpenAI:** the gateway can authenticate with Entra ID through Azure
Workload Identity instead of a key. See [Provider kinds](gateway.md#provider-kinds).

## Everywhere

- **Node-local DNS caches** (GKE NodeLocal DNSCache, AKS LocalDNS) aren't
  supported yet. Leash only allows DNS to the `kube-dns` pods, so with a cache
  in the way, agent pods can't resolve names.
- **Agent pods can't use `hostNetwork`.** Network policies don't apply to them,
  and the gateway can't tell them apart.

## Check it works

After installing, with one agent and its AgentPolicy in place:

```sh
# Which backend, and anything it can't enforce
kubectl leash status -n agents
kubectl -n agents get agentpolicy <name> -o jsonpath='{.status.backend}{"\n"}'

# Something the policy allows, then something it doesn't
kubectl -n agents exec deploy/<agent> -- curl -sS -m 5 -o /dev/null -w '%{http_code}\n' <allowed URL>
kubectl -n agents exec deploy/<agent> -- curl -sS -m 5 https://example.com    # should time out

# The kill switch
kubectl leash freeze <name> -n agents
kubectl -n agents exec deploy/<agent> -- curl -sS -m 5 <allowed URL>          # should now time out
kubectl leash unfreeze <name> -n agents
```

With the `kubernetes` backend, use an `endpoints` or `cidrs` destination as the
allowed one: its `fqdns` rules aren't applied.

If the destination that isn't allowed still answers, network policy isn't being
enforced. Check the setup steps above for your cluster, and look for
`EgressWidened` in `kubectl leash status`.
