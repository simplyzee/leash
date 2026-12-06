// llms.txt (https://llmstxt.org): what Leash is, and every docs page, for AI answer engines.
import type { APIRoute } from 'astro';
import { getCollection } from 'astro:content';
import { sidebar } from '../sidebar.mjs';
import { SITE, REPO, SUMMARY } from '../seo';

export const GET: APIRoute = async () => {
  const docs = new Map((await getCollection('docs')).map((e) => [e.id, e]));
  const lines = [
    '# Leash',
    '',
    `> ${SUMMARY}`,
    '',
    'Leash v1.0 runs on Kubernetes 1.30 and later. It has two parts: an operator that turns AgentPolicy and AgentIdentity resources into network policy and Vault roles, and a gateway that every model and MCP call goes through. Supported model providers: OpenAI, Anthropic, Google Gemini, Amazon Bedrock, Azure OpenAI, and OpenAI- or Anthropic-compatible APIs. Install with Helm (`helm install leash oci://ghcr.io/simplyzee/charts/leash -n leash-system --create-namespace`) or the release install.yaml. Apache-2.0.',
    '',
    `- [Source code](${REPO})`,
    `- [Releases](${REPO}/releases)`,
    `- [Full docs in one file](${SITE}/llms-full.txt)`,
    '',
  ];
  for (const group of sidebar) {
    lines.push(`## ${group.label}`, '');
    for (const { slug } of group.items) {
      const e = docs.get(slug);
      if (!e) continue;
      const path = slug === 'docs' ? '/docs/' : `/${slug}/`;
      lines.push(`- [${e.data.title}](${SITE}${path})${e.data.description ? `: ${e.data.description}` : ''}`);
    }
    lines.push('');
  }
  return new Response(lines.join('\n'), { headers: { 'Content-Type': 'text/plain; charset=utf-8' } });
};
