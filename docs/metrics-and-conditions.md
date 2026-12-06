---
title: Metrics, conditions and audit events
description: What Leash exposes to Prometheus, and what each status condition and reason means.
---

## Gateway metrics

On `:9090/metrics`:

| Metric | Labels |
|---|---|
| `leash_gateway_requests_total` | `namespace`, `policy`, `kind` (`model` or `mcp`), `outcome` |
| `leash_gateway_tokens_total` | `namespace`, `policy`, `provider`, `model`, `direction` (`input` or `output`) |
| `leash_gateway_redactions_total` | `namespace`, `policy`, `detector` |
| `leash_gateway_cost_usd_total` | `namespace`, `policy`, `provider`, `model`; US dollars, for models with a [price](models-and-budgets.md#prices) |

`outcome` is one of `allowed`, `denied`, `budget_exhausted`, `rate_limited`,
`approved`, `approval_denied` or `approval_error`.

```promql
# Tokens per policy over the last day
sum by (namespace, policy) (increase(leash_gateway_tokens_total[1d]))

# Spend per model over the last day, in dollars
sum by (model) (increase(leash_gateway_cost_usd_total[1d]))

# Refusals per minute
sum by (policy, outcome) (rate(leash_gateway_requests_total{outcome!~"allowed|approved"}[5m])) * 60
```

The operator serves the standard controller-runtime metrics on `:8080/metrics`,
and `leash_vault_tokens_revoked_total` (`namespace`, `identity`): Vault tokens
revoked because their pod exited, for identities with
[`authMethod: jwt`](vault.md#tokens-that-end-with-their-pod).

With [tracing](tracing.md) on, the gateway also sends a span per request.

## AgentPolicy conditions

| Condition | True means | Reasons |
|---|---|---|
| `Ready` | The policy is written to the network backend | `Enforced`, `Frozen`, `InvalidPolicy`, `BackendError`, `ScaleFailed` |
| `Degraded` | Some rules can't be enforced, and fail closed: egress rules this backend can't express, tool rules that don't compile, or invalid redaction settings | `UnsupportedRules`, `AllRulesEnforced` |
| `EgressWidened` | Other network policies also allow egress from these agents | `OtherPoliciesAllowEgress`, `NoOtherPolicies` |

## AgentIdentity conditions

| Condition | True means | Reasons |
|---|---|---|
| `Ready` | The Vault policy, role and entity are in place | `Active`, `Frozen`, `RevokeFailed`, `InvalidIdentity`, `ServiceAccountError`, `VaultNotConfigured`, `VaultPathsNotAllowed`, `VaultError`, `PolicyNotFound` |
| `PolicyLinked` | `policyRef` names an AgentPolicy that exists | `Linked`, `NoPolicyRef`, `PolicyNotFound` |
| `UnguardedPods` | Pods use this ServiceAccount without the AgentPolicy's guardrails | `UnguardedPods`, `AllPodsGuarded` |
| `PodsWithoutIdentity` | Agent pods run as a different ServiceAccount | `PodsWithoutIdentity`, `AllAgentsUseIdentity` |

## Kubernetes events

The operator also records events on the resources, such as `Frozen`,
`Unfrozen`, `ScaledToZero`, `Restored`, `LeasesRevoked`, `RevokeFailed`,
`VaultCleanupFailed` and `VaultTokensRevoked`:

```sh
kubectl -n agents get events --field-selector involvedObject.kind=AgentPolicy
```

## Audit events

Every gateway decision and kill-switch change is a JSON line on stdout. The
fields and how to ship them to Loki are in
[Audit trail and dashboards](audit.md#audit-log).
