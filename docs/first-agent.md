---
title: Leash your first agent
description: Point an agent at the Leash gateway, write its AgentPolicy and check it's enforced.
---

## 1. Label the agent's pods

An `AgentPolicy` selects pods by label. Give your agent's Deployment a label of
its own, for example `app: claude-agent`. Each agent pod must be selected by
exactly one AgentPolicy.

## 2. Send model calls through the gateway

Set the SDK's base URL to the gateway, and give it a placeholder key. SDKs
insist on having one; the gateway replaces it with the real key.

```sh
ANTHROPIC_BASE_URL=http://leash-gateway.leash-system.svc:8080/anthropic
ANTHROPIC_API_KEY=placeholder
```

| Upstream | Agent setting |
|---|---|
| Anthropic | `ANTHROPIC_BASE_URL=http://leash-gateway.leash-system.svc:8080/anthropic` |
| OpenAI | `OPENAI_BASE_URL=http://leash-gateway.leash-system.svc:8080/openai/v1` |
| Google Gemini | The SDK's base URL (`http_options.base_url` in the Gen AI SDKs): `http://leash-gateway.leash-system.svc:8080/gemini` |
| Amazon Bedrock | `AWS_ENDPOINT_URL_BEDROCK_RUNTIME=http://leash-gateway.leash-system.svc:8080/bedrock`, with placeholder `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`: the gateway re-signs each request with its own role |
| Azure OpenAI | `AZURE_OPENAI_ENDPOINT=http://leash-gateway.leash-system.svc:8080/azure` |
| MCP server `github` | `http://leash-gateway.leash-system.svc:8080/mcp/github` (Streamable HTTP) |

The provider names (`anthropic`, `bedrock`, …) are the ones in the gateway's
config; see [Provider kinds](gateway.md#provider-kinds) for Gemini, Bedrock
and Azure OpenAI.

## 3. Write the policy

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
  models:
    allow: ["claude-sonnet-*", "claude-haiku-*"]
    dailyTokenBudget: 2000000
  mcp:
    approvalTimeout: 2m
    servers:
    - name: github
      denyTools: ["delete_*"]
      requireApproval: ["merge_pull_request"]
```

:::tip
Egress to the gateway is added for you whenever a policy sets `models` or `mcp`.
You only list what the agent reaches directly.
:::

## 4. Check it

```sh
kubectl -n agents get agentpolicy claude-agent
kubectl leash status -n agents
```

`PHASE` should say `Enforced`. If it says `Error`, `kubectl describe agentpolicy
claude-agent` shows the `Ready` condition with the reason.

## Next

- Give the agent Vault credentials with an [AgentIdentity](agentidentity.md).
- Try the [kill switch](kill-switch.md).
- Send approvals to [Slack](gateway.md#approving-from-slack).
