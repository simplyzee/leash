<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.svg">
    <img alt="Leash: guardrails for AI agents on Kubernetes" src="docs/assets/banner-light.svg" width="560">
  </picture>
</p>

<p align="center">
  <a href="https://github.com/simplyzee/leash/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/simplyzee/leash/actions/workflows/ci.yml/badge.svg"></a>
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-blue.svg"></a>
  <img alt="API: v1" src="https://img.shields.io/badge/API-v1-green.svg">
  <a href="https://m8ven.ai/mcp/simplyzee-leash-vjyy2s?s=readme">
  <img src="https://m8ven.ai/badge/mcp/simplyzee-leash-vjyy2s" alt="M8ven Score" />
  </a>
</p>

<p align="center"><b>kagent and agent-sandbox run your agents. Leash keeps them on a leash.</b></p>

<p align="center"><a href="https://leash.simplyzee.dev">Website</a> · <a href="https://leash.simplyzee.dev/docs/">Docs</a> · <a href="https://leash.simplyzee.dev/docs/quick-start/">Quick start</a> · <a href="https://github.com/simplyzee/leash/discussions">Discussions</a> · <a href="https://github.com/simplyzee/leash/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22">Good first issues</a></p>

<p align="center">
  <a href="https://leash.simplyzee.dev/#film"><img alt="The Leash kill switch: one kubectl command freezes an agent, and its gateway, Vault and MCP access stop at once." src="docs/assets/kill-switch.gif" width="640"></a>
  <br>
  <sub>One switch, everything stops. <a href="https://leash.simplyzee.dev/#film">Watch the 1:45 film</a>.</sub>
</p>

Leash is a Kubernetes operator that puts guardrails around AI agent workloads:

- **`AgentPolicy`:** which destinations an agent may reach, plus a kill switch.
  Leash turns it into network policy on whatever your cluster runs.
- **`AgentIdentity`:** a scoped ServiceAccount and short-lived Vault tokens for
  exactly the secrets the agent needs. The same kill switch disables them instantly.
- **The Leash gateway:** model allowlists, daily token and cost budgets, and MCP tool rules,
  including human approval for risky tools, for Anthropic, OpenAI, Gemini, Amazon Bedrock
  and Azure OpenAI. Agents never need to hold provider keys.

```yaml
apiVersion: leash.simplyzee.dev/v1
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
    - matchName: api.anthropic.com      # model provider
    endpoints:
    - namespace: mcp                    # in-cluster MCP servers
      selector:
        matchLabels:
          app: github-mcp
      ports: [8080]
  frozen: false                         # kill switch
```

Anything not on the list is denied. Flip `frozen: true` and every byte of egress
stops, DNS included. Add `onFreeze: {scaleToZero: true}` and the agents'
Deployments and StatefulSets are scaled to zero as well, then given their
replicas back on unfreeze.

Leash works with any agent runtime that runs as pods (kagent, agent-sandbox
`Sandbox`es, your own Deployments), because it selects agents by label.

## Try it in one command

Needs docker, [kind](https://kind.sigs.k8s.io), helm and kubectl. No API keys:
a mock model provider and MCP server stand in for the real ones.

```sh
make demo-up     # kind + Cilium + Vault (dev) + Leash + a demo agent (~5 min)
make demo        # the narrated walkthrough
make demo-down
```

The walkthrough shows the agent's internet egress blocked, the gateway
swapping in the real API key, a disallowed model refused, MCP tools hidden and
denied, a tool call held until it is approved, short-lived Vault credentials
scoped to the agent, the token budget answering 429, and the kill switch
cutting off the network and Vault at once.
Every step is an assertion: the same script runs in CI as the
[e2e test](.github/workflows/e2e.yml).

## Install

With Helm (see [chart docs](charts/leash/README.md) for Vault and gateway settings):

```sh
helm install leash oci://ghcr.io/simplyzee/charts/leash -n leash-system --create-namespace
```

Or plain manifests:

```sh
kubectl apply --server-side -f https://github.com/simplyzee/leash/releases/latest/download/install.yaml
```

Each `vX.Y.Z` release publishes multi-arch images to `ghcr.io/simplyzee/leash`,
the chart to `oci://ghcr.io/simplyzee/charts/leash`, and `install.yaml`.

## Models, budgets and MCP tools

```yaml
spec:
  models:
    allow: ["claude-sonnet-*", "claude-haiku-*"]
    dailyTokenBudget: 2000000           # shared by all selected agents; 429 when spent
    dailyCostBudget: "25.00"            # US dollars, from prices you set in the gateway config
  mcp:
    servers:
    - name: github
      denyTools: ["delete_*"]           # refused, and hidden from tools/list
      requireApproval: ["merge_pull_request"]
```

Agents point their SDKs at the gateway
(`ANTHROPIC_BASE_URL=http://leash-gateway.leash-system.svc:8080/anthropic`), and
Leash automatically allows egress to it. Each call is checked against the
caller's policy, and token usage shows up in `kubectl get agp`. A call to a
`requireApproval` tool waits for a human:

```sh
kubectl -n agents get tap                       # pending ToolApprovals (also posted to Slack, with Approve/Deny buttons)
kubectl -n agents patch tap merge-pull-request-x7k2p --type merge -p '{"spec":{"decision":"Approved"}}'
```

Details, including why the gateway is central rather than a sidecar, are in
[docs/gateway.md](docs/gateway.md).

## Audit trail

Every agent pod gets an `AgentRun` that sums up what it did through the gateway:

```console
$ kubectl -n agents get agentruns
NAME                            POLICY         POD                             PHASE       TOKENS   MODEL CALLS   TOOL CALLS   DENIED
claude-agent-7d9f8b6c4d-x2lqp   claude-agent   claude-agent-7d9f8b6c4d-x2lqp   Running     48210    37            12           2
```

Every decision (model call, token usage, tool call, refusal, approval, freeze) is
also written as one JSON line with `"type":"leash.audit"`, ready for Loki or any
log pipeline. The chart can ship a Grafana dashboard
(`--set audit.grafanaDashboard.enabled=true`). See [docs/audit.md](docs/audit.md).
With `gateway.tracing.endpoint` set, the gateway also sends OpenTelemetry spans
for each model call, tool call and approval, joining the agent's own trace when
it sends a `traceparent`. See [docs/tracing.md](docs/tracing.md).

## kubectl leash

```sh
kubectl leash status -n agents            # policies, today's tokens, running agents, pending approvals
kubectl leash approvals -n agents         # held tool calls
kubectl leash approve <name> -n agents    # or: deny <name> --reason "..."
kubectl leash freeze claude-agent -n agents
kubectl leash ui                          # the same, in a browser at http://127.0.0.1:8090
```

Binaries for Linux, macOS and Windows are on each release; see
[docs/kubectl-leash.md](docs/kubectl-leash.md).

## Vault credentials

```yaml
apiVersion: leash.simplyzee.dev/v1
kind: AgentIdentity
metadata:
  name: claude-agent
  namespace: agents
spec:
  serviceAccountName: claude-agent
  policyRef:
    name: claude-agent                  # freezing this policy also cuts Vault access
  vault:
    ttl: 15m
    secretPaths:
    - secret/data/agents/claude/github-token
```

Leash writes a read-only Vault policy and a Kubernetes auth role bound to the
ServiceAccount, and pre-creates the agent's Vault identity entity. When the linked
`AgentPolicy` is frozen, Leash disables that entity, so Vault rejects every token
the agent holds straight away. Setup, operator permissions and the trust model are
in [docs/vault.md](docs/vault.md).

## Network backends

Leash picks a backend at startup. `--network-backend=auto` (the default) uses
Cilium when the `CiliumNetworkPolicy` API exists and Cilium can enforce
domain-name rules, and falls back to standard Kubernetes `NetworkPolicy`
otherwise. It doesn't pick Cilium on GKE Dataplane V2, on AKS's managed Cilium
(set `cilium` yourself if you have ACNS), or when Cilium's L7 proxy is off. You
can also force `cilium` or `kubernetes`. See
[EKS, GKE and AKS](docs/managed-kubernetes.md).

| Capability                         | `cilium`                               | `kubernetes` (fallback)                         |
|------------------------------------|----------------------------------------|-------------------------------------------------|
| In-cluster endpoints               | ✅                                      | ✅                                               |
| CIDRs                              | ✅                                      | ✅                                               |
| FQDNs (`api.anthropic.com`)        | ✅ `toFQDNs`                            | ❌ blocked, reported as `Degraded`               |
| DNS filtered to allowed names only | ✅ DNS proxy refuses everything else    | ❌ DNS only opened when in-cluster endpoints need it |
| Kill switch                        | ✅ `egressDeny`, beats any other policy | ⚠️ removes all allow rules; other NetworkPolicies selecting the agents can still allow traffic |
| Requirements                       | Cilium ≥ 1.15                           | Any CNI that enforces NetworkPolicy (Calico, Antrea, AWS VPC CNI network policy agent, etc.) |

The fallback is always **fail closed**. If the backend can't express a rule, the
traffic that rule would allow stays blocked, and the policy reports
`Degraded=True` with the reason. On the fallback backend, use `egress.cidrs` to pin
external destinations.

```console
$ kubectl get agp -n agents
NAME           PHASE      BACKEND      FROZEN   DEGRADED   AGE
claude-agent   Enforced   kubernetes   false    True       2m
```

The backend is chosen once, at startup. If you install Cilium later, restart Leash.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) for how to propose a change.

Requirements: Go 1.26+, kubectl, a cluster (kind works; install Cilium for the full feature set, and Vault for `AgentIdentity`).

```sh
make bootstrap     # first run: go mod tidy, generate deepcopy, CRDs and RBAC. Commit the result.
make test
VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=root go test -tags integration ./internal/vault/...   # needs `vault server -dev -dev-root-token-id=root`
make install       # CRDs
make run           # run the controller locally against your kubeconfig
```

Deploy in-cluster:

```sh
make docker-build docker-push IMG=ghcr.io/simplyzee/leash:dev
make deploy IMG=ghcr.io/simplyzee/leash:dev
```

### Website and docs

The site at [leash.simplyzee.dev](https://leash.simplyzee.dev) lives in `site/`
(Astro and Starlight). Its docs are the Markdown files in `docs/`, so they read
the same on GitHub: link between them as relative `.md` files and the site
rewrites the links. Merging to `main` deploys it to GitHub Pages.

```sh
cd site && npm ci && npm run dev    # http://localhost:4321
```

### Releasing

Actions → **release** → **Run workflow**, version `v0.1.0`. The run tags the
latest `main`, then publishes the images, the GitHub release with
`install.yaml`, the `kubectl-leash` binaries and their Krew manifest, and the
Helm chart. Pushing a `v*` tag yourself does the same. Images and charts are
signed with cosign, and the release carries build provenance and an image SBOM
([Verify a release](docs/verify.md)).

Then, for Krew, open a PR to
[kubernetes-sigs/krew-index](https://github.com/kubernetes-sigs/krew-index)
replacing `plugins/leash.yaml` with the release's `kubectl-leash_<version>_krew.yaml`.

## Gotchas

- **Search-path expansion.** With the default `ndots:5`, a pod resolving
  `api.anthropic.com` first tries `api.anthropic.com.<ns>.svc.cluster.local`.
  Cilium's DNS proxy refuses those lookups. Set `dnsConfig.options: [{name: ndots, value: "1"}]`
  on agent pods (as the demo does), or use fully qualified names with a trailing dot.
- **Policies add up.** Network policies are additive, so another policy that selects
  the same agent pods can widen what Leash allows. Only the Cilium kill switch
  (`egressDeny`) overrides other policies. Leash flags this: the AgentPolicy's
  `EgressWidened` condition (and a warning event) names every NetworkPolicy or
  CiliumNetworkPolicy that also allows the agents egress.
- **Identities are checked against their pods.** An AgentIdentity reports
  `UnguardedPods` when pods run as its ServiceAccount without being selected by
  its AgentPolicy (they could read its Vault secrets with no guardrails), and
  `PodsWithoutIdentity` when agent pods run as some other ServiceAccount.
- **Empty selectors are rejected,** so a typo can't leash a whole namespace.
- **Scale to zero vs. other controllers.** GitOps tools (Argo CD, Flux) may sync a
  scaled-down agent back up; Leash scales it down again within 30s, and egress
  stays cut meanwhile. Exclude `spec.replicas` from sync if that churn matters.
  Pods without a Deployment or StatefulSet (Jobs, bare pods) keep running,
  isolated. Deleting a frozen policy leaves its workloads at zero; the
  `leash.simplyzee.dev/replicas-before-freeze` annotation says what they had.

## API

| Kind            | Status    | What it does |
|-----------------|-----------|--------------|
| `AgentPolicy`   | v1        | Egress allowlist and kill switch |
| `AgentIdentity` | v1        | ServiceAccount, scoped short-lived Vault tokens, and Vault kill switch |
| `ToolApproval`  | v1        | A held MCP tool call waiting for a human decision (created by the gateway) |
| `AgentRun`      | v1        | What one agent pod did: tokens, models, tool calls, refusals, approvals (written by the gateway) |

## Roadmap

- [x] **M1:** `AgentPolicy` egress allowlist and kill switch (Cilium, with NetworkPolicy fallback)
- [x] **M2:** `AgentIdentity`, scoped short-lived Vault tokens, Vault entity disabled when the agent is frozen
- [x] Flag agent pods not running as their identity's ServiceAccount, and pods using it without guardrails
- [x] Revoke an agent's Vault tokens when its pod exits (`spec.vault.authMethod: jwt`)
- [x] **M3:** Leash gateway: model allowlist, daily token budgets, provider key injection, MCP tool gating, human approval via `ToolApproval` and Slack
- [x] Gateway runs highly available: budgets and AgentRuns shared across replicas
- [x] Approve and deny from Slack with buttons
- [x] One-command kind demo that doubles as the e2e test; multi-arch release pipeline
- [x] **M4:** `AgentRun` per agent pod, JSON audit trail for Loki, Grafana dashboard
- [x] `kubectl leash` plugin: status, runs, approvals, approve/deny, freeze/unfreeze
- [x] Freeze can also scale agents to zero (`spec.onFreeze.scaleToZero`) and restore them
- [x] Freeze can revoke the agents' dynamic Vault credentials (`spec.vault.revokeOnFreeze`)
- [x] Warn when other network policies widen an agent's egress (`EgressWidened` condition)
- [x] Security review before v1.0: a published threat model, static analysis, fuzzing and image scanning in CI ([#38](https://github.com/simplyzee/leash/issues/38))

**v0.9: see it and use more models**

- [x] OpenTelemetry tracing for gateway model and tool calls ([#58](https://github.com/simplyzee/leash/issues/58))
- [x] Gateway providers: Google Gemini ([#59](https://github.com/simplyzee/leash/issues/59)), Amazon Bedrock ([#60](https://github.com/simplyzee/leash/issues/60)), Azure OpenAI deployments ([#61](https://github.com/simplyzee/leash/issues/61))
- [ ] `kubectl leash version` and `-o json|yaml` ([#22](https://github.com/simplyzee/leash/issues/22), [#23](https://github.com/simplyzee/leash/issues/23))
- [ ] Node-local DNS caches ([#25](https://github.com/simplyzee/leash/issues/25)) and tested on EKS, GKE and AKS ([#27](https://github.com/simplyzee/leash/issues/27))

**v1.0 (shipped) and next, v1.x: stable and fleet-wide**

- [x] Promote the CRDs to `v1` ([design](design/0001-v1-api.md)) ([#62](https://github.com/simplyzee/leash/issues/62))
- [ ] `ClusterAgentPolicy`: cluster-wide floors, defaults and kill switch ([#63](https://github.com/simplyzee/leash/issues/63))
- [x] A web UI for agents, runs and approvals: `kubectl leash ui`, or in the cluster behind your SSO ([#64](https://github.com/simplyzee/leash/issues/64))
- [ ] Multi-cluster fleet view and kill switch ([#65](https://github.com/simplyzee/leash/issues/65))

Issues marked [good first issue](https://github.com/simplyzee/leash/labels/good%20first%20issue) or [help wanted](https://github.com/simplyzee/leash/labels/help%20wanted) are open for anyone to pick up.

## Contributing

Bug reports, ideas and pull requests are all welcome: start with
[CONTRIBUTING.md](CONTRIBUTING.md), a [good first issue](https://github.com/simplyzee/leash/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22),
or a question in [Discussions](https://github.com/simplyzee/leash/discussions).

If Leash is useful to you, a ⭐ helps other platform teams find it.
