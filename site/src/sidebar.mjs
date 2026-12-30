// The docs sidebar, shared by astro.config.mjs and the share images (for each page's section).
export const sidebar = [
  { label: 'Get started', items: [
    { slug: 'docs' },
    { slug: 'docs/quick-start' },
    { slug: 'docs/install' },
    { slug: 'docs/managed-kubernetes' },
    { slug: 'docs/verify' },
    { slug: 'docs/upgrading' },
    { slug: 'docs/first-agent' },
  ] },
  { label: 'Concepts', items: [
    { slug: 'docs/how-it-works' },
    { slug: 'docs/agentpolicy' },
    { slug: 'docs/agentidentity' },
    { slug: 'docs/approvals-and-runs' },
    { slug: 'docs/security-model' },
  ] },
  { label: 'Guides', items: [
    { slug: 'docs/egress' },
    { slug: 'docs/kill-switch' },
    { slug: 'docs/models-and-budgets' },
    { slug: 'docs/rate-limits' },
    { slug: 'docs/mcp-and-approvals' },
    { slug: 'docs/tool-rules' },
    { slug: 'docs/redaction' },
    { slug: 'docs/vault' },
    { slug: 'docs/audit' },
    { slug: 'docs/tracing' },
    { slug: 'docs/kubectl-leash' },
    { slug: 'docs/web-ui' },
  ] },
  { label: 'Reference', items: [
    { slug: 'docs/gateway' },
    { slug: 'docs/helm-values' },
    { slug: 'docs/flags' },
    { slug: 'docs/metrics-and-conditions' },
  ] },
  { label: 'Help', items: [
    { slug: 'docs/troubleshooting' },
    { slug: 'docs/faq' },
  ] },
];

/** Section label for a docs id, e.g. 'docs/egress' -> 'Guides'. */
export const sectionOf = (id) => sidebar.find((g) => g.items.some((i) => i.slug === id))?.label ?? 'Docs';
