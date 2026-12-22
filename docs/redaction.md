---
title: Redact secrets from tool results
description: The gateway replaces API keys, tokens and private keys in what MCP servers send back, before the agent sees them.
---

A tool that reads a config file, or a shell that runs `env`, can return an API
key, a token or a private key. Once the agent has it, it goes to the model
provider in the next prompt. The gateway scans every message an MCP server sends
back and replaces secrets before the agent sees them:

```text
GITHUB_TOKEN=[REDACTED github-token]
```

It's **on by default** for every policy with `mcp`, using the default detectors.

## Settings

```yaml
spec:
  mcp:
    redaction:
      action: Replace          # or Block
      detectors: [default, password-assignment]
      patterns:
      - name: employee-id
        regex: 'EMP-[0-9]{6}'
```

| Field | What it does |
|---|---|
| `enabled` | `false` turns redaction off for this policy. Default `true`. |
| `action` | `Replace` (default) replaces each secret. `Block` replaces the whole result with an error, `Leash: tool result withheld: it contained a secret (github-token)`. |
| `detectors` | Built-in detectors by name. `default` stands for every default one. Default `[default]`. |
| `patterns` | Your own detectors: a `name`, and a [RE2](https://github.com/google/re2/wiki/Syntax) `regex`. Every match is replaced. |

## Built-in detectors

| Name | Matches | Default |
|---|---|---|
| `aws-access-key` | `AKIA` or `ASIA`, then 16 characters | yes |
| `github-token` | `ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_` and `github_pat_` tokens | yes |
| `gitlab-token` | `glpat-` tokens | yes |
| `slack-token` | `xoxb-`, `xoxp-`, `xoxa-`, `xoxr-` and `xoxs-` tokens | yes |
| `anthropic-key` | `sk-ant-` keys | yes |
| `openai-key` | `sk-proj-` and `sk-svcacct-` keys | yes |
| `stripe-key` | `sk_live_` and `rk_live_` keys | yes |
| `google-api-key` | `AIza`, then 35 characters | yes |
| `huggingface-token` | `hf_`, then at least 34 letters or digits | yes |
| `npm-token` | `npm_`, then exactly 36 letters or digits | yes |
| `private-key` | `-----BEGIN … PRIVATE KEY-----` blocks, including cut-off ones | yes |
| `jwt` | three base64url parts starting `eyJ` | yes |
| `password-assignment` | the value in `password=…`, `secret: …`, `api_key=…` and similar (6+ characters) | no |

The defaults match fixed prefixes or structures, so commit hashes, UUIDs and
base64 don't trip them. `password-assignment` is noisier, since it also matches
placeholders in docs and examples, so opt in by name.

## What's scanned

- **Every message from an MCP server:** tool results (`content` text, embedded
  resources, `structuredContent`), errors, and requests and notifications the
  server sends. This covers plain JSON and streamed (`text/event-stream`)
  responses. A message is passed on byte for byte when nothing is found.
- **Every string a client could decode:** values and object keys, after JSON
  escapes are decoded, and every JSON value in a response, not just the first.
  Anything that isn't JSON is scanned as text.
- **Binary content** (images, audio, resource blobs) can't be scanned. It's
  passed on under `Replace`, and withheld under `Block`.
- **Messages over 4 MiB** are withheld, whatever the action.

Not scanned: model prompts and responses, and tool arguments (what the agent
sends to a tool). For arguments, use [tool rules](tool-rules.md).

## When something's wrong

If a pattern doesn't compile or a detector name is unknown, the policy reports
`Degraded` with the error. The gateway then refuses every MCP request for that
policy until it's fixed, rather than passing results unscanned.

## Seeing it

- **Audit:** one `mcp.redact` line per result with secrets in it. It has the
  server, the tool, and a count per detector, never the secret. The decision is
  `redacted`, or `withheld` under `Block`.
- **Metrics:** `leash_gateway_redactions_total{namespace, policy, detector}`.
- **AgentRuns:** `status.redactions` counts secrets removed for each pod.
