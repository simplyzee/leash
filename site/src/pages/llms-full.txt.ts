// Every docs page in one plain markdown file, in sidebar order, for AI answer engines.
import type { APIRoute } from 'astro';
import { getCollection } from 'astro:content';
import { sidebar } from '../sidebar.mjs';
import { SITE, SUMMARY } from '../seo';

export const GET: APIRoute = async () => {
  const docs = new Map((await getCollection('docs')).map((e) => [e.id, e]));
  const out = [`# Leash documentation`, '', `> ${SUMMARY}`, '', `Source: ${SITE}/docs/`, ''];
  for (const group of sidebar) {
    for (const { slug } of group.items) {
      const e = docs.get(slug);
      if (!e?.body) continue;
      const path = slug === 'docs' ? '/docs/' : `/${slug}/`;
      const body = e.body
        .replace(/^import .*$/gm, '')
        .replace(/\]\((?!https?:|#)([^)#]+?)\.mdx?(#[^)]*)?\)/g, (_, p, h = '') => `](${SITE}/docs/${p}/${h})`)
        .trim();
      out.push('---', '', `# ${e.data.title}`, '', `URL: ${SITE}${path}`, '', body, '');
    }
  }
  return new Response(out.join('\n'), { headers: { 'Content-Type': 'text/plain; charset=utf-8' } });
};
