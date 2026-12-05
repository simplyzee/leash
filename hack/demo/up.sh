#!/usr/bin/env bash
# Stand up the Leash demo: kind + Cilium + Vault (dev mode) + Leash + a mock
# model provider / MCP server + one demo agent.
#
#   hack/demo/up.sh        # then hack/demo/run.sh
#   hack/demo/down.sh      # to clean up
#
# Needs docker, kind, helm and kubectl.
set -euo pipefail
cd "$(dirname "$0")/../.."

CLUSTER=${CLUSTER:-leash-demo}
INSTALL=${INSTALL:-kustomize}         # kustomize | helm
CILIUM_VERSION=${CILIUM_VERSION:-}   # empty: latest
KUSTOMIZE=${KUSTOMIZE:-bin/kustomize}

step() { printf '\n\033[1;36m==> %s\033[0m\n' "$*"; }
for bin in docker kind helm kubectl; do
  command -v "$bin" >/dev/null || { echo "missing $bin" >&2; exit 1; }
done

step "kind cluster '$CLUSTER' (no default CNI)"
if ! kind get clusters | grep -qx "$CLUSTER"; then
  kind create cluster --name "$CLUSTER" --config hack/demo/kind.yaml
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null

step "Cilium"
helm repo add cilium https://helm.cilium.io >/dev/null 2>&1 || true
helm repo add hashicorp https://helm.releases.hashicorp.com >/dev/null 2>&1 || true
helm repo update >/dev/null
helm upgrade --install cilium cilium/cilium -n kube-system ${CILIUM_VERSION:+--version "$CILIUM_VERSION"} \
  --set image.pullPolicy=IfNotPresent \
  --set ipam.mode=kubernetes \
  --set operator.replicas=1 \
  --wait --timeout 10m
kubectl -n kube-system rollout status ds/cilium --timeout=5m
kubectl wait --for=condition=Ready nodes --all --timeout=5m

step "Building images"
docker build -t leash:demo .
docker build -f hack/demo/mock/Dockerfile -t leash-mock-upstream:demo .
kind load docker-image leash:demo leash-mock-upstream:demo --name "$CLUSTER"

step "Vault (dev mode)"
helm upgrade --install vault hashicorp/vault -n vault --create-namespace \
  --set server.dev.enabled=true \
  --set server.dev.devRootToken=root \
  --set injector.enabled=false \
  --wait --timeout 5m
kubectl -n vault wait --for=condition=Ready pod/vault-0 --timeout=5m
vaultc() { kubectl -n vault exec -i vault-0 -- env VAULT_TOKEN=root vault "$@"; }
vaultc auth enable kubernetes >/dev/null 2>&1 || true
vaultc write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc:443 >/dev/null
vaultc policy write leash - < hack/demo/vault-leash-policy.hcl >/dev/null
vaultc write auth/kubernetes/role/leash \
  bound_service_account_names=leash-controller-manager \
  bound_service_account_namespaces=leash-system \
  token_policies=leash token_ttl=1h >/dev/null
# JWT auth for pod-bound tokens (vault.authMethod jwt): Vault checks the
# ServiceAccount tokens against the cluster's OIDC discovery document, which
# it fetches without credentials.
vaultc auth enable jwt >/dev/null 2>&1 || true
kubectl create clusterrolebinding leash-demo-oidc-reviewer \
  --clusterrole=system:service-account-issuer-discovery --group=system:unauthenticated \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
issuer=$(kubectl get --raw /.well-known/openid-configuration | sed -E 's/.*"issuer":"([^"]+)".*/\1/')
vaultc write auth/jwt/config oidc_discovery_url="$issuer" \
  oidc_discovery_ca_pem=@/var/run/secrets/kubernetes.io/serviceaccount/ca.crt >/dev/null
vaultc kv put secret/agents/claude/github-token value=ghp_demo_not_a_real_token >/dev/null
vaultc kv put secret/payments/stripe-key value=sk_live_not_for_agents >/dev/null
echo "Vault ready: kubernetes and jwt auth, Leash operator role, two secrets"

step "Mock model provider and MCP server"
kubectl apply -f hack/demo/upstreams.yaml
kubectl -n upstreams rollout status deploy/mock-upstream --timeout=3m
kubectl apply -f hack/demo/otel-collector.yaml
kubectl -n upstreams rollout status deploy/otel-collector --timeout=3m

step "Leash (installed with $INSTALL)"
if [[ $INSTALL == helm ]]; then
  helm upgrade --install leash charts/leash -n leash-system --create-namespace \
    -f hack/demo/helm-values.yaml --wait --timeout 5m
else
  [[ -x "$KUSTOMIZE" ]] || make kustomize >/dev/null
  "$KUSTOMIZE" build hack/demo/overlay | kubectl apply --server-side -f -
fi
kubectl -n leash-system rollout status deploy/leash-controller-manager --timeout=3m
kubectl -n leash-system rollout status deploy/leash-gateway --timeout=3m

step "Demo agent"
kubectl apply -f hack/demo/agent.yaml
kubectl -n agents wait agentpolicy/claude-agent --for=jsonpath='{.status.phase}'=Enforced --timeout=2m
kubectl -n agents wait agentidentity/claude-agent --for=jsonpath='{.status.phase}'=Active --timeout=2m
kubectl -n agents rollout status deploy/claude-agent --timeout=3m

step "Ready"
kubectl -n agents get agentpolicies,agentidentities
echo
echo "Run the demo: hack/demo/run.sh"
