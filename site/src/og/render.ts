// Social share images (1200x630), drawn at build time with satori and sharp.
// Fonts are embedded, so the images look the same on every machine.
import satori from 'satori';
import sharp from 'sharp';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { join } from 'node:path';

// Paths from the site folder: this module is bundled before it runs.
const require = createRequire(join(process.cwd(), 'package.json'));
const font = (pkg: string, file: string) => readFileSync(require.resolve(`${pkg}/files/${file}`));
const FONTS = [
  { name: 'Inter', data: font('@fontsource/inter', 'inter-latin-400-normal.woff'), weight: 400 as const, style: 'normal' as const },
  { name: 'Inter', data: font('@fontsource/inter', 'inter-latin-600-normal.woff'), weight: 600 as const, style: 'normal' as const },
  { name: 'Bricolage', data: font('@fontsource/bricolage-grotesque', 'bricolage-grotesque-latin-800-normal.woff'), weight: 800 as const, style: 'normal' as const },
  { name: 'Mono', data: font('@fontsource/jetbrains-mono', 'jetbrains-mono-latin-500-normal.woff'), weight: 500 as const, style: 'normal' as const },
];
const LOGO = 'data:image/svg+xml;base64,' + readFileSync(join(process.cwd(), 'src/assets/logo.svg')).toString('base64');

export const OG = { width: 1200, height: 630 };

// A tiny hyperscript, so this file needs no JSX.
type Node = { type: string; props: Record<string, unknown> };
const h = (type: string, style: Record<string, unknown>, ...children: (Node | string | null | false)[]): Node => ({
  type,
  props: { style: { display: 'flex', ...style }, children: children.filter(Boolean) },
});
const img = (src: string, size: number): Node => ({ type: 'img', props: { src, width: size, height: size } });

// Satori sizes boxes without their padding, so the content box is sized exactly.
const frame = (...children: Node[]) =>
  h(
    'div',
    {
      width: OG.width, height: OG.height, padding: '60px 72px', boxSizing: 'border-box', flexDirection: 'column', justifyContent: 'space-between',
      backgroundColor: '#0B1220', color: '#F1F5F9', fontFamily: 'Inter',
      backgroundImage: 'radial-gradient(circle at 82% 18%, rgba(99,102,241,0.38), transparent 46%), radial-gradient(circle at 12% 100%, rgba(34,211,238,0.26), transparent 50%)',
    },
    ...children,
  );
const brand = (right?: Node) =>
  h('div', { alignItems: 'center', justifyContent: 'space-between', width: '100%' },
    h('div', { alignItems: 'center', gap: 16 }, img(LOGO, 64), h('div', { fontFamily: 'Bricolage', fontSize: 40, letterSpacing: -1 }, 'leash')),
    right ?? null,
  );
const pill = (text: string, accent = false) =>
  h('div', {
    alignItems: 'center', padding: '10px 22px', borderRadius: 999, fontSize: 24, fontWeight: 600,
    border: `1.5px solid ${accent ? 'rgba(34,211,238,0.7)' : 'rgba(148,163,184,0.35)'}`,
    backgroundColor: accent ? 'rgba(34,211,238,0.12)' : 'rgba(15,23,42,0.6)', color: accent ? '#A5F3FC' : '#CBD5E1',
  }, text);
const footer = (left: string) =>
  h('div', { alignItems: 'center', justifyContent: 'space-between', width: '100%', fontSize: 24, color: '#94A3B8' },
    h('div', { fontFamily: 'Mono' }, left),
    h('div', { gap: 12 }, pill('Open source'), pill('v1.0', true)),
  );

async function png(tree: Node) {
  const svg = await satori(tree as never, { ...OG, fonts: FONTS });
  return sharp(Buffer.from(svg)).png({ compressionLevel: 9 }).toBuffer();
}

/** The home page's image: Leash 1.0. */
export function homeImage() {
  return png(
    frame(
      brand(pill('Kubernetes operator')),
      h('div', { flexDirection: 'column', gap: 22 },
        h('div', { fontFamily: 'Bricolage', fontSize: 92, lineHeight: 1, letterSpacing: -3, flexWrap: 'wrap' },
          'Put your AI agents on a ',
          h('span', { backgroundImage: 'linear-gradient(90deg, #22D3EE, #6366F1)', backgroundClip: 'text', color: 'transparent' }, 'leash.'),
        ),
        h('div', { fontSize: 32, color: '#94A3B8', lineHeight: 1.35, maxWidth: 980 },
          'Egress allowlists, token budgets, human approval for risky tools, scoped Vault credentials and a kill switch.'),
      ),
      footer('leash.simplyzee.dev'),
    ),
  );
}

/** A docs page's image: its section, title and description. */
export function docImage(o: { section: string; title: string; description?: string }) {
  const size = o.title.length > 34 ? 68 : 82;
  const desc = o.description && o.description.length > 150 ? o.description.slice(0, 147).replace(/\s+\S*$/, '') + '…' : o.description;
  return png(
    frame(
      brand(h('div', { fontFamily: 'Mono', fontSize: 24, color: '#22D3EE', letterSpacing: 2 }, `DOCS · ${o.section.toUpperCase()}`)),
      h('div', { flexDirection: 'column', gap: 22 },
        h('div', { fontFamily: 'Bricolage', fontSize: size, lineHeight: 1.02, letterSpacing: -2, maxWidth: 1040 }, o.title),
        desc ? h('div', { fontSize: 30, color: '#94A3B8', lineHeight: 1.4, maxWidth: 1000 }, desc) : null,
      ),
      footer(`leash.simplyzee.dev/docs`),
    ),
  );
}
