# 0002: The web UI

- **Status:** Implemented ([#64](https://github.com/simplyzee/leash/issues/64))
- **Covers:** `internal/webui`, `cmd/webui`, `kubectl leash ui`, the chart's `webUI` values

## Summary

A browser console for the people who approve agents' actions and watch their
spending: an overview, the approvals queue, runs and policies with their kill
switch. It shows what `kubectl leash` shows and does what it does, nothing
more.

The UI has **no permissions of its own**. Every API call is made as the person
using it: with their kubeconfig (`kubectl leash ui`), or by impersonating the
user an authenticating proxy signed in (in the cluster). Kubernetes RBAC and
Leash's admission policy then apply to the UI exactly as they do to `kubectl`.

## Goals

- **Never more rights than the user.** No "UI admin" ServiceAccount that reads
  everything and filters in code.
- **Decisions stay attributable.** `decidedBy` is the real person, and the
  admission policy checks it, as it does for `kubectl leash approve`.
- **Safe by default.** Off in the chart; read-only until `webUI.writeActions`
  is set; every action written to the audit log.
- **Small and boring.** One Go binary in the existing image, a static page
  embedded in it. No Node build, no database, no CDN.

## Non-goals

- **Editing policies.** YAML in git stays the source of truth. The UI only
  approves, denies, freezes and unfreezes.
- **Its own sign-in.** Identity comes from the cluster's own SSO, through a
  proxy we don't maintain.
- **Multi-cluster.** That's [#65](https://github.com/simplyzee/leash/issues/65).

## Design

### Two ways to run it

| | `kubectl leash ui` | In the cluster |
|---|---|---|
| Who | One person | Anyone who can sign in |
| Identity | Their kubeconfig | Impersonation of the proxy's user and groups |
| Listens on | `127.0.0.1` | `127.0.0.1`, behind oauth2-proxy in the same pod |
| Writes | On (`--read-only` turns them off) | Off unless `webUI.writeActions=true` |

Local mode costs nothing to install and covers the single-operator case.
In-cluster mode is for approvers without a terminal.

### Trusting the proxy

The UI believes the proxy's `X-Forwarded-User` and `X-Forwarded-Groups`
headers, so nothing else may reach it:

- It binds `127.0.0.1` and refuses a non-loopback address in proxy mode unless
  `--insecure-listen-any-address` is passed. The chart runs the proxy as a
  second container in the same pod.
- The chart refuses to render the UI without a proxy, ours or the user's.
- Users named `system:...` are refused and `system:...` groups dropped, also
  after any configured prefix, so nobody signs in as a ServiceAccount, node or
  `system:masters` through the proxy.

### RBAC and admission

The UI's ServiceAccount gets one rule: `impersonate` on `users` and `groups`.
Not `serviceaccounts` (which would let it act as a pod), and not `uids` or
`userextras`.

The admission policy gains a rule: the UI's own ServiceAccount can't decide a
ToolApproval. Through impersonation the request's user is the person, so
`decidedBy == request.userInfo.username` holds and the existing rules (an
agent can't approve its own call; only the gateway records Slack decisions)
apply unchanged.

### Writes

- `writeActions` is checked in the server, before RBAC. Read-only means
  read-only even for cluster admins.
- Cross-site requests are refused: writes need an `X-Leash-Request` header and
  a JSON body (so a browser has to preflight, which the UI never answers), and
  `Sec-Fetch-Site` and `Origin` must say same-origin.
- A decision is a merge patch carrying the ToolApproval's `resourceVersion`,
  so two people deciding at once can't overwrite each other.
- Freeze patches `spec.frozen` only. The operator does the rest, and the UI
  shows the policy's phase as it changes.
- Each action writes an audit line with `"source":"webui"` and a new `actor`
  field.

### The page

Static HTML, CSS and plain JavaScript, embedded with `go:embed`. It builds the
DOM from nodes and never parses strings as HTML, so nothing from the cluster
(tool arguments, condition messages) can inject markup. The Content Security
Policy allows only the page's own files; fonts are bundled. It polls one
`/api/snapshot` endpoint every 5 seconds, which reads the four Leash resources
as the user and returns view models; lists the user can't read are left out
with a warning rather than failing the page.

## Alternatives considered

- **A privileged UI ServiceAccount plus SubjectAccessReviews.** Every read
  would need a review per object kind and namespace, and a missed check is a
  data leak. Impersonation makes the API server do the checking.
- **Forwarding the user's OIDC token to the API server.** No impersonation
  right needed, but it only works where the API server trusts the same issuer
  (not EKS, GKE or AKS by default). Could be added later as a third mode.
- **A React/Vite frontend.** Nicer to build, but adds a Node toolchain to the
  release, a large dependency tree to audit and a build step to the image.
  The UI is four screens.
- **Watches instead of polling.** Fewer requests, but long-lived
  impersonated watches per browser tab are harder to bound. Five-second polls
  of four lists are cheap; revisit if large clusters need it.
