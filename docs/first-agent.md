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
| MCP server `github` | `http://leash-gateway.leash-system.svc:8080/mcp/github` (Streamable HTTP) |


## 3. Use the SDKs

The SDKs use the gateway's base URL and a placeholder API key. The
gateway replaces the placeholder with the real provider key.

### Anthropic Python

```python
import os
from anthropic import Anthropic

client = Anthropic(
    base_url=os.environ["ANTHROPIC_BASE_URL"],
    api_key="placeholder",
)
response = client.messages.create(
    model="claude-sonnet-4-5",
    max_tokens=20,
    messages=[{"role": "user", "content": "Say hello"}],
)
print(response.content)
```

### Anthropic TypeScript

```typescript
import Anthropic from "@anthropic-ai/sdk";

const client = new Anthropic({
  baseURL: process.env.ANTHROPIC_BASE_URL,
  apiKey: "placeholder",
});
const response = await client.messages.create({
  model: "claude-sonnet-4-5",
  max_tokens: 20,
  messages: [{ role: "user", content: "Say hello" }],
});
console.log(response.content);
```

### OpenAI Python

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url=os.environ["OPENAI_BASE_URL"],
    api_key="placeholder",
)
response = client.chat.completions.create(
    model="claude-sonnet-4-5",
    messages=[{"role": "user", "content": "Say hello"}],
)
print(response.choices[0].message.content)
```

### OpenAI TypeScript

```typescript
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: process.env.OPENAI_BASE_URL,
  apiKey: "placeholder",
});
const response = await client.chat.completions.create({
  model: "claude-sonnet-4-5",
  messages: [{ role: "user", content: "Say hello" }],
});
console.log(response.choices[0].message.content);
```

### Environment variables

Tools that read these variables can use the gateway without
setting the base URL in code:

```sh
export ANTHROPIC_BASE_URL=http://leash-gateway.leash-system.svc:8080/anthropic
export OPENAI_BASE_URL=http://leash-gateway.leash-system.svc:8080/openai/v1
```


## 4. Write the policy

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

## 5. Check it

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
