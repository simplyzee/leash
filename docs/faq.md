---
title: FAQ
description: Short answers to common questions about Leash.
---

### Do I need Cilium?

No. Without it, Leash uses standard NetworkPolicy, which can't match domain
names: `fqdns` rules fail closed and the policy reports `Degraded`. Endpoint and
CIDR rules work either way.

### Do I need Vault?

No. AgentIdentity is optional. Without it, the egress rules, the gateway and the
kill switch all still work.

### Do agents need code changes?

Only their base URL. Point the provider SDK at
`http://leash-gateway.leash-system.svc:8080/<provider>` and drop the API key:
the gateway adds it, or for Bedrock signs the request with its own AWS role.
See [Your first agent](first-agent.md).

### Which providers work?

Anthropic, OpenAI and any API compatible with either (the model is named in
the request's `model` field), plus Google Gemini, Amazon Bedrock and Azure
OpenAI, which the gateway handles with a provider
[`kind`](gateway.md#provider-kinds). Add them to the gateway's `providers`.

### Does the gateway see my prompts?

It reads the request to find the model and the response to count tokens. It
doesn't store or log prompts or responses: audit lines hold the model, tool,
decision and token counts. The one exception is a tool call held for approval,
whose arguments are kept in its ToolApproval so the person deciding can see them.

### Is the gateway a single point of failure?

It runs two replicas by default, with a PodDisruptionBudget and a spread across
nodes. If every replica is down, agents can't reach a model, which fails closed.

### Why a central gateway and not a sidecar?

A sidecar runs inside the agent's pod, where a compromised agent can reach it.
The full reasoning is in [The gateway](gateway.md#why-a-central-gateway-not-a-sidecar).

### How exact are budgets?

Close, not exact. A call in flight when the budget runs out still finishes, and
replicas share counts every 15 seconds. See
[Models and budgets](models-and-budgets.md).

### Is it ready for production?

The API is `v1`: from v1.0 it only changes in ways that don't break what you
have. See [Versions and upgrades](upgrading.md) for what that promises. Read
the release notes before upgrading.

### How do I contribute?

Read [CONTRIBUTING.md](../CONTRIBUTING.md). Issues labelled
[`good first issue`](https://github.com/simplyzee/leash/labels/good%20first%20issue)
are a good place to start.
