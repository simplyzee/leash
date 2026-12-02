---
title: Rules on tool arguments
description: Deny an MCP tool call, or hold it for a human, based on its arguments, with CEL.
---

`allowTools`, `denyTools` and `requireApproval` decide by tool name. Tool rules
look at each call's **arguments**: merge pull requests only in one repo, run
shell commands but not `rm`, or hold only the calls that matter.

```yaml
spec:
  mcp:
    servers:
    - name: github
      allowTools: ["get_*", "list_*", "create_pull_request", "merge_pull_request"]
      toolRules:
      - name: our-repos-only
        tools: ["create_pull_request", "merge_pull_request"]
        when: '!(args.owner == "simplyzee" && args.repo in ["leash", "simplyzee-charts"])'
        action: Deny
        message: only simplyzee/leash and simplyzee/simplyzee-charts
      - name: squash-merges-need-a-human
        tools: ["merge_pull_request"]
        when: 'has(args.merge_method) && args.merge_method == "squash"'
        action: RequireApproval
```

## How a call is decided

1. **By name**, as before: `denyTools`, then `requireApproval`, then
   `allowTools`. A denied or unlisted tool is refused here.
2. **By arguments**: a call that's allowed or held is checked against the
   server's `toolRules` in order. The first rule whose `tools` match and whose
   `when` is true decides: `Deny` refuses the call, and `RequireApproval` holds
   it for a human.

So rules only ever make the policy stricter. To allow something only in some
cases, deny it in the others, as `our-repos-only` does above.

## Writing conditions

`when` is a [CEL](https://cel.dev) expression, the language Kubernetes uses for
validation rules. `args` is the call's `arguments` object.

| Condition | True when |
|---|---|
| `args.repo == "leash"` | a field equals a value |
| `args.repo in ["leash", "docs"]` | it's one of several |
| `has(args.force) && args.force` | an optional field is set and true |
| `args.path.startsWith("/workspace/")` | a string starts with something |
| `args.command.matches("(^\|[;&\|]\\s*)(rm\|curl)\\b")` | a regular expression ([RE2](https://github.com/google/re2/wiki/Syntax)) matches |
| `args.labels.exists(l, l == "secret")` | any item in a list matches |
| `size(args.files) > 20` | a list or string is long |
| `args.count > 10` | a number compares (JSON numbers work against integers) |

The CEL standard library is available, plus its string, list and set
extensions (`lowerAscii`, `split`, `join`, `sets.contains` and others).

:::caution[Optional fields]
Reading a field that isn't there is an error, and errors **deny** the call. Guard
optional fields with `has(args.x)`, or a rule meant to hold calls can end up
denying them.
:::

## When something goes wrong

Every failure denies the call. None of them let it through.

- **A rule doesn't compile.** The policy reports `Degraded`, naming the rule and
  the error, and the gateway denies **every** call to that server until it's
  fixed. Egress rules are still applied.
- **A condition fails to evaluate**, from a missing field, a wrong type or an
  expression that's too expensive. That call is denied, and the refusal names
  the rule.
- **The arguments are over 64 KiB, or aren't a JSON object.** Calls to tools
  that have rules are denied.

Check a policy's rules after applying it:

```sh
kubectl -n agents get agentpolicy claude-agent \
  -o jsonpath='{.status.conditions[?(@.type=="Degraded")].message}'
```

## What you'll see

- **The agent** gets `Leash: tool "merge_pull_request" is denied by rule "our-repos-only": only simplyzee/leash and simplyzee/simplyzee-charts`.
- **Audit lines** for tool calls carry `"rule": "our-repos-only"`.
- **ToolApprovals** created by a rule have `spec.rule`, and the Slack message says which rule held the call.

## Examples

**Shell server: block destructive commands, hold anything with sudo**

```yaml
- name: shell
  toolRules:
  - name: no-destructive-commands
    tools: ["run_command"]
    when: 'args.command.matches("(^|[;&|]\\s*)(rm|dd|mkfs|curl|wget)\\b")'
    action: Deny
  - name: sudo-needs-a-human
    tools: ["run_command"]
    when: 'args.command.contains("sudo")'
    action: RequireApproval
```

**Filesystem server: stay inside the workspace**

```yaml
- name: filesystem
  toolRules:
  - name: workspace-only
    tools: ["*"]
    when: 'has(args.path) && !(args.path.startsWith("/workspace/") && !args.path.contains(".."))'
    action: Deny
    message: only files under /workspace
```

Argument names differ between MCP servers. Check a server's tool list
(`tools/list`) for the exact names before writing rules.
