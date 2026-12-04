# Security policy

Leash sits between AI agents and everything they can reach, so a way around it
is a security bug. Thank you for reporting one privately.

## Reporting a vulnerability

Please **don't open a public issue**. Report it through GitHub instead:

**[Report a vulnerability](https://github.com/simplyzee/leash/security/advisories/new)**

Include what you can of:

- the Leash version, and whether the cluster uses Cilium or the NetworkPolicy fallback
- what an agent (or anyone else) can do that it shouldn't
- steps or manifests to reproduce it

The discussion stays private until a fix is released. Then the advisory is
published, with credit to you unless you'd rather not be named.

## Supported versions

Leash is pre-1.0. Fixes go into the latest minor release only, so upgrade to it
to get them.

| Version | Supported |
|---|---|
| Latest 0.x minor | Yes |
| Older releases | No |

## Security model

[docs/security-model.md](docs/security-model.md) says what Leash protects
against, what it trusts, its known limits, and what past reviews found.

## Automated checks

Every pull request, every push to main, and a weekly run go through:

- **govulncheck**: known vulnerabilities in Go code Leash actually calls
- **gosec** and **CodeQL**: static analysis for security bugs
- **the race detector**: the full test suite under `go test -race`
- **Trivy**: the container image, Go and npm dependencies, and the Helm chart and manifests
- **Fuzzing**: everything that parses what agents, providers and MCP servers send (JSON-RPC requests, usage and streamed responses, redaction, tool rules, the gateway config), checking properties such as "no secret survives redaction" and "the gateway reads a request the same way an MCP server does"

Known vulnerabilities and high-severity findings fail the check. Every finding
is listed in the repository's Security tab. OpenSSF Scorecard rates the
project's supply-chain practices, and Dependabot proposes dependency updates
weekly. Every GitHub Action is pinned to a commit SHA, and each workflow job
gets only the token permissions it needs.

These checks support a full security review, which is tracked in
[#38](https://github.com/simplyzee/leash/issues/38). They don't replace it.

## In scope

Anything that gets an agent past its guardrails, for example:

- egress to a destination its AgentPolicy doesn't allow, or any egress while frozen (on Cilium)
- calling a model or MCP tool the policy denies, or skipping a required approval
- spending past a budget by more than the documented flush window
- the gateway attributing a call to the wrong pod or policy
- deciding a ToolApproval without permission, or forging a Slack callback
- reading Vault secrets outside an AgentIdentity's paths, or after a freeze
- leaking provider keys or other gateway credentials to agents

## Documented limits

These are known and covered in the docs, so they aren't vulnerabilities by
themselves:

- The NetworkPolicy fallback can't enforce domain-name rules. The policy
  reports `Degraded`, and those rules fail closed.
- Other network policies that allow egress from the same pods widen what they
  can reach. The policy reports `EgressWidened`.
- Token budgets are soft: a call in flight finishes, and replicas share counts
  every flush interval.
- Anyone who can edit AgentPolicies, Secrets or the operator in the cluster can
  change what Leash enforces. Protect those with RBAC.
