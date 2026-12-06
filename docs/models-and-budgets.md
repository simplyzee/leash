---
title: Models and budgets
description: Allow only the models you name and put a daily ceiling on tokens and spend.
---

The gateway holds the provider keys, allows only the models a policy names and
stops calls once the day's token or cost budget is spent.

```yaml
spec:
  models:
    allow: ["claude-sonnet-*", "gpt-4.1-mini"]
    dailyTokenBudget: 2000000
    dailyCostBudget: "25.00"   # US dollars
```

Set either budget, both, or neither. Once either is spent, model calls get `429`
until midnight UTC, so agents are paused, not killed.

## How budgets count

Tokens are input plus output, per policy, per UTC day, metered from each
response, including streamed ones. Cost is the same tokens priced with the
gateway's [prices](#prices). `status.usage` and `kubectl leash status` show
today's count:

```console
$ kubectl leash status -n agents
NAME           PHASE      BACKEND   TOKENS TODAY                           AGENTS   APPROVALS   NOTES
claude-agent   Enforced   cilium    1.6M / 2M (82%), $18.42 / $25.00 (73%) 3        -
```

:::caution[Budgets are soft]
A call in flight when the budget runs out still finishes. With several gateway
replicas, a budget can be overshot by roughly what the other replicas spend in
one flush interval (`gateway.usageFlushInterval`, 15s by default).
:::

## Prices

Leash ships no prices: they change, and what you pay depends on your contract.
Set them per provider in the gateway config (`gateway.config` in the chart), in
US dollars per million tokens:

```yaml
providers:
  anthropic:
    url: https://api.anthropic.com
    auth: {header: x-api-key, valueFromEnv: ANTHROPIC_API_KEY}
    prices:
      "claude-sonnet-*": {input: 3, output: 15, cacheRead: 0.3, cacheWrite: 3.75}
      "claude-haiku-*":  {input: 1, output: 5}
  openai:
    url: https://api.openai.com
    auth: {header: Authorization, prefix: "Bearer ", valueFromEnv: OPENAI_API_KEY}
    prices:
      "gpt-4.1-mini": {input: 0.4, output: 1.6, cacheRead: 0.1}
```

- Keys are model names or globs. An exact name wins, then the longest glob that
  matches.
- `cacheRead` and `cacheWrite` price prompt-cache tokens (Anthropic cache reads
  and writes, OpenAI cached input). They default to `input`.
- A model is priced by the name the allowlist checks: the request's model for
  Anthropic and OpenAI, the model in the path for Gemini, the model ID for
  Bedrock (`"*anthropic.claude-sonnet-*"` covers regional inference profiles
  too), and the deployment's model for Azure OpenAI.

:::caution[Unpriced models are refused under a cost budget]
While a policy has `dailyCostBudget`, a call to a model with no price is
refused with `403`, because it can't be counted. Without a cost budget,
unpriced models work as before; they're just not costed.
:::

The prices also give every policy, with or without a cost budget, spend in
`status.usage.cost`, per run in AgentRun `status.cost`, in the audit log
(`cost_micros`), and in the `leash_gateway_cost_usd_total` metric.

## How fast

Budgets limit how much an agent spends in a day, not how fast. To stop a loop
using the day's budget in minutes, add [rate limits](rate-limits.md).

## Providers

Provider URLs and how their keys are sent are in the gateway's registry
(`gateway.config` in the chart). The keys themselves come from the gateway's
credentials Secret; Bedrock and Azure OpenAI can use the gateway's cloud
identity instead. Details in [The gateway](gateway.md#configuring-providers-and-mcp-servers)
and [Provider kinds](gateway.md#provider-kinds).
