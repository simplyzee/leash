// Shared SEO and AEO data: the site's facts, schema.org JSON-LD and helpers.
export const SITE = 'https://leash.simplyzee.dev';
export const REPO = 'https://github.com/simplyzee/leash';
export const NAME = 'Leash';
export const TAGLINE = 'Guardrails for AI agents in Kubernetes';
export const SUMMARY =
  'Leash is an open-source Kubernetes operator that decides where your AI agents can reach, what they can spend and which tools they can run. Risky calls wait for a human. One switch stops everything.';

export const author = { '@type': 'Person', name: 'Zee McSparron', url: 'https://simplyzee.dev' };

/** Markdown to plain text, for descriptions and JSON-LD answers. */
export function plain(md: string) {
  // Strip HTML outside inline code only: `<provider>` is text, not a tag.
  md = md.split(/(`[^`]*`)/).map((part, i) => (i % 2 ? part : part.replace(/<\/?[a-zA-Z][^>]*>/g, ''))).join('');
  return md
    .replace(/```[\s\S]*?```/g, '')
    .replace(/!\[[^\]]*\]\([^)]*\)/g, '')
    .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/`([^`]+)`/g, '$1')
    .replace(/\*\*([^*]+)\*\*/g, '$1')
    .replace(/(^|\s)_([^_]+)_/g, '$1$2')
    .replace(/^:::.*$/gm, '')
    .replace(/\s+/g, ' ')
    .trim();
}

/** The questions and answers in a markdown page made of `### Question` headings. */
export function faqFrom(body: string) {
  const out: { q: string; a: string }[] = [];
  const parts = body.split(/^### /m).slice(1);
  for (const p of parts) {
    const nl = p.indexOf('\n');
    const q = p.slice(0, nl).trim();
    const a = plain(p.slice(nl + 1).split(/^## /m)[0]);
    if (q && a) out.push({ q, a });
  }
  return out;
}

export const faqPage = (items: { q: string; a: string }[], url: string) => ({
  '@context': 'https://schema.org',
  '@type': 'FAQPage',
  url,
  mainEntity: items.map(({ q, a }) => ({ '@type': 'Question', name: q, acceptedAnswer: { '@type': 'Answer', text: a } })),
});

export const software = (version: string) => ({
  '@context': 'https://schema.org',
  '@type': 'SoftwareApplication',
  '@id': `${SITE}/#software`,
  name: NAME,
  alternateName: 'Leash operator',
  description: SUMMARY,
  url: `${SITE}/`,
  image: `${SITE}/og.png`,
  applicationCategory: 'DeveloperApplication',
  applicationSubCategory: 'Kubernetes operator',
  operatingSystem: 'Kubernetes 1.30+',
  softwareVersion: version.replace(/^v/, ''),
  license: 'https://www.apache.org/licenses/LICENSE-2.0',
  isAccessibleForFree: true,
  offers: { '@type': 'Offer', price: '0', priceCurrency: 'USD' },
  downloadUrl: `${REPO}/releases/latest`,
  installUrl: `${SITE}/docs/install/`,
  softwareHelp: { '@type': 'WebPage', url: `${SITE}/docs/` },
  releaseNotes: `${REPO}/releases/tag/${version}`,
  author,
  keywords:
    'AI agents, Kubernetes, guardrails, LLM gateway, MCP, Model Context Protocol, egress allowlist, Cilium, NetworkPolicy, HashiCorp Vault, token budget, human approval, kill switch, OpenTelemetry',
  featureList: [
    'Egress allowlists by domain name (Cilium) or NetworkPolicy',
    'A model gateway that holds provider keys: OpenAI, Anthropic, Google Gemini, Amazon Bedrock, Azure OpenAI',
    'Daily token and dollar budgets, and rate limits',
    'MCP tool rules: allow, deny or hold for human approval in Slack or kubectl',
    'Secret redaction in tool results',
    'Short-lived, scoped HashiCorp Vault credentials per agent',
    'A kill switch that freezes every agent at once',
    'Audit trail, Prometheus metrics and OpenTelemetry traces',
  ],
});

export const sourceCode = {
  '@context': 'https://schema.org',
  '@type': 'SoftwareSourceCode',
  name: NAME,
  codeRepository: REPO,
  programmingLanguage: 'Go',
  runtimePlatform: 'Kubernetes',
  license: 'https://www.apache.org/licenses/LICENSE-2.0',
  targetProduct: { '@id': `${SITE}/#software` },
  author,
};

export const website = {
  '@context': 'https://schema.org',
  '@type': 'WebSite',
  '@id': `${SITE}/#website`,
  name: NAME,
  url: `${SITE}/`,
  description: TAGLINE,
  publisher: author,
  potentialAction: {
    '@type': 'SearchAction',
    target: { '@type': 'EntryPoint', urlTemplate: `${SITE}/docs/?search={search_term_string}` },
    'query-input': 'required name=search_term_string',
  },
};

export const film = {
  '@context': 'https://schema.org',
  '@type': 'VideoObject',
  name: 'Leash 1.0: guardrails for AI agents, in 105 seconds',
  description:
    'Why AI agents need guardrails, and how Leash gives them: egress allowlists, a model gateway with budgets, MCP tool rules and human approval, scoped Vault credentials, tracing and a kill switch.',
  thumbnailUrl: [`${SITE}/film/leash-1.0-poster.jpg`, `${SITE}/og.png`],
  uploadDate: '2026-12-06T16:30:00+00:00',
  duration: 'PT1M45S',
  contentUrl: `${SITE}/film/leash-1.0.mp4`,
  embedUrl: `${SITE}/#film`,
  publisher: author,
};

export const ld = (o: unknown) => JSON.stringify(o).replace(/</g, '\\u003c');
