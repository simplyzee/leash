// The home page's share image.
import type { APIRoute } from 'astro';
import { homeImage } from '../og/render';

export const GET: APIRoute = async () =>
  new Response(new Uint8Array(await homeImage()), { headers: { 'Content-Type': 'image/png' } });
