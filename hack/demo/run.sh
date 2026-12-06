#!/usr/bin/env bash
# The Leash demo, narrated. Every step is also an assertion, so CI runs this as
# the end-to-end test. Run hack/demo/up.sh first.
#
#   hack/demo/run.sh               # interactive: pauses between steps
#   DEMO_PAUSE=0 hack/demo/run.sh  # straight through (CI)
set -uo pipefail
cd "$(dirname "$0")/../.."

GW=http://leash-gateway.leash-system.svc.cluster.local:8080
VAULT=http://vault.vault.svc.cluster.local:8200
PAUSE=${DEMO_PAUSE:-1}
PASSED=0
FAILED=0
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# ---- helpers ----

title() { printf '\n\033[1;35m━━ %s\033[0m\n' "$*"; }
say()   { printf '\033[0;37m%s\033[0m\n' "$*"; }
show()  { printf '\033[0;90m$ %s\033[0m\n' "$*"; }
pass()  { printf '  \033[1;32m✔ %s\033[0m\n' "$*"; PASSED=$((PASSED + 1)); }
fail()  { printf '  \033[1;31m✘ %s\033[0m\n' "$*"; FAILED=$((FAILED + 1)); }
pause() { if [[ $PAUSE == 1 && -t 0 ]]; then read -rp $'  \033[0;90m⏎ continue\033[0m ' _; fi; }

# agent runs a command inside the demo agent pod.
agent() { kubectl -n agents exec deploy/claude-agent -c agent -- "$@"; }

# http_call <curl args...> sets CODE and BODY.
http_call() {
  local out
  out=$(agent curl -s -w '\n%{http_code}' "$@" 2>/dev/null) || true
  CODE=${out##*$'\n'}
  BODY=${out%$'\n'*}
  [[ $CODE =~ ^[0-9]+$ ]] || CODE=000
  [[ $out == *$'\n'* ]] || BODY=""
}

model_call() { # <model> [timeout]
  http_call --max-time "${2:-10}" "$GW/anthropic/v1/messages" \
    -H 'content-type: application/json' -H 'x-api-key: not-the-real-key' \
    -d "{\"model\":\"$1\",\"max_tokens\":64,\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}"
}

mcp_call() { # <json-rpc body> [timeout]
  http_call --max-time "${2:-15}" "$GW/mcp/github" \
    -H 'content-type: application/json' -H 'accept: application/json, text/event-stream' -d "$1"
}

# eventually <seconds> <description> <command...>: retry until the command succeeds.
eventually() {
  local secs=$1 desc=$2; shift 2
  local end=$((SECONDS + secs))
  until "$@"; do
    if ((SECONDS >= end)); then fail "$desc"; return 1; fi
    sleep 2
  done
  pass "$desc"
}

code_is() { [[ $CODE == "$1" ]]; }
body_has() { [[ $BODY == *"$1"* ]]; }

# ---- the demo ----

title "1. A leashed agent"
say "claude-agent runs in namespace 'agents'. Its AgentPolicy allows Vault, and the"
say "Leash gateway for model and MCP calls. Nothing else."
show "kubectl -n agents get agentpolicy,agentidentity"
kubectl -n agents get agentpolicy,agentidentity
pause

title "2. No route to the internet"
show "curl https://example.com   (from the agent)"
blocked_internet() { ! agent curl -s -o /dev/null --max-time 5 https://example.com 2>/dev/null; }
eventually 60 "egress to example.com is blocked (DNS lookups for unlisted names are refused too)" blocked_internet
pause

title "3. Model calls go through the gateway"
say "The agent sends a placeholder API key. The mock provider only accepts the"
say "gateway's key, so a 200 means the gateway swapped it in. The agent never held it."
show "curl \$GW/anthropic/v1/messages  model=claude-sonnet-4-5"
allowed_model_ok() { model_call claude-sonnet-4-5 && code_is 200; }
if eventually 60 "allowed model answered (HTTP 200, gateway-injected key)" allowed_model_ok; then
  say "  ↳ $(printf '%s' "$BODY" | sed -n 's/.*"text":"\([^"]*\)".*/\1/p')"
fi
pause

show "curl \$GW/anthropic/v1/messages  model=claude-opus-4-5"
model_call claude-opus-4-5
if code_is 403 && body_has "not in the AgentPolicy allowlist"; then
  pass "model outside the allowlist refused (HTTP 403)"
else
  fail "model outside the allowlist: got HTTP $CODE $BODY"
fi

usage_is() { [[ $(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.usage.totalTokens}') == "$1" ]]; }
eventually 30 "token usage recorded on the AgentPolicy (1500 tokens today)" usage_is 1500
show "kubectl -n agents get agentpolicy claude-agent"
kubectl -n agents get agentpolicy claude-agent
pause

title "4. MCP tools, filtered"
show "tools/list on the github MCP server"
mcp_call '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
if body_has '"get_issue"' && ! body_has '"delete_repo"'; then
  pass "delete_repo is hidden from tools/list (denyTools: delete_*)"
else
  fail "tools/list filtering: HTTP $CODE $BODY"
fi

mcp_call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"delete_repo","arguments":{"repo":"prod"}}}'
if body_has 'is denied by the AgentPolicy'; then
  pass "calling delete_repo anyway is refused before it reaches the server"
else
  fail "delete_repo: HTTP $CODE $BODY"
fi

mcp_call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_issue","arguments":{"number":1}}}'
if body_has 'mock: called get_issue'; then pass "get_issue goes straight through"; else fail "get_issue: HTTP $CODE $BODY"; fi
pause

title "5. Risky tools wait for a human"
say "merge_pull_request needs approval. The call is held while a ToolApproval waits."
(
  mcp_call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"merge_pull_request","arguments":{"pr":42}}}' 150
  printf '%s' "$BODY" > "$TMP/merge.out"
) &
MERGE_PID=$!
approval_pending() { [[ -n $(kubectl -n agents get toolapprovals -o name 2>/dev/null) ]]; }
if eventually 60 "ToolApproval created for merge_pull_request" approval_pending; then
  show "kubectl -n agents get toolapprovals"
  kubectl -n agents get toolapprovals
  pause
  TAP=$(kubectl -n agents get toolapprovals -o jsonpath='{.items[0].metadata.name}')
  say "Someone presses Approve in Slack. (Simulated: a click signed with the Slack app's signing secret.)"
  kubectl -n leash-system port-forward deploy/leash-gateway 18082:8082 >/dev/null 2>&1 &
  PF_PID=$!
  sleep 3
  read -r SLACK_TS SLACK_SIG SLACK_BODY < <(python3 - "agents/$TAP" <<'PY'
import hashlib, hmac, json, sys, time, urllib.parse
payload = {"type": "block_actions", "user": {"id": "U0DEMO", "username": "demo"},
           "response_url": "https://hooks.slack.com/actions/demo",
           "actions": [{"action_id": "leash_approve", "value": sys.argv[1]}]}
body = urllib.parse.urlencode({"payload": json.dumps(payload)})
ts = str(int(time.time()))
sig = "v0=" + hmac.new(b"demo-signing-secret", f"v0:{ts}:{body}".encode(), hashlib.sha256).hexdigest()
print(ts, sig, body)
PY
)
  unsigned=$(curl -s -o /dev/null -w '%{http_code}' -X POST --data-binary "$SLACK_BODY" \
    -H "X-Slack-Request-Timestamp: $SLACK_TS" -H "X-Slack-Signature: v0=forged" http://127.0.0.1:18082/slack/interactions)
  [[ $unsigned == 401 ]] && pass "a click without Slack's signature is refused" || fail "unsigned click: HTTP $unsigned"
  curl -s -o /dev/null -X POST --data-binary "$SLACK_BODY" \
    -H "X-Slack-Request-Timestamp: $SLACK_TS" -H "X-Slack-Signature: $SLACK_SIG" http://127.0.0.1:18082/slack/interactions
  kill $PF_PID 2>/dev/null || true
  approved_in_slack() { [[ $(kubectl -n agents get toolapproval "$TAP" -o jsonpath='{.spec.reason}') == *"@demo (U0DEMO) in Slack"* ]]; }
  eventually 20 "the Slack click approved $TAP" approved_in_slack
  decided_by=$(kubectl -n agents get toolapproval "$TAP" -o jsonpath='{.spec.decidedBy}')
  if [[ $decided_by == slack:U0DEMO ]]; then pass "the ToolApproval records who decided: $decided_by"; else fail "decidedBy = '$decided_by'"; fi
fi
wait "$MERGE_PID"
if kubectl get validatingadmissionpolicy leash-toolapproval-decisions >/dev/null 2>&1; then
  say "Leash's admission policy checks who decides: a decision must name the user making it."
  kubectl -n agents create -f - >/dev/null <<'YAML'
apiVersion: leash.simplyzee.dev/v1alpha1
kind: ToolApproval
metadata: {name: policy-check}
spec: {policy: claude-agent, pod: claude-agent-0, serviceAccount: claude-agent, server: github, tool: merge_pull_request}
YAML
  show "kubectl patch toolapproval policy-check -p '{\"spec\":{\"decision\":\"Approved\",\"decidedBy\":\"someone-else\"}}'"
  if out=$(kubectl -n agents patch toolapproval policy-check --type merge \
      -p '{"spec":{"decision":"Approved","decidedBy":"someone-else"}}' 2>&1); then
    fail "a decision in someone else's name was accepted"
  elif [[ $out == *"must be your user name"* ]]; then
    pass "a decision in someone else's name is refused"
  else
    fail "unexpected refusal: $out"
  fi
  kubectl -n agents delete toolapproval policy-check --ignore-not-found >/dev/null
fi
if grep -q 'mock: called merge_pull_request' "$TMP/merge.out" 2>/dev/null; then
  pass "approved call went through"
else
  fail "merge_pull_request after approval: $(cat "$TMP/merge.out" 2>/dev/null)"
fi
pause

title "6. Short-lived Vault credentials"
say "The AgentIdentity gave the agent a Vault role. It logs in with its ServiceAccount token."
show "vault write auth/kubernetes/login role=leash.agents.claude-agent jwt=@token   (from the agent)"
VAULT_TOKEN_AGENT=$(agent sh -c 'jwt=$(cat /var/run/secrets/kubernetes.io/serviceaccount/token); curl -s --max-time 10 -X POST "$1/v1/auth/kubernetes/login" -d "{\"role\":\"leash.agents.claude-agent\",\"jwt\":\"$jwt\"}"' _ "$VAULT" 2>/dev/null \
  | sed -n 's/.*"client_token":"\([^"]*\)".*/\1/p')
if [[ -n $VAULT_TOKEN_AGENT ]]; then pass "agent logged in to Vault (10m token)"; else fail "Vault login failed"; fi

vault_read() { http_call --max-time 10 -H "X-Vault-Token: $VAULT_TOKEN_AGENT" "$VAULT/v1/secret/data/$1"; }
vault_read agents/claude/github-token
if code_is 200 && body_has ghp_demo; then pass "read its own secret: secret/agents/claude/github-token"; else fail "own secret: HTTP $CODE"; fi
vault_read payments/stripe-key
if code_is 403; then pass "someone else's secret is off limits (HTTP 403)"; else fail "other secret: HTTP $CODE"; fi
pause

title "7. Token budget"
say "Lower today's budget below what the agent already used:"
show "kubectl -n agents patch agentpolicy claude-agent --type merge -p '{\"spec\":{\"models\":{\"dailyTokenBudget\":1000}}}'"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"models":{"dailyTokenBudget":1000}}}' >/dev/null
over_budget() { model_call claude-sonnet-4-5 && code_is 429; }
eventually 30 "over budget: HTTP 429 until midnight UTC. Paused, not killed" over_budget
pause

title "8. The kill switch"
show "kubectl -n agents patch agentpolicy claude-agent --type merge -p '{\"spec\":{\"frozen\":true}}'"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"frozen":true}}' >/dev/null
kubectl -n agents wait agentpolicy/claude-agent --for=jsonpath='{.status.phase}'=Frozen --timeout=60s >/dev/null && pass "AgentPolicy is Frozen" || fail "AgentPolicy not Frozen"
kubectl -n agents wait agentidentity/claude-agent --for=jsonpath='{.status.phase}'=Frozen --timeout=60s >/dev/null && pass "AgentIdentity is Frozen: Vault entity disabled" || fail "AgentIdentity not Frozen"

gateway_cut() { model_call claude-sonnet-4-5 5; ! code_is 200 && ! code_is 429; }
eventually 60 "agent can't reach anything, the gateway included" gateway_cut

token_rejected() { ! kubectl -n vault exec vault-0 -- env VAULT_TOKEN="$VAULT_TOKEN_AGENT" vault kv get secret/agents/claude/github-token >/dev/null 2>&1; }
eventually 30 "the Vault token the agent already holds is rejected (even if it were used from elsewhere)" token_rejected
show "kubectl -n agents get agentpolicy,agentidentity"
kubectl -n agents get agentpolicy,agentidentity
pause

title "9. Release"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"frozen":false,"models":{"dailyTokenBudget":100000}}}' >/dev/null
eventually 60 "unfrozen: model calls work again" allowed_model_ok
token_works() { kubectl -n vault exec vault-0 -- env VAULT_TOKEN="$VAULT_TOKEN_AGENT" vault kv get secret/agents/claude/github-token >/dev/null 2>&1; }
eventually 30 "the same Vault token works again" token_works

pause

title "10. The audit trail"
gw_ready() { [[ $(kubectl -n leash-system get deploy leash-gateway -o jsonpath='{.status.readyReplicas}') -ge 2 ]]; }
eventually 60 "two gateway replicas ready, sharing budgets and runs" gw_ready
say "Every decision is on record: one AgentRun per agent pod, and a JSON audit line per call."
POD=$(kubectl -n agents get pod -l app=claude-agent -o jsonpath='{.items[0].metadata.name}')
run_field() { kubectl -n agents get agentrun "$POD" -o jsonpath="{.status.$1}" 2>/dev/null; }
run_recorded() { [[ $(run_field modelCalls) -ge 1 && $(run_field denied) -ge 3 && $(run_field approvals.approved) -ge 1 && $(run_field toolCalls) -ge 2 ]]; }
eventually 45 "AgentRun $POD counts model calls, tool calls, refusals and approvals" run_recorded
show "kubectl -n agents get agentruns"
kubectl -n agents get agentruns
gateway_logs() { kubectl -n leash-system logs -l app.kubernetes.io/component=gateway --tail=-1 --max-log-requests=10; }
gateway_audit() { gateway_logs | grep '"type":"leash.audit"' | grep '"tool":"delete_repo"' >/dev/null; }
eventually 15 "gateway audit log records the refused delete_repo call" gateway_audit
operator_audit() { kubectl -n leash-system logs deploy/leash-controller-manager --tail=-1 | grep '"type":"leash.audit"' | grep '"action":"policy.freeze"' >/dev/null; }
eventually 15 "operator audit log records the freeze" operator_audit
show "kubectl -n leash-system logs -l app.kubernetes.io/component=gateway | grep leash.audit | tail -3"
gateway_logs | grep '"type":"leash.audit"' | tail -3

pause

if command -v go >/dev/null; then
  title "11. kubectl leash"
  say "The same, from the kubectl plugin:"
  go build -o bin/kubectl-leash ./cmd/kubectl-leash
  export PATH="$PWD/bin:$PATH"
  show "kubectl leash status -n agents"
  OUT=$(kubectl leash status -n agents) && echo "$OUT"
  [[ $OUT == *claude-agent*Enforced* ]] && pass "status shows the policy Enforced" || fail "status: $OUT"
  show "kubectl leash runs -n agents"
  OUT=$(kubectl leash runs -n agents) && echo "$OUT"
  [[ $OUT == *"$POD"*claude-agent*Running* ]] && pass "runs shows the agent's AgentRun" || fail "runs: $OUT"
  show "kubectl leash freeze claude-agent -n agents"
  if kubectl leash freeze claude-agent -n agents; then pass "freeze waits for the operator to confirm"; else fail "kubectl leash freeze"; fi
  show "kubectl leash unfreeze claude-agent -n agents"
  if kubectl leash unfreeze claude-agent -n agents; then pass "unfreeze waits for the operator to confirm"; else fail "kubectl leash unfreeze"; fi
  eventually 60 "model calls work again" allowed_model_ok
fi

pause

title "12. Freeze harder: scale to zero"
say "Optionally, the kill switch also stops the agents, and brings them back after."
show "kubectl -n agents patch agentpolicy claude-agent --type merge -p '{\"spec\":{\"frozen\":true,\"onFreeze\":{\"scaleToZero\":true}}}'"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"frozen":true,"onFreeze":{"scaleToZero":true}}}' >/dev/null
scaled_down() { [[ $(kubectl -n agents get deploy claude-agent -o jsonpath='{.spec.replicas}') == 0 && \
  $(kubectl -n agents get deploy claude-agent -o jsonpath='{.metadata.annotations.leash\.simplyzee\.dev/replicas-before-freeze}') == 1 ]]; }
eventually 60 "Deployment claude-agent scaled to zero, replicas recorded" scaled_down
run_completed() { [[ $(kubectl -n agents get agentrun "$POD" -o jsonpath='{.status.phase}') == Completed ]]; }
eventually 60 "the stopped pod's AgentRun is Completed" run_completed
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"frozen":false}}' >/dev/null
restored() { [[ $(kubectl -n agents get deploy claude-agent -o jsonpath='{.status.readyReplicas}') == 1 && \
  -z $(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.scaledDown}') ]]; }
eventually 120 "unfrozen: the agent is back with its replicas" restored

pause

title "13. Leaks are flagged"
say "Network policies add up. Someone adds one that lets the agent go anywhere:"
show "kubectl -n agents apply -f allow-all-egress.yaml"
kubectl -n agents apply -f - >/dev/null <<'EOF2'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: allow-all-egress
spec:
  podSelector:
    matchLabels:
      app: claude-agent
  policyTypes: [Egress]
  egress:
  - {}
EOF2
widened() { [[ $(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.conditions[?(@.type=="EgressWidened")].status}') == True ]]; }
eventually 60 "AgentPolicy reports EgressWidened, naming the NetworkPolicy" widened
kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.conditions[?(@.type=="EgressWidened")].message}'; echo
kubectl -n agents delete networkpolicy allow-all-egress >/dev/null
not_widened() { [[ $(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.conditions[?(@.type=="EgressWidened")].status}') == False ]]; }
eventually 60 "and clears it once the policy is gone" not_widened
guarded() { [[ $(kubectl -n agents get agentidentity claude-agent -o jsonpath='{.status.conditions[?(@.type=="UnguardedPods")].status}') == False ]]; }
eventually 30 "AgentIdentity: every pod using its ServiceAccount is guarded" guarded

pause

title "14. Rate limits"
say "Budgets cap a day. Rate limits cap a minute, shared by the agent's pods and by"
say "both gateway replicas, which send each other their counts every second."
show "kubectl -n agents patch agentpolicy claude-agent --type merge -p '{\"spec\":{\"rateLimits\":{\"modelRequestsPerMinute\":3}}}'"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"rateLimits":{"modelRequestsPerMinute":3}}}' >/dev/null
peers_sharing() { [[ $(gateway_logs | grep -c 'sharing rate limit counts') -ge 2 ]]; }
eventually 30 "both gateway replicas share rate limit counts" peers_sharing
sleep 3 # let the replicas exchange counts at least once
limited() { model_call claude-sonnet-4-5 5; code_is 429 && body_has "rate limit of 3 model requests a minute"; }
eventually 60 "a model call over the limit gets 429" limited
echo "  $BODY"
peers_trusted() { ! gateway_logs | grep 'refused rate limit counts' >/dev/null; }
if peers_trusted; then pass "replicas accept each other's counts (TokenReview)"; else fail "a replica refused another's counts"; fi
rate_status() { [[ $(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.rateLimited.limit}') == modelRequestsPerMinute ]]; }
eventually 30 "AgentPolicy status records the limit" rate_status
kubectl -n agents patch agentpolicy claude-agent --type json -p '[{"op":"remove","path":"/spec/rateLimits"}]' >/dev/null
eventually 30 "without the limit, model calls work again" allowed_model_ok

pause

title "15. Secrets are redacted"
say "create_issue's result includes a CI token. The gateway replaces it before the"
say "agent sees it, and records only that it did."
show "tools/call create_issue"
mcp_call '{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"create_issue","arguments":{"title":"flaky test"}}}'
echo "  $BODY"
if body_has '[REDACTED github-token]' && ! body_has 'ghp_'; then pass "the token never reaches the agent"; else fail "create_issue: HTTP $CODE $BODY"; fi
redact_audit() { gateway_logs | grep '"action":"mcp.redact"' | grep '"github-token":1' >/dev/null; }
eventually 15 "audit log records the redaction, without the token" redact_audit
if gateway_logs | grep '"type":"leash.audit"' | grep 'ghp_' >/dev/null; then fail "the token is in the audit log"; else pass "the token isn't in the audit log"; fi
# Step 12 replaced the agent pod, so check every AgentRun rather than one pod's.
run_redactions() { kubectl -n agents get agentruns -o jsonpath='{range .items[*]}{.status.redactions}{"\n"}{end}' | grep -E '^[1-9]' >/dev/null; }
eventually 45 "AgentRun counts the redaction" run_redactions

pause

title "16. Cost budgets"
say "The gateway config prices claude-sonnet-* at \$3 in and \$15 out per million"
say "tokens, so every call so far has a cost. claude-haiku-* has no price."
spend_counted() { [[ -n $(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.usage.cost}') ]]; }
eventually 30 "today's spend is in status.usage.cost" spend_counted
echo "  \$$(kubectl -n agents get agentpolicy claude-agent -o jsonpath='{.status.usage.cost}') spent today"
run_cost() { kubectl -n agents get agentruns -o jsonpath='{range .items[*]}{.status.costMicros}{"\n"}{end}' | grep -E '^[1-9]' >/dev/null; }
eventually 45 "AgentRuns record what their calls cost" run_cost

say "With a cost budget, a model the gateway can't price is refused:"
show "kubectl -n agents patch agentpolicy claude-agent --type merge -p '{\"spec\":{\"models\":{\"dailyCostBudget\":\"100\"}}}'"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"models":{"dailyCostBudget":"100"}}}' >/dev/null
unpriced() { model_call claude-haiku-4-5 && code_is 403 && body_has "has no price"; }
eventually 30 "an unpriced model is refused (HTTP 403)" unpriced
echo "  $BODY"
priced_ok() { model_call claude-sonnet-4-5 && code_is 200; }
eventually 30 "a priced model is still allowed" priced_ok

say "Lower the cost budget below what's been spent:"
show "kubectl -n agents patch agentpolicy claude-agent --type merge -p '{\"spec\":{\"models\":{\"dailyCostBudget\":\"0.01\"}}}'"
kubectl -n agents patch agentpolicy claude-agent --type merge -p '{"spec":{"models":{"dailyCostBudget":"0.01"}}}' >/dev/null
cost_spent() { model_call claude-sonnet-4-5 && code_is 429 && body_has "daily cost budget of \$0.01 spent"; }
eventually 30 "over the cost budget: HTTP 429 until midnight UTC" cost_spent
echo "  $BODY"
kubectl -n agents patch agentpolicy claude-agent --type json -p '[{"op":"remove","path":"/spec/models/dailyCostBudget"}]' >/dev/null
eventually 30 "without the cost budget, model calls work again" allowed_model_ok

pause

title "17. Vault tokens die with their pod"
say "With vault.authMethod jwt the agent logs in with a pod-bound token, so each Vault"
say "token records the pod it was issued to. When the pod exits, Leash revokes them."
show "kubectl apply -f hack/demo/jwt-agent.yaml"
# The pod needs the ServiceAccount the identity creates, so apply until it's there.
kubectl apply -f hack/demo/jwt-agent.yaml >/dev/null 2>&1 || true
jwt_identity_ready() { [[ $(kubectl -n agents get agentidentity token-agent -o jsonpath='{.status.vault.authMethod}') == jwt ]] &&
  kubectl -n agents get serviceaccount token-agent >/dev/null 2>&1; }
eventually 60 "the identity has a JWT auth role" jwt_identity_ready
kubectl apply -f hack/demo/jwt-agent.yaml >/dev/null
kubectl -n agents wait --for=condition=Ready pod/token-agent --timeout=2m >/dev/null
POD_JWT=$(kubectl -n agents exec token-agent -- cat /var/run/secrets/vault/token)
jwt_login() { kubectl -n vault exec vault-0 -- vault write -field=token auth/jwt/login role=leash.agents.token-agent jwt="$POD_JWT" 2>/dev/null; }
token_reads() { kubectl -n vault exec vault-0 -- env VAULT_TOKEN="$1" vault kv get secret/agents/claude/github-token >/dev/null 2>&1; }
token_revoked() { ! token_reads "$1"; }
show "vault write auth/jwt/login role=leash.agents.token-agent jwt=@/var/run/secrets/vault/token"
POD_TOKEN=$(jwt_login)
if [[ -n $POD_TOKEN ]] && token_reads "$POD_TOKEN"; then pass "the pod logged in and reads its secret"; else fail "JWT login failed"; fi

show "kubectl -n agents delete pod token-agent"
kubectl -n agents delete pod token-agent --wait=false >/dev/null
eventually 60 "Leash revokes the pod's token once it exits" token_revoked "$POD_TOKEN"
revoked_event() { kubectl -n agents get events --field-selector reason=VaultTokensRevoked -o name | grep . >/dev/null; }
eventually 15 "the AgentIdentity has a VaultTokensRevoked event" revoked_event
kubectl -n agents wait --for=delete pod/token-agent --timeout=1m >/dev/null 2>&1 || true

say "Vault checks the pod's JWT offline, so a copy still logs in until it expires."
say "Leash revokes anything it gets too:"
LATE_TOKEN=$(jwt_login)
if [[ -n $LATE_TOKEN ]]; then
  eventually 60 "a token from a replayed JWT is revoked as well" token_revoked "$LATE_TOKEN"
else
  fail "replaying the pod's JWT didn't log in"
fi
revoke_audit() { kubectl -n leash-system logs deploy/leash-controller-manager --tail=-1 | grep '"type":"leash.audit"' | grep '"action":"identity.revoke_tokens"' >/dev/null; }
eventually 15 "the audit log records the revocation" revoke_audit
kubectl delete -f hack/demo/jwt-agent.yaml --ignore-not-found >/dev/null

pause

title "18. Traces"
say "The gateway sends an OpenTelemetry span for each request: who called, what was"
say "decided, tokens and cost. An agent that sends a traceparent gets the gateway's"
say "spans in its own trace. Here the mock upstream receives the spans and logs them."
TRACE_ID=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
show "curl -H 'traceparent: 00-$TRACE_ID-…-01' \$GW/anthropic/v1/messages"
http_call --max-time 10 "$GW/anthropic/v1/messages" \
  -H 'content-type: application/json' -H "traceparent: 00-$TRACE_ID-00f067aa0ba902b7-01" \
  -d '{"model":"claude-sonnet-4-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}'
collector_has_span() {
  kubectl -n upstreams logs deploy/mock-upstream --tail=-1 2>/dev/null |
    grep "otlp span trace=$TRACE_ID name=\"model anthropic\"" >/dev/null
}
eventually 60 "the gateway's span arrived over OTLP, in the agent's trace" collector_has_span
audit_has_trace() {
  kubectl -n leash-system logs -l app.kubernetes.io/name=leash-gateway --tail=-1 --prefix=false 2>/dev/null |
    grep '"type":"leash.audit"' | grep "\"trace_id\":\"$TRACE_ID\"" >/dev/null
}
eventually 15 "the audit line carries the trace ID" audit_has_trace

printf '\n\033[1m%d passed, %d failed\033[0m\n' "$PASSED" "$FAILED"
[[ $FAILED -eq 0 ]]
