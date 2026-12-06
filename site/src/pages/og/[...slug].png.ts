// One share image per docs page, at /og/<docs id>.png (e.g. /og/docs/egress.png).
import type { APIRoute, GetStaticPaths } from 'astro';
import { getCollection } from 'astro:content';
import { docImage } from '../../og/render';
import { sectionOf } from '../../sidebar.mjs';

export const getStaticPaths = (async () =>
  (await getCollection('docs')).map((entry) => ({ params: { slug: entry.id }, props: { entry } }))) satisfies GetStaticPaths;

export const GET: APIRoute = async ({ props }) => {
  const { entry } = props as { entry: Awaited<ReturnType<typeof getCollection<'docs'>>>[number] };
  const png = await docImage({ section: sectionOf(entry.id), title: entry.data.title, description: entry.data.description });
  return new Response(new Uint8Array(png), { headers: { 'Content-Type': 'image/png' } });
};
