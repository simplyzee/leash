---
title: Helm values
description: Every value in the Leash chart, with its default.
---

The chart installs the CRDs, the operator and the gateway, and optionally the web UI. Every value has a
default; most installs only set the credentials and maybe `vault`.

```sh
helm install leash leash/leash -n leash-system --create-namespace \
  --set gateway.credentials.existingSecret=leash-gateway-credentials
```

## Image

| Value | Default | |
|---|---|---|
| `image.repository` | `ghcr.io/simplyzee/leash` | One image for both components |
| `image.tag` | the chart's `appVersion` | |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | |
| `commonLabels` | `{}` | Added to every resource |

## Operator

| Value | Default | |
|---|---|---|
| `controller.replicas` | `1` | |
| `controller.leaderElect` | `true` | Needed when replicas > 1 |
| `controller.networkBackend` | `auto` | `auto`, `cilium` or `kubernetes` |
| `controller.clusterDomain` | `cluster.local` | |
| `controller.logLevel` | `info` | |
| `controller.extraArgs`, `extraEnv` | `[]` | |
| `controller.resources` | 10m CPU, 64Mi request, 128Mi limit | |
| `controller.podAnnotations`, `podLabels`, `nodeSelector`, `tolerations`, `affinity` | empty | |
| `controller.serviceAccount.annotations` | `{}` | |

## Vault

| Value | Default | |
|---|---|---|
| `admissionPolicy.enabled` | `true` | A ValidatingAdmissionPolicy that checks who decides a ToolApproval (Kubernetes 1.30+). See [Who decided](approvals-and-runs.md#who-decided) |
| `vault.enabled` | `false` | Turns on AgentIdentity |
| `vault.address` | `""` | For example `https://vault.vault.svc:8200` |
| `vault.authMount` | `kubernetes` | The mount the operator logs in with |
| `vault.role` | `leash` | The role the operator logs in as |
| `vault.allowedPaths` | `[]` | Vault paths AgentIdentities may grant, with `{namespace}`. **Required for Vault:** with none, AgentIdentities get no Vault access. See [Vault](vault.md#which-paths-identities-may-grant) |
| `vault.tokenSweepInterval` | `30s` | How often the Vault tokens of exited agent pods are revoked. See [Vault](vault.md#tokens-that-end-with-their-pod). `"0"` disables |
| `vault.extraEnv`, `extraVolumes`, `extraVolumeMounts` | `[]` | For `VAULT_CACERT`, `VAULT_NAMESPACE` and a CA bundle |

## Gateway

| Value | Default | |
|---|---|---|
| `gateway.enabled` | `true` | |
| `gateway.replicas` | `2` | Replicas share budgets and AgentRuns |
| `gateway.podDisruptionBudget.maxUnavailable` | `1` | Created when replicas > 1 |
| `gateway.topologySpreadConstraints` | `[]` | A soft spread across nodes when empty |
| `gateway.port` | `8080` | The agents' port |
| `gateway.metricsPort` | `9090` | |
| `gateway.peerPort` | `8083` | Replicas share [rate limit](rate-limits.md) counts on this port |
| `gateway.usageFlushInterval` | `15s` | How often tokens are written to policy status |
| `gateway.approvalPollInterval` | `2s` | How often a held call checks its ToolApproval |
| `gateway.logLevel` | `info` | |
| `gateway.config.providers` | Anthropic and OpenAI, no prices | See [Configuring providers](gateway.md#configuring-providers-and-mcp-servers); `prices` per provider for [cost budgets](models-and-budgets.md#prices) |
| `gateway.config.mcpServers` | `{}` | |
| `gateway.credentials.existingSecret` | `""` | Recommended: a Secret with provider keys and Slack settings |
| `gateway.credentials.values` | `{}` | Or let the chart make the Secret |
| `gateway.service.type` | `ClusterIP` | |
| `gateway.tracing.endpoint` | `""` | OTLP/HTTP endpoint for [traces](tracing.md). Empty: tracing off |
| `gateway.tracing.sampler`, `samplerArg` | `""` | `OTEL_TRACES_SAMPLER` and its argument. Empty: trace every request |
| `gateway.extraArgs`, `extraEnv` | `[]` | |
| `gateway.resources` | 50m CPU, 128Mi request, 512Mi limit | |

### Slack

| Value | Default | |
|---|---|---|
| `gateway.slack.interactive` | `false` | Serve Approve and Deny buttons |
| `gateway.slack.port` | `8082` | Kept apart from the agents' port |
| `gateway.slack.approvers` | `[]` | Slack user IDs allowed to decide. Empty: anyone in the channel |
| `gateway.slack.ingress.enabled` | `false` | Routes only `/slack/interactions` |
| `gateway.slack.ingress.className`, `host`, `annotations`, `tls` | empty | |

## Web UI

See [Web UI](web-ui.md).

| Value | Default | |
|---|---|---|
| `webUI.enabled` | `false` | The web UI, behind an auth proxy in the same pod |
| `webUI.writeActions` | `false` | Allow approve, deny, freeze and unfreeze. Off: read-only, whatever people's RBAC allows |
| `webUI.replicas` | `1` | |
| `webUI.traceURL` | `""` | Link runs to their traces; `{traceID}` is replaced |
| `webUI.userHeader`, `groupsHeader` | `X-Forwarded-User`, `X-Forwarded-Groups` | Where the auth proxy puts who signed in |
| `webUI.userPrefix`, `groupsPrefix` | `""` | To match the API server's `--oidc-username-prefix` and `--oidc-groups-prefix` |
| `webUI.service.type`, `port` | `ClusterIP`, `80` | |
| `webUI.authProxy.enabled` | `true` | Run oauth2-proxy beside the UI. Off: bring your own in `extraContainers` |
| `webUI.authProxy.image` | `quay.io/oauth2-proxy/oauth2-proxy:v7.15.6` | |
| `webUI.authProxy.args`, `env`, `envFrom` | empty | Provider, client and cookie secret for oauth2-proxy |
| `webUI.authProxy.resources` | 10m CPU, 32Mi request, 128Mi limit | |
| `webUI.proxyPort` | `4180` | The proxy's port, which the Service targets |
| `webUI.extraContainers` | `[]` | |
| `webUI.ingress.enabled` | `false` | |
| `webUI.ingress.className`, `host`, `annotations`, `tls` | empty | |
| `webUI.resources` | 10m CPU, 32Mi request, 128Mi limit | |
| `webUI.podAnnotations`, `podLabels`, `nodeSelector`, `tolerations`, `affinity` | empty | |
| `webUI.serviceAccount.annotations` | `{}` | |

## Audit

| Value | Default | |
|---|---|---|
| `audit.log` | `true` | JSON audit lines on stdout |
| `audit.runRetention` | `168h` | How long a Completed AgentRun is kept |
| `audit.grafanaDashboard.enabled` | `false` | Ship the dashboard as a ConfigMap |
| `audit.grafanaDashboard.namespace` | release namespace | |
| `audit.grafanaDashboard.labels` | `grafana_dashboard: "1"` | What the Grafana sidecar looks for |
| `audit.grafanaDashboard.annotations` | `{}` | For example `grafana_folder: Leash` |

## Security

Every component runs as non-root with a read-only root filesystem, no privilege
escalation, all capabilities dropped and the `RuntimeDefault` seccomp profile
(`podSecurityContext` and `securityContext`).
