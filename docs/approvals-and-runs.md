---
title: ToolApproval and AgentRun
description: The two resources the gateway writes, a held tool call and the record of what an agent pod did.
---

## ToolApproval

When an agent calls a tool listed in `requireApproval`, the gateway holds the
call and creates a `ToolApproval` (short name `tap`) in the agent's namespace,
with the pod, server, tool, arguments and expiry.

```console
$ kubectl get tap -n agents
NAME                       DECISION   SERVER   TOOL                 POD              EXPIRES   AGE
merge-pull-request-x7k2p              github   merge_pull_request   claude-agent-0   4m        12s
```

Decide it with `kubectl leash`, with Slack's buttons, or by setting
`spec.decision` yourself:

```sh
kubectl leash approve merge-pull-request-x7k2p -n agents
kubectl leash deny merge-pull-request-x7k2p -n agents --reason "not on a Friday"
```

A decision is final, and nobody can edit the request. If nobody decides before
the policy's `approvalTimeout` (default 5m), the call is refused.

### Who decided

A decision records who made it, in `spec.decidedBy` and `spec.decidedAt`:
`kubectl leash` fills in your Kubernetes user name (as the API server knows
you), and a decision in Slack is recorded as `slack:<user ID>`. If you set
`spec.decision` yourself, set those two as well.

Leash's admission policy makes that record trustworthy. It's on by default:
the chart's `admissionPolicy.enabled`, and part of the release's
`install.yaml`. It refuses a decision when:

- `decidedBy` isn't the user making the request,
- `decidedBy` is a Slack user and the request isn't from the Leash gateway, or
- the request comes from the agent's own ServiceAccount (`spec.serviceAccount`),
  so an agent can't approve its own tool call, whatever its RBAC allows, or
- the request comes from the Leash operator, which may update ToolApprovals to
  migrate their storage.

Tooling of your own that sets `spec.decision` must also set `spec.decidedBy` to
the user it runs as (`kubectl auth whoami`).

## AgentRun

One `AgentRun` (short name `arun`) per agent pod, named after it:

```console
$ kubectl -n agents get arun
NAME             POLICY         POD              PHASE     TOKENS   MODEL CALLS   TOOL CALLS   DENIED   LAST ACTIVITY
claude-agent-0   claude-agent   claude-agent-0   Running   48210    37            12           2        40s
```

It holds tokens, model and tool calls, refusals, approvals and secrets redacted, the models and
tools used, and the last refusal with its reason. It also names the pod's
ServiceAccount and, with [tracing](tracing.md) on, the trace of its latest
request (`lastTraceID`). It is `Running` while the pod
exists, then `Completed`, and is deleted after 7 days (`audit.runRetention`).
More in [Audit trail and dashboards](audit.md).
