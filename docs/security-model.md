---
title: Security model
description: What Leash protects against, what it trusts, and its known limits.
---

Leash puts guardrails around AI agents running in Kubernetes. This page says
what those guardrails defend against, what they rely on, and where they stop,
so you can decide what else you need. It's kept up to date as Leash changes:
every pull request that changes a trust boundary updates it.

To report a vulnerability, see [SECURITY.md](https://github.com/simplyzee/leash/blob/main/SECURITY.md).

## Who's trusted

| | Trusted? | Why |
|---|---|---|
| **The agent**, and everything it reads: prompts, web pages, tool results | **No** | It can be prompt-injected, or just wrong. Leash assumes the agent will try anything its process can do. |
| **MCP servers' output** | **No** | Results can carry secrets the agent shouldn't see, and text meant to steer it. |
| **Other workloads in the cluster** | **No** | They can reach the gateway's ports. |
| **Whoever writes AgentPolicies** | Yes | A policy decides an agent's egress, models, budgets and tools. Writing one is a platform-team job: grant `agentpolicies` create and update accordingly. |
| **Whoever writes AgentIdentities** | Within the Vault allowlist | They can grant their agents any Vault path the operator's [allowlist](vault.md#which-paths-identities-may-grant) allows in their namespace, and nothing else. |
| **Whoever can patch ToolApprovals**, and Slack approvers | Yes | They decide tool calls that need approval. |
| **The Leash operator and gateway** | Yes | See [If Leash itself is compromised](#if-leash-itself-is-compromised). |
| **The model providers** | Partly | Their responses are passed to the agent. Their token counts are believed, but can't go negative or overflow. |
| **Kubernetes, the CNI and Vault** | Yes | Leash builds on their enforcement. |

## What's protected, and how

### The agent's network access

**Threat:** the agent sends data or calls services it shouldn't.

**Controls:** each AgentPolicy becomes a deny-by-default egress policy for the
pods it selects ([Egress](egress.md)). On Cilium, domain rules go through
Cilium's DNS proxy, so agents can only look up names they're allowed to reach.
The kill switch denies all egress, DNS included.

**Limits:**
- **The `kubernetes` backend can't filter DNS by name.** It opens DNS only when
  in-cluster endpoints need resolving, and then any name resolves, so data can
  leave through DNS queries. Use Cilium where that matters.
- **Kubernetes NetworkPolicies add up.** Another policy that allows egress from
  the same pods widens what Leash allows. Leash can't see or stop that.
- **Pods with `hostNetwork: true` aren't covered** by pod network policies,
  and the gateway refuses them.
- **Where the CNI doesn't enforce NetworkPolicy, nothing is enforced.** Leash
  reports which backend it detected. See
  [Managed Kubernetes](managed-kubernetes.md) for the EKS caveat.

### Who's calling the gateway

**Threat:** a caller gets another agent's policy, or uses the gateway's keys
with no policy at all.

**Controls:** the gateway identifies callers by source IP. The IP must belong
to exactly one running pod, and that pod must be selected by exactly one
AgentPolicy. Otherwise the request is refused.

**Limits:**
- **This relies on the CNI stopping pods from sending with another pod's IP.**
  Most do; check yours.
- **A policy covers any pod its selector matches.** Anyone who can create pods
  with those labels in that namespace gets that policy, so namespace-level
  pod creation is part of the trust boundary.
- **Traffic between agents and the gateway is plain HTTP inside the cluster.**
  Use the CNI's encryption (Cilium WireGuard or IPsec, for example) if prompts
  must be encrypted in transit.

### Models and spend

**Threat:** an agent uses models or spends money it shouldn't, or uses the
shared provider key for something other than inference.

**Controls:** model allowlists, daily [token and cost budgets](models-and-budgets.md),
and [rate limits](rate-limits.md). Only inference endpoints are forwarded
([Provider endpoints](gateway.md#provider-endpoints)), and requests that name
no model are refused.

**Limits:**
- **Budgets are soft.** Calls in flight finish, and replicas can overshoot by
  about one flush interval's spend.
- **Cost uses the model named in the request**, priced from your config.

### MCP tools

**Threat:** an agent calls a tool, or passes arguments, that it shouldn't.

**Controls:**
- **Server and tool allowlists**, plus [tool rules](tool-rules.md) that check
  arguments with CEL.
- **[Approvals](mcp-and-approvals.md)** for calls that need a person.
- **Strict request parsing:** requests that repeat a key, or spell a JSON-RPC
  field in a non-standard case, are refused, so the gateway and the MCP server
  read every request the same way.
- **Streamable HTTP only:** just `POST`, `GET` and `DELETE`, and only `POST`
  carries a body.

**Limits:**
- **Leash checks calls, not what tools do.** Keep the MCP server's own
  permissions as narrow as the agent needs. Tool rules don't replace them.
- **Batched calls that need approval are refused**, not split up.

### Secrets in tool results

**Threat:** an MCP server returns a secret, and the agent leaks it.

**Controls:** [redaction](redaction.md) scans every message from an MCP server:
every JSON string and key as a client would decode it, and every JSON value,
not just the first. `Block` withholds the whole result.

**Limits:**
- **Detection is pattern-based.** Secrets in unknown formats, or encoded
  (base64, split across results), get through. Add your own patterns.
- **Binary content can't be scanned.** `Replace` passes it on, and `Block`
  withholds it.
- **Tool arguments and model traffic aren't scanned.**

### Approvals

**Threat:** someone approves a call they shouldn't, or forges an approval.

**Controls:**
- **Decisions live on the ToolApproval.** Changing one needs `patch` on
  `toolapprovals`, which the chart grants no users.
- **Slack clicks must be signed** with the app's signing secret, within five
  minutes of being sent. Set `gateway.slack.approvers` to limit who can decide.
- **An approval covers one call**, with the arguments the approver saw, and it
  expires.

**Limits:**
- **Without an approvers list, anyone in the Slack channel can decide.**
- **ToolApprovals and Slack messages include the call's arguments.** Anyone
  who can read ToolApprovals or the channel sees them.

### Vault

**Threat:** an agent, or whoever writes its AgentIdentity, reads secrets
beyond its own.

**Controls:**
- **Read-only Vault policies**, limited to the paths the operator's
  [allowlist](vault.md#which-paths-identities-may-grant) allows in that
  namespace. With no allowlist, nothing is granted. `sys/`, `auth/`,
  `identity/`, `.` and `..` are always refused.
- **Paths that fall outside the allowlist are taken back:** Leash deletes the
  Vault policy and role it made.
- **The kill switch disables the identity's Vault entity** and can revoke its
  leases.
- **With `authMethod: jwt`, a pod's Vault tokens are revoked when it exits,**
  so a token copied out of a finished pod stops working within the sweep
  interval rather than at its TTL.

**Limits:**
- **Leash's own Vault token can write policies, so Leash is a Vault
  administrator in practice.** Protect its namespace, ServiceAccount and token
  like one.
- **With Kubernetes auth, tokens outlive their pod** until the TTL runs out.
  With JWT auth, a copied pod JWT can still log in until it expires; Leash
  revokes those tokens at its next sweep, but they work in between.

## If Leash itself is compromised

- **The gateway** holds every provider key and MCP credential, and sees every
  prompt and tool result. Run it in its own namespace, keep its credentials
  Secret readable only by it, and watch its image's provenance (see
  [Verify](verify.md)).
  With Bedrock or Azure workload identity, it holds a cloud role instead of a
  key: scope that role to invoking the models agents may use, and nothing
  else.
- **The operator** can write NetworkPolicies cluster-wide, scale Deployments
  and StatefulSets, create ServiceAccounts, and write Vault policies.
- **The gateway's metrics port** has no authentication. It shows namespaces,
  policy, model and tool names, but no prompts or arguments.
- **The peer port**, where gateway replicas share rate-limit counts, accepts
  only the gateway's own ServiceAccount, checked with a TokenReview for a
  dedicated audience.

## The supply chain

- **Releases:** images are signed with cosign (keyless) and come with SLSA
  provenance and SBOMs ([Verify](verify.md)).
- **GitHub Actions:** every action is pinned to a commit SHA, and each job's
  token has only the permissions it needs.
- **Automated checks:** every pull request runs govulncheck, gosec, CodeQL,
  the race detector, Trivy and fuzz tests. OpenSSF Scorecard and Dependabot
  run alongside.

## Found and fixed

These came from the security review before v1.0
([#38](https://github.com/simplyzee/leash/issues/38)):

| Fixed in | Finding |
|---|---|
| v0.7.0 | Go 1.24 standard-library vulnerabilities (including crypto/x509), and known vulnerabilities in golang.org/x/net, x/text and go-jose. |
| v0.7.1 | **MCP tool rules and approvals could be bypassed** with case variants or repeats of JSON-RPC keys, which the gateway and MCP servers read differently. |
| v0.7.1 | **Redaction missed secrets** in JSON object keys, in values after the first, and in escaped top-level strings. |
| v0.7.1 | Negative or overflowing token counts from a provider could reduce budget usage, and NaN prices were accepted. |
| v0.7.2 | **Agents could use the shared provider key for any provider API**, such as files, batches and fine-tuning, outside the model allowlist and budgets. |
| v0.7.2 | **An AgentIdentity could grant any Vault path** the operator's token could, not just its own team's. |
