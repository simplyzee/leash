---
title: Install
description: Install the Leash operator and gateway with Helm or plain manifests.
---

Leash installs into the `leash-system` namespace: the operator, and two gateway
replicas that agents send their model and MCP calls through.

## Before you start

- Kubernetes 1.30 or later, with a network plugin that enforces NetworkPolicy.
- [Cilium](https://cilium.io), if you want egress rules by domain name. Without
  it Leash uses standard NetworkPolicy, which can't match domain names, and the
  policy's `Degraded` condition says which rules it couldn't enforce.
- [HashiCorp Vault](https://www.vaultproject.io), only if you use
  `AgentIdentity` for credentials.

On EKS, GKE or AKS, read [EKS, GKE and AKS](managed-kubernetes.md) first: some
need network policy turned on, or the backend set explicitly.

## Helm

```sh
helm repo add simplyzee https://charts.simplyzee.dev
helm install leash simplyzee/leash \
  -n leash-system --create-namespace
```

Or pull the chart straight from GitHub Container Registry:

```sh
helm install leash oci://ghcr.io/simplyzee/charts/leash \
  -n leash-system --create-namespace
```

See [Helm values](helm-values.md) for the settings you're most likely to change.
Upgrading from v0.x? See [Versions and upgrades](upgrading.md).

## Plain manifests

```sh
kubectl apply -f https://github.com/simplyzee/leash/releases/latest/download/install.yaml
```

From v0.5.0, images, charts and binaries are signed and come with build
provenance. See [Verify a release](verify.md).

## Check it's running

```sh
kubectl -n leash-system get pods
```

You should see the controller and two gateway replicas `Running`.

## Give the gateway your provider keys

Agents never hold provider keys: the gateway adds them to each call.

```sh
kubectl -n leash-system create secret generic leash-gateway-credentials \
  --from-literal=ANTHROPIC_API_KEY=sk-ant-...
```

With the chart, point it at that Secret:

```yaml
gateway:
  credentials:
    existingSecret: leash-gateway-credentials
```

## Add the kubectl plugin

```sh
kubectl krew install leash
```

The Krew listing is in review. Until then, download `kubectl-leash` from the
[latest release](https://github.com/simplyzee/leash/releases/latest). See
[kubectl leash](kubectl-leash.md).

## Uninstall

```sh
helm uninstall leash -n leash-system
```

:::caution
Helm leaves the CRDs installed, so your AgentPolicies and AgentIdentities are
kept. Delete them with kubectl if you want them gone.
:::
