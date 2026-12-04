---
title: AgentPolicy
description: Every field of the AgentPolicy resource, and what its status tells you.
---

One `AgentPolicy` per group of agent pods. It sets their egress, models, token
budget, MCP tools and kill switch. Short name: `agp`.

```yaml
apiVersion: leash.simplyzee.dev/v1alpha1
kind: AgentPolicy
metadata:
  name: claude-agent
  namespace: agents
spec:
  agentSelector:
    matchLabels:
      app: claude-agent
  egress:
    fqdns:
    - matchName: api.github.com
      ports: [443]
    - matchPattern: "*.githubusercontent.com"
    endpoints:
    - namespace: vault
      selector:
        matchLabels:
          app.kubernetes.io/name: vault
      ports: [8200]
  models:
    allow: ["claude-sonnet-*"]
    dailyTokenBudget: 2000000
  mcp:
    approvalTimeout: 2m
    servers:
    - name: github
      denyTools: ["delete_*"]
      requireApproval: ["merge_pull_request"]
  frozen: false
  onFreeze:
    scaleToZero: true
```

## Spec

| Field | What it does |
|---|---|
| `agentSelector` | Labels of the agent pods. Required and can't be empty, so a typo can't select a whole namespace. |
| `egress.fqdns[]` | Domain names, by `matchName` or `matchPattern`, with optional `ports`. Needs Cilium. |
| `egress.endpoints[]` | In-cluster pods, by `namespace` and `selector`, with `ports`. |
| `egress.cidrs[]` | IP ranges, by `cidr`, with `except` and `ports`. |
| `egress.dns` | Which DNS server the pods may use, by `namespace` and `matchLabels`. |
| `models.allow` | Model names the agents may call. `*` globs are allowed. |
| `models.dailyTokenBudget` | Input plus output tokens per UTC day, shared by every pod the policy selects. |
| `models.dailyCostBudget` | US dollars per UTC day, as a string such as `"25.00"`, priced from the gateway's [prices](models-and-budgets.md#prices). Unpriced models are refused while it's set. |
| `mcp.servers[]` | Per MCP server: `name`, and `allowTools`, `denyTools` and `requireApproval`, each accepting globs. `denyTools` wins, then `requireApproval`, then `allowTools`. |
| `mcp.servers[].toolRules` | Deny a call, or hold it for approval, based on its arguments. See [Rules on tool arguments](tool-rules.md). |
| `mcp.redaction` | Replace secrets in what MCP servers send back. On by default. See [Redact secrets](redaction.md). |
| `mcp.approvalTimeout` | How long a held call waits for a human, from `30s` to `1h`. Default `5m`. |
| `rateLimits` | Per-minute limits on model requests, model tokens and tool calls. See [Rate limits](rate-limits.md). |
| `frozen` | The [kill switch](kill-switch.md). |
| `onFreeze.scaleToZero` | Also scale the agents' Deployments and StatefulSets to zero while frozen. |

## Status

| Field | What it shows |
|---|---|
| `phase` | `Enforced`, `Frozen` or `Error`. |
| `backend` | `cilium` or `kubernetes`. |
| `networkPolicy` | The name of the policy Leash generated. |
| `usage` | Today's tokens (`day`, `inputTokens`, `outputTokens`, `totalTokens`), spend (`costMicros`, and `cost` in dollars) and whether a budget is `exhausted`. |
| `rateLimited` | The last rate limit reached, and when. |
| `scaledDown` | Workloads the kill switch scaled to zero, with the replicas to restore. |
| `frozenAt` | When the kill switch was last engaged. |
| `conditions` | `Ready`, `Degraded` and `EgressWidened`. See [Metrics and conditions](metrics-and-conditions.md). |

:::note
Each agent pod must be selected by exactly one AgentPolicy. If two select the
same pod, the gateway refuses its calls until you split the selectors.
:::
