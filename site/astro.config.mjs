// The Leash website: a landing page (src/pages/index.astro) and the docs,
// which live in the repo's top-level docs/ folder and are rendered by Starlight.
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { fileURLToPath } from 'node:url';
import { satteri } from '@astrojs/markdown-satteri';
import { repoLinks } from './src/plugins/repo-links.mjs';

// MDX pages in ../docs import Starlight's components, but packages resolve from
// the importing file, and ../docs has no node_modules. Point them here.
const starlightComponents = fileURLToPath(
  new URL('./node_modules/@astrojs/starlight/dist/components.ts', import.meta.url),
);

export default defineConfig({
  site: 'https://leash.simplyzee.dev',
  markdown: { processor: satteri({ mdastPlugins: [repoLinks] }) },
  vite: {
    resolve: { alias: [{ find: /^@astrojs\/starlight\/components$/, replacement: starlightComponents }] },
    server: { fs: { allow: ['..'] } },
  },
  integrations: [
    starlight({
      title: 'Leash',
      description: 'Guardrails for AI agents in Kubernetes: egress allowlists, token budgets, human approval for risky tools, scoped Vault credentials and a kill switch.',
      logo: { src: './src/assets/logo.svg', alt: 'Leash' },
      favicon: '/favicon.svg',
      social: [{ icon: 'github', label: 'GitHub', href: 'https://github.com/simplyzee/leash' }],
      editLink: { baseUrl: 'https://github.com/simplyzee/leash/edit/main/site/' },
      lastUpdated: true,
      // Languages Shiki doesn't ship: Alloy is HCL-like; LogQL and PromQL stay plain.
      expressiveCode: { shiki: { langAlias: { alloy: 'hcl', logql: 'txt', promql: 'txt' } } },
      components: { ThemeProvider: './src/components/ThemeProvider.astro' },
      customCss: [
        '@fontsource-variable/inter',
        '@fontsource-variable/bricolage-grotesque',
        '@fontsource-variable/jetbrains-mono',
        './src/styles/docs.css',
      ],
      head: [
        { tag: 'meta', attrs: { property: 'og:image', content: 'https://leash.simplyzee.dev/og.png' } },
        { tag: 'meta', attrs: { name: 'twitter:card', content: 'summary_large_image' } },
      ],
      sidebar: [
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
      ],
    }),
  ],
});
