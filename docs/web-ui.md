---
title: Web UI
description: The Leash console in a browser. See agents, runs and budgets, approve held tool calls and flip the kill switch, as yourself, with your Kubernetes RBAC.
---

The web UI shows what `kubectl leash` shows, in a browser:

- **Overview:** today's tokens and cost, agents running, and what needs
  attention (held tool calls, unguarded pods, widened egress, frozen policies).
- **Approvals:** the queue of held tool calls, with their arguments. Approve or
  deny with a reason.
- **Runs:** what each agent pod did: models, tools, refused calls and a link to
  its trace.
- **Policies:** each AgentPolicy's egress, budgets, tool rules and Vault
  identity, and its kill switch.

It's for the people who approve agents' actions and watch their spending, and
don't want a terminal open for it.

## How it decides who can do what

The UI has no permissions of its own. Every call it makes to the API server is
made **as you**:

- With `kubectl leash ui`, it uses your kubeconfig, like `kubectl` does.
- In the cluster, it **impersonates** the person the auth proxy signed in, with
  their groups.

So Kubernetes RBAC decides what you see and what you can do, exactly as it
would for `kubectl`. If you can't patch ToolApprovals in a namespace, you
can't approve there in the UI either. Decisions record you as `decidedBy`, and
Leash's [admission policy](approvals-and-runs.md#who-decided) checks that it
really is you.

## Run it on your machine

The quickest way, with nothing to install in the cluster:

```sh
kubectl leash ui
# The Leash console is at http://127.0.0.1:8090/ (Ctrl-C to stop)
```

It listens on `127.0.0.1` only. `--port` picks another port, `--read-only`
turns off approve, deny and freeze, and the usual `--context` and
`--kubeconfig` flags choose the cluster.

## Run it in the cluster

To give approvers a URL, turn it on in the chart. The UI runs next to an
authenticating proxy, [oauth2-proxy](https://oauth2-proxy.github.io/oauth2-proxy/)
by default, in the same pod:

```
browser ──▶ Ingress ──▶ oauth2-proxy :4180 ──▶ Leash UI 127.0.0.1:8081 ──▶ API server
                         signs you in          impersonates you
```

The UI listens on localhost, so only the proxy can reach it. That matters: the
UI trusts the proxy's `X-Forwarded-User` and `X-Forwarded-Groups` headers, and
oauth2-proxy replaces any copies a client sends.

```yaml
# values.yaml
webUI:
  enabled: true
  writeActions: true          # off by default: the UI is read-only
  ingress:
    enabled: true
    className: nginx
    host: console.leash.example.com
    tls:
      - hosts: [console.leash.example.com]
        secretName: leash-console-tls
  authProxy:
    args:
      - --provider=oidc
      - --oidc-issuer-url=https://login.example.com
      - --email-domain=example.com
      - --oidc-groups-claim=groups
      - --redirect-url=https://console.leash.example.com/oauth2/callback
    envFrom:
      - secretRef:
          name: leash-console-oauth   # OAUTH2_PROXY_CLIENT_ID, _CLIENT_SECRET, _COOKIE_SECRET
```

Then give people RBAC for what they should do. For example, approvers in the
`agents` namespace:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: leash-approver
  namespace: agents
rules:
  - apiGroups: ["leash.simplyzee.dev"]
    resources: ["agentpolicies", "agentidentities", "agentruns", "toolapprovals"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["leash.simplyzee.dev"]
    resources: ["toolapprovals"]
    verbs: ["patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: leash-approvers
  namespace: agents
subjects:
  - kind: Group
    name: agent-approvers        # as your identity provider names it
    apiGroup: rbac.authorization.k8s.io
roleRef:
  kind: Role
  name: leash-approver
  apiGroup: rbac.authorization.k8s.io
```

To freeze and unfreeze, add `patch` on `agentpolicies`. To pick from a list of
namespaces, people need `list` on `namespaces`. Without it, the UI asks them
to type one.

### Matching your API server's user names

The UI impersonates whatever name the proxy passes. For RBAC bindings to
match, it has to be the same name the API server would give that person:

- If your bindings use email addresses, run oauth2-proxy so `X-Forwarded-User`
  carries the email (for most providers it does), or set
  `webUI.userHeader: X-Forwarded-Email`.
- If the API server adds a prefix to OIDC names (`--oidc-username-prefix`,
  `--oidc-groups-prefix`), set the same in `webUI.userPrefix` and
  `webUI.groupsPrefix`.

The UI refuses users whose name starts with `system:` and drops `system:`
groups, so nobody can sign in as a ServiceAccount, a node or
`system:masters` through the proxy.

### Bring your own proxy

Set `webUI.authProxy.enabled: false` and add your proxy to
`webUI.extraContainers`. It must listen on `webUI.proxyPort` (4180), forward to
`http://127.0.0.1:8081`, set the user and groups headers, and remove any copies
of them from incoming requests.

## Read-only by default

With `webUI.writeActions: false` (the default), the UI shows everything the
person may read and offers no buttons that change anything, whatever their
RBAC allows. Approvals still work in Slack and with `kubectl leash`. Turn
write actions on once you're happy with who can reach the UI.

## What gets recorded

Every action taken in the UI writes an [audit line](audit.md) with
`"source":"webui"` and the person's name in `actor`:

```json
{"ts":"2026-12-12T14:02:11Z","type":"leash.audit","source":"webui","action":"approval.decide","decision":"approved","namespace":"agents","policy":"claude-agent","pod":"claude-agent-7d9f8b6c4d-x2lqp","actor":"zee@example.com","server":"github","tool":"merge_pull_request","reason":"approved by zee@example.com in the Leash web UI"}
{"ts":"2026-12-12T14:05:40Z","type":"leash.audit","source":"webui","action":"policy.freeze","namespace":"agents","policy":"release-helper","actor":"zee@example.com"}
```

The operator writes its own `policy.freeze` line when it has cut the agents'
egress. The API server's audit log shows the impersonated user too.

## Links to traces

Set `webUI.traceURL` (or `kubectl leash ui --trace-url`) to link each run to its
latest trace in your tracing backend. `{traceID}` is replaced:

```yaml
webUI:
  traceURL: https://tempo.example.com/trace/{traceID}
```

## Security notes

- The UI's ServiceAccount can impersonate users and groups, and nothing else.
  Impersonation is a powerful right, which is why the UI only listens on
  localhost behind the proxy, and why the
  [admission policy](approvals-and-runs.md#who-decided) refuses a decision
  made by the UI's own ServiceAccount.
- The page loads nothing from other sites (no CDN, no fonts from the web), and
  a strict Content Security Policy stops anything else running.
- Writes need a custom header and a JSON body, and requests from other sites
  are refused, so another page can't approve or freeze through your session.
- A decision is patched with the ToolApproval's `resourceVersion`. If two
  people decide at once, the second gets "someone else changed this approval
  first" instead of overwriting the first decision.
