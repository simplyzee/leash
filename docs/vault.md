---
title: Vault credentials
description: Short-lived, scoped Vault tokens for agents with AgentIdentity, and setting up Vault for Leash.
---

An `AgentIdentity` gives agents short-lived Vault tokens, scoped to the secrets they
need, that the `AgentPolicy` kill switch can cut off instantly.

For each identity Leash manages three Vault objects, all named
`leash.<namespace>.<identity>`:

| Object | Purpose |
|---|---|
| ACL policy | `read` on each path in `spec.vault.secretPaths` |
| Auth role | Kubernetes auth (default) or [JWT auth](#tokens-that-end-with-their-pod), bound to the agent ServiceAccount and namespace. Tokens last `spec.vault.ttl` (default 15m) and can't be renewed past it |
| Identity entity and alias | The entity the agents' tokens belong to. Disabled while the linked `AgentPolicy` is frozen |

Disabling an entity makes Vault reject that entity's tokens on their next request,
so there's no wait for TTLs to run out. Together with the network kill switch,
freezing an agent cuts off both where it can connect and what it can authenticate as.

## 1. Set up the Kubernetes auth method

If you don't already have one:

```sh
vault auth enable kubernetes
vault write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc
```

## 2. Give Leash its own Vault role

Leash logs in with its ServiceAccount (`leash-controller-manager` in `leash-system`)
and needs this policy:

```hcl
# Manage Leash's own policies and roles
path "sys/policies/acl/leash.*"      { capabilities = ["create", "read", "update", "delete"] }
path "auth/kubernetes/role/leash.*"  { capabilities = ["create", "read", "update", "delete"] }

# Find the auth mount accessor (needed to create entity aliases)
path "sys/auth"                      { capabilities = ["read", "sudo"] }

# Entities: create, look up, enable/disable, delete
path "identity/lookup/entity"        { capabilities = ["update"] }
path "identity/entity"               { capabilities = ["create", "update"] }
path "identity/entity/name/leash.*"  { capabilities = ["read"] }
path "identity/entity/id/*"          { capabilities = ["read", "update", "delete"] }
path "identity/entity-alias"         { capabilities = ["create", "update"] }
```

```sh
vault policy write leash leash-operator.hcl
vault write auth/kubernetes/role/leash \
  bound_service_account_names=leash-controller-manager \
  bound_service_account_namespaces=leash-system \
  token_policies=leash \
  token_ttl=1h
```

If your agents use a different auth mount, change `auth/kubernetes/` above to match.

> **Trust boundary.** Leash's own Vault token can write policies, so Leash
> itself is a Vault administrator in practice: protect its namespace and
> ServiceAccount accordingly. What it grants *on behalf of* an `AgentIdentity`
> is limited by the allowlist in step 3.

## 3. Start Leash with Vault

```yaml
args:
- --vault-addr=https://vault.vault.svc:8200
- --vault-role=leash
- --vault-allowed-paths=secret/data/agents/{namespace}/,database/creds/{namespace}-
```

With the chart, set `vault.enabled`, `vault.address` and `vault.allowedPaths`.

### Which paths identities may grant

`--vault-allowed-paths` (`vault.allowedPaths` in the chart) lists the Vault
paths an `AgentIdentity` may grant its agents. Each entry is a prefix ending in
`/`, or an exact path, and `{namespace}` stands for the identity's namespace.
Every `secretPaths` entry must be under one of them, so a team that can create
`AgentIdentity` objects in its namespace can only grant its own secrets.

**It's required.** With no allowlist, identities that ask for Vault report
`VaultPathsNotAllowed` and get nothing, because anyone who can create an
`AgentIdentity` could otherwise grant themselves any secret Leash's token can.
If an identity's paths stop being allowed, Leash deletes the Vault policy and
role it made for it, which also cuts off tokens already issued.

TLS, namespaces and so on use the standard `VAULT_CACERT`, `VAULT_NAMESPACE`, etc.
environment variables. For local development, `VAULT_TOKEN` skips the login.

## 4. Create an identity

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
    ttl: 15m
    secretPaths:
    - secret/data/agents/claude/github-token
```

```console
$ kubectl get aid -n agents
NAME           PHASE    SERVICEACCOUNT   VAULT ROLE                 AGE
claude-agent   Active   claude-agent     leash.agents.claude-agent  1m
```

## 5. Log in from the agent

Run the agent pods as the ServiceAccount, then log in with the role from
`status.vault.role`:

```sh
vault write auth/kubernetes/login \
  role=leash.agents.claude-agent \
  jwt=@/var/run/secrets/kubernetes.io/serviceaccount/token
```

Vault Agent, the Vault CSI provider and Vault Secrets Operator all work with the
same role. If the agent's egress is restricted by an `AgentPolicy`, allow Vault in
it, for example:

```yaml
egress:
  endpoints:
  - namespace: vault
    selector:
      matchLabels:
        app.kubernetes.io/name: vault
    ports: [8200]
```

## Tokens that end with their pod

A Kubernetes auth login doesn't record which pod logged in, so a Vault token
outlives the pod it was issued to until its TTL runs out. With
`authMethod: jwt`, agents log in with a pod-bound ServiceAccount token
instead. Each Vault token then carries the pod's name and UID, and Leash
revokes a pod's tokens once it has finished, is being deleted, or is gone.

```yaml
spec:
  vault:
    authMethod: jwt
    audience: vault          # default
    secretPaths:
    - secret/data/agents/claude/*
```

**Set up the JWT auth method** to trust the cluster's ServiceAccount issuer:

```sh
vault auth enable jwt
vault write auth/jwt/config \
  oidc_discovery_url="$(kubectl get --raw /.well-known/openid-configuration | jq -r .issuer)" \
  oidc_discovery_ca_pem=@ca.crt
```

Vault fetches the discovery document without credentials. If your cluster
doesn't serve it anonymously, either allow that
(`kubectl create clusterrolebinding oidc-reviewer --clusterrole=system:service-account-issuer-discovery --group=system:unauthenticated`)
or give Vault the keys directly with `jwt_validation_pubkeys` and `bound_issuer`.

**Add to Leash's policy:**

```hcl
# Roles on the JWT mount
path "auth/jwt/role/leash.*"         { capabilities = ["create", "read", "update", "delete"] }

# Find and revoke the tokens of exited pods
path "auth/token/accessors"          { capabilities = ["list", "sudo"] }
path "auth/token/lookup-accessor"    { capabilities = ["update"] }
path "auth/token/revoke-accessor"    { capabilities = ["update"] }
```

Listing accessors needs `sudo`, and lets Leash see the metadata of every
token in its Vault namespace (not the tokens themselves). Leash only revokes
tokens issued by its own JWT roles that name a pod.

**Mount a pod-bound token** with the audience the role expects, and log in
with it:

```yaml
spec:
  serviceAccountName: claude-agent
  containers:
  - name: agent
    volumeMounts:
    - {name: vault-token, mountPath: /var/run/secrets/vault, readOnly: true}
  volumes:
  - name: vault-token
    projected:
      sources:
      - serviceAccountToken: {path: token, audience: vault, expirationSeconds: 600}
```

```sh
vault write auth/jwt/login role=leash.agents.claude-agent jwt=@/var/run/secrets/vault/token
```

The role only accepts tokens that name a pod, so the usual mounted
ServiceAccount token (also pod-bound) works too if its audience matches.

**How quickly.** Leash checks every `--vault-token-sweep-interval` (default
30s; chart value `vault.tokenSweepInterval`). Tokens of a pod are revoked on
the next check after it exits, and so are tokens from its JWT replayed later.
Leash learns about pods from its watch on them, so it knows pods that came and
went between two checks too. A token naming a pod Leash has never seen is given
two minutes first, so a new pod isn't caught before Leash's cache has it; that
also covers pods that exited while no Leash replica was leader. Each revocation is an event on the identity
(`VaultTokensRevoked`), an audit line (`identity.revoke_tokens`) and the
metric `leash_vault_tokens_revoked_total`.

**What it doesn't cover.** Vault checks the JWT itself, not with Kubernetes,
so a copied JWT still logs in after its pod is gone, until the JWT expires
(at least 10 minutes for projected tokens). Leash revokes those tokens on its
next check too, but they work in between. Keep `expirationSeconds` short.
Secrets already read, and dynamic credentials already issued, aren't taken
back; see [revoking dynamic credentials](#revoking-dynamic-credentials).

## Kill switch

```sh
kubectl -n agents patch agp claude-agent --type merge -p '{"spec":{"frozen":true}}'
```

The `AgentPolicy` denies all egress, and every `AgentIdentity` that references it
disables its Vault entity. Both report `Frozen`. Unfreeze to restore both.

### Revoking dynamic credentials

A disabled entity stops the agents' Vault tokens at once. But dynamic
credentials the agents were already issued (a database password from
`database/creds/...`, cloud keys from `aws/creds/...`) live outside Vault and
stay valid until their lease expires. To kill those too, list their lease
prefixes:

```yaml
spec:
  vault:
    secretPaths:
    - database/creds/claude-agent
    revokeOnFreeze:
    - database/creds/claude-agent
```

On freeze, Leash revokes every lease under each prefix (once per freeze;
`status.leasesRevokedAt` says when), and Vault deletes the database user or cloud
key behind each one. Until revocation succeeds the identity reports
`Ready=False` with reason `RevokeFailed`, and Leash retries.

- **Use roles dedicated to the agent.** Revocation hits every lease under the
  prefix, whoever holds it.
- **Each prefix must be one of `secretPaths` or under one,** so an identity can
  only revoke credentials its own agents can read. Otherwise the identity reports
  `InvalidIdentity` and Leash doesn't touch Vault for it.
- **Leash needs extra Vault rights,** and `sudo` is involved, so grant only the
  prefixes you use:

  ```hcl
  path "sys/leases/revoke-prefix/database/creds/claude-agent" { capabilities = ["update", "sudo"] }
  ```

## Notes

- **Existing entities.** If an agent logged in before the identity existed, Vault
  already made an entity for it. Leash adopts it (`status.vault.entityManaged: false`)
  and, on deletion, re-enables it rather than deleting it.
- **Changing the ServiceAccount, auth method or auth mount** removes the old role
  and entity and creates new ones.
- **Leash without Vault.** Identities with `spec.vault` report `Ready=False` with reason
  `VaultNotConfigured`. ServiceAccounts are still managed.
