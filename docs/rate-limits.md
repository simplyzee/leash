---
title: Rate limits
description: Cap how fast agents call models and tools, per minute, shared across pods and gateway replicas.
---

The daily token budget limits how much an agent spends in a day. Rate limits
cap how fast it spends, so a loop that retries a failing tool, or an agent that
fans out, slows down instead of using a day's budget in minutes.

```yaml
spec:
  rateLimits:
    modelRequestsPerMinute: 60
    modelTokensPerMinute: 200000
    toolCallsPerMinute: 120
```

Set any of them; unset ones have no limit. Each is shared by every pod the
policy selects, over a sliding one-minute window.

## What agents see

- **Model calls** over a limit get `429` with a `Retry-After` header. The
  Anthropic and OpenAI SDKs wait and retry on that by default, so agents slow
  down rather than fail.
- **Tool calls** over the limit get a JSON-RPC error:
  `Leash: rate limit of 120 tool calls a minute reached; retry in 12s`.

Calls over a limit are refused straight away, never queued.

## How each limit counts

| Limit | Counts | Checked |
|---|---|---|
| `modelRequestsPerMinute` | every model API request that's let through | before the call |
| `modelTokensPerMinute` | input plus output tokens, once a call finishes | before the call: refused once the last minute's tokens reach the limit |
| `toolCallsPerMinute` | every MCP `tools/call` that's let through (allowed or held for approval) | before the call |

Token limits are soft, like the [daily budget](models-and-budgets.md): a call's
tokens are known only when it finishes, so a call in flight can take the total
past the limit. Calls refused for another reason (a denied model or tool, or a
spent budget) don't count.

## With several gateway replicas

Each replica counts its own calls, and every second sends its counts to the
others on the peer port (`gateway.peerPort`, 8083). So a limit holds across
replicas, to within about a second of traffic, whichever replica each agent pod
talks to.

Replicas prove who they are with a service account token for the
`leash-gateway-peers` audience, which the receiver checks with a TokenReview.

If a replica can't reach another (for example a NetworkPolicy in
`leash-system` blocks the peer port), it assumes the other is using an equal
share. With two replicas and no sharing, each allows half of every limit. To
turn sharing off, set `--peer-listen-address=""` in `gateway.extraArgs`.

## Seeing it

- `kubectl leash status` notes `rate limited 40s ago (toolCallsPerMinute)` for
  ten minutes after a refusal.
- The policy's `status.rateLimited` holds the last limit reached and when,
  written at most about once a minute.
- `leash_gateway_requests_total{outcome="rate_limited"}` counts every refusal.
- The audit log writes one `rate_limited` line per policy and limit per minute,
  with `suppressed` counting the refusals left out, so a loop can't flood the
  log. [AgentRuns](approvals-and-runs.md) count every refusal.
