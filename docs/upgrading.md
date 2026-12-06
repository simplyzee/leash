---
title: Versions and upgrades
description: What the v1 API promises, the Kubernetes versions Leash needs, and how to upgrade from v0.x to v1.0.
---

## The v1 API

From v1.0, Leash's API is `leash.simplyzee.dev/v1`. Through every v1.x
release:

- **Changes are additive.** New optional fields and new values may appear.
  Nothing is removed or renamed, and no field changes type.
- **Defaults don't change.** A field you leave out means the same thing in every
  v1.x release. The defaults are in the CRD schema, so `kubectl get -o yaml`
  shows them.
- **Stricter validation won't lock you out.** Kubernetes ratchets validation, so
  an object that was valid can still be updated.
- **Behaviour changes are opt-in,** through a new field.

Status fields follow the same rules, except that a status field replaced by a
newer one is still written for one more minor release.

## v1alpha1

`v1alpha1` is still served in v1.0, with the same schema, so existing
manifests keep working. Using it prints a deprecation warning. It will be
removed no sooner than two minor releases and six months after v1.0. Move
your manifests to `v1` by changing their `apiVersion`; nothing else changes.

```sh
sed -i 's#leash.simplyzee.dev/v1alpha1#leash.simplyzee.dev/v1#' my-agents/*.yaml
```

## Kubernetes versions

Leash v1.0 needs Kubernetes **1.30 or later**, for ValidatingAdmissionPolicy and
CRD validation ratcheting. EKS, GKE and AKS all support it.

## Upgrading from v0.x to v1.0

1. **Update the CRDs.** Helm doesn't upgrade CRDs, so apply them first:

   ```sh
   helm show crds simplyzee/leash --version 1.0.0 | kubectl apply --server-side -f -
   ```

   With plain manifests, applying the new `install.yaml` updates them.

2. **Upgrade Leash:**

   ```sh
   helm upgrade leash simplyzee/leash --version 1.0.0 -n leash-system
   ```

3. **Let the operator migrate storage.** On start, it rewrites every Leash
   object still stored as `v1alpha1`, unchanged, so it's stored as `v1`, then
   records that in the CRDs. Check it's done:

   ```sh
   kubectl get crd agentpolicies.leash.simplyzee.dev -o jsonpath='{.status.storedVersions}'
   # ["v1"]
   ```

   If you use kube-storage-version-migrator instead, start the operator with
   `--migrate-storage=false`.

4. **Move your manifests to `v1`** when it suits you (see [above](#v1alpha1)).

### What changes for you

- **Who decided a tool call is checked.** The admission policy that checks
  ToolApproval decisions is now on by default (chart value
  `admissionPolicy.enabled`). `kubectl leash approve` and `deny`, and Slack,
  already record who decided. If your own tooling sets `spec.decision`, it must
  also set `spec.decidedBy` to the user it runs as. See
  [Who decided](approvals-and-runs.md#who-decided).
- **The operator can update ToolApprovals and AgentRuns,** to migrate their
  storage. The admission policy refuses decisions made by the operator.
- **Nothing else.** The fields, defaults and behaviour of every resource are the
  same as in v0.9.
