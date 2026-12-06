---
title: AgentIdentity
description: Short-lived, scoped Vault credentials for an agent, tied to its AgentPolicy's kill switch.
---

An `AgentIdentity` gives an agent's ServiceAccount short-lived Vault tokens,
limited to the paths you list and cut off by its AgentPolicy's kill switch.
Short name: `aid`. Setting up Vault itself is in [Vault credentials](vault.md).

```yaml
apiVersion: leash.simplyzee.dev/v1alpha1
kind: AgentIdentity
metadata:
  name: claude-agent
  namespace: agents
spec:
  serviceAccountName: claude-agent
  policyRef:
    name: claude-agent
  vault:
    ttl: 10m
    secretPaths:
    - secret/data/agents/claude/*
    - database/creds/claude-agent
    revokeOnFreeze:
    - database/creds/claude-agent
```

| Field | What it does |
|---|---|
| `serviceAccountName` | The ServiceAccount the agent pods run as. |
| `policyRef` | The AgentPolicy whose kill switch also freezes this identity. |
| `vault.secretPaths` | Paths the agents may read. `*` and `+` globs are allowed; `sys/`, `auth/` and `identity/` are refused, and each must be under the operator's [Vault allowlist](vault.md#which-paths-identities-may-grant). |
| `vault.ttl` | Token lifetime, from `1m` to `24h`. Default `15m`. |
| `vault.authMethod` | `kubernetes` (default) or `jwt`. With `jwt`, agents log in with a pod-bound token and Leash [revokes a pod's tokens when it exits](vault.md#tokens-that-end-with-their-pod). |
| `vault.authMount` | The auth mount. Default `kubernetes`, or `jwt` with `authMethod: jwt`. |
| `vault.audience` | With `authMethod: jwt`, the audience the pod's token must have. Default `vault`. |
| `vault.revokeOnFreeze` | Lease prefixes to revoke on freeze. Each must be one of `secretPaths` or under one. |

## What Leash creates in Vault

An ACL policy, an auth role (Kubernetes or JWT) and an entity, all named
`leash.<namespace>.<name>`. Agents log in with that role. Freezing disables the
entity, so their tokens are rejected at once. With `authMethod: jwt`, a pod's
tokens are also revoked when the pod exits.

## Warnings

The identity reports when it isn't tied to a policy:

- **`PolicyLinked`** is False when `policyRef` isn't set (`NoPolicyRef`) or
  names an AgentPolicy that doesn't exist (`PolicyNotFound`). Freezing a policy
  doesn't reach an unlinked identity, and nothing checks its pods for
  guardrails. A warning event says so when it happens.

It also checks the pods around it:

- **`UnguardedPods`:** pods run as its ServiceAccount without being selected by
  its AgentPolicy. They could read its Vault secrets with no egress allowlist
  or kill switch.
- **`PodsWithoutIdentity`:** agent pods selected by the policy run as some other
  ServiceAccount, so they can't log in as this identity.
