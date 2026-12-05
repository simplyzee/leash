---
title: Tracing
description: OpenTelemetry traces of the gateway's model calls, tool calls and approvals, and how to join them to an agent's own traces.
---

The gateway can send an OpenTelemetry trace span for every request an agent
makes through it. Each span shows who called, what Leash decided and why, and
tokens and cost. If the agent sends a W3C `traceparent` header, the gateway's
spans join the agent's own trace, so one trace shows a task from the agent's
first step to each model and tool call it made.

Tracing is off until you give the gateway an OTLP endpoint.

## Turning it on

With the chart:

```yaml
gateway:
  tracing:
    endpoint: http://otel-collector.observability:4318
    sampler: parentbased_traceidratio
    samplerArg: "0.25"
```

The gateway sends OTLP over HTTP (`http/protobuf`, usually port 4318), which
OpenTelemetry collectors, Grafana Alloy, Tempo and Jaeger all accept. It
doesn't support OTLP over gRPC.

Without the chart, set the standard environment variables on the gateway:
`OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`),
`OTEL_TRACES_SAMPLER`, `OTEL_SERVICE_NAME`
(default `leash-gateway`) and `OTEL_RESOURCE_ATTRIBUTES`. Put headers your
collector needs, such as an API key, in `OTEL_EXPORTER_OTLP_HEADERS` from a
Secret, with the chart's `gateway.extraEnv`. `OTEL_SDK_DISABLED=true` turns
tracing off again.

The gateway needs egress to the collector.

## What's in a trace

| Span | Kind | What it covers |
|------|------|----------------|
| `model <provider>` | server | An agent's model API request, from arrival to the last byte of the response, streams included. |
| `mcp <server>` | server | An agent's MCP request, including any wait for approval. |
| `approval` | internal | The wait for a human to approve or deny a tool call. |
| `POST`, `GET`, … | client | The gateway's request to the provider or MCP server, until its response has been read. |

The request span's attributes:

| Attribute | |
|-----------|-|
| `k8s.namespace.name`, `k8s.pod.name`, `k8s.pod.uid` | The calling agent pod |
| `leash.policy` | The AgentPolicy that applied |
| `leash.decision` | `allowed`, `denied`, `budget_exhausted`, `rate_limited`, `approved`, `approval_denied`, … (as in the [audit log](audit.md#audit-log)) |
| `gen_ai.provider.name`, `gen_ai.request.model` | Model calls |
| `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, `leash.cost_usd` | Model calls, once the response has been read |
| `leash.mcp.server` | MCP requests |
| `http.response.status_code` | What the agent got back |

Each audit decision is also a span event, named after its `action`
(`model.call`, `mcp.call`, `mcp.redact`, …) with the decision, the tool, the
tool rule, the rate limit and the reason. Approval spans carry the tool,
the rule and `leash.approved`.

**Spans never contain prompts, completions, tool arguments or tool results.**
They hold only the metadata above, just as the audit log does.

## Joining an agent's trace

Most agent frameworks that use OpenTelemetry send `traceparent` on outgoing
HTTP requests already; if yours doesn't, add the header from your current
span. The gateway continues that trace, and gives the provider or MCP server
its own client span as the parent, in place of the agent's.

Anyone who can reach the gateway can choose which trace its spans join, so
treat an agent's trace IDs as labels, not as proof of who made a call. The
`k8s.pod.*` attributes come from the gateway, which identifies the agent by
its pod IP.

With tracing off, the gateway passes an agent's `traceparent` on unchanged.

## From logs to traces

With tracing on, audit lines for a request carry its `trace_id`, so you can go
from a line in Loki to the trace in Tempo. In Grafana, add a derived field to
the Loki data source:

```yaml
derivedFields:
  - name: TraceID
    matcherRegex: '"trace_id":"(\w+)"'
    url: '$${__value.raw}'
    datasourceUid: tempo
```

## Sampling

The default sampler, `parentbased_always_on`, traces every request, and
follows the agent's decision when it sends a `traceparent`. On a busy gateway,
use `parentbased_traceidratio` with a ratio. Audit lines and metrics are not
sampled.
