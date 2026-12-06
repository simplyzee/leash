// Per-page SEO for the docs: share image, Twitter/X card, and schema.org data
// (TechArticle and breadcrumbs everywhere, FAQPage on the FAQ).
import { defineRouteMiddleware } from '@astrojs/starlight/route-data';
import { sectionOf } from './sidebar.mjs';
import { SITE, author, faqFrom, faqPage, ld } from './seo';

export const onRequest = defineRouteMiddleware((context) => {
  const route = context.locals.starlightRoute;
  const { entry, head } = route;
  const id = entry.id;
  const title = entry.data.title;
  const description = entry.data.description ?? '';
  const url = new URL(context.url.pathname, SITE).href;
  const image = `${SITE}/og/${id}.png`;
  const alt = `${title}: Leash docs`;
  const meta = (attrs: Record<string, string>) => head.push({ tag: 'meta', attrs, content: '' });
  const ogTitle = head.find((t) => t.attrs?.property === 'og:title');
  if (ogTitle?.attrs && id !== 'docs') ogTitle.attrs.content = `${title} | Leash`;
  meta({ property: 'og:image', content: image });
  meta({ property: 'og:image:width', content: '1200' });
  meta({ property: 'og:image:height', content: '630' });
  meta({ property: 'og:image:alt', content: alt });
  meta({ name: 'twitter:title', content: `${title} | Leash` });
  if (description) meta({ name: 'twitter:description', content: description });
  meta({ name: 'twitter:image', content: image });
  meta({ name: 'twitter:image:alt', content: alt });

  const section = sectionOf(id);
  const crumbs = [
    { name: 'Leash', item: `${SITE}/` },
    { name: 'Docs', item: `${SITE}/docs/` },
    ...(id === 'docs' ? [] : [{ name: title, item: url }]),
  ];
  const graph: unknown[] = [
    {
      '@context': 'https://schema.org',
      '@type': 'TechArticle',
      headline: title,
      description,
      url,
      image,
      inLanguage: 'en',
      articleSection: section,
      author,
      publisher: author,
      isPartOf: { '@id': `${SITE}/#website` },
      about: { '@id': `${SITE}/#software` },
      ...(route.lastUpdated ? { dateModified: route.lastUpdated.toISOString() } : {}),
    },
    {
      '@context': 'https://schema.org',
      '@type': 'BreadcrumbList',
      itemListElement: crumbs.map((c, i) => ({ '@type': 'ListItem', position: i + 1, ...c })),
    },
  ];
  if (id === 'docs/faq' && entry.body) graph.push(faqPage(faqFrom(entry.body), url));
  for (const g of graph) head.push({ tag: 'script', attrs: { type: 'application/ld+json' }, content: ld(g) });
});
