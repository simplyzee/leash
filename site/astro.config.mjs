// The Leash website: a landing page (src/pages/index.astro) and the docs,
// which live in the repo's top-level docs/ folder and are rendered by Starlight.
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { fileURLToPath } from 'node:url';
import { satteri } from '@astrojs/markdown-satteri';
import { repoLinks } from './src/plugins/repo-links.mjs';
import { sidebar } from './src/sidebar.mjs';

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
      // Share images, structured data and per-page meta come from src/routeData.ts.
      head: [
        { tag: 'link', attrs: { rel: 'apple-touch-icon', href: '/apple-touch-icon.png' } },
        { tag: 'link', attrs: { rel: 'manifest', href: '/site.webmanifest' } },
        { tag: 'link', attrs: { rel: 'alternate', type: 'text/plain', title: 'LLM-friendly docs', href: '/llms.txt' } },
      ],
      sidebar,
      routeMiddleware: './src/routeData.ts',
    }),
  ],
});
