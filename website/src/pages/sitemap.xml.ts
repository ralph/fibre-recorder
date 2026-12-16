// The sitemap: every page with its twin in the other language (as on the Fibre Tuner site).
import type { APIRoute } from 'astro';
import { routes } from '../data/site';

export const GET: APIRoute = ({ site }) => {
  const url = (path: string) => new URL(path, site).href;
  const entries = Object.values(routes).flatMap((twins) =>
    Object.values(twins).map((path) => {
      const alternates = Object.entries(twins)
        .map(([lang, twin]) => `    <xhtml:link rel="alternate" hreflang="${lang}" href="${url(twin)}"/>`)
        .join('\n');
      return `  <url>\n    <loc>${url(path)}</loc>\n${alternates}\n  </url>`;
    }),
  );
  const xml = `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:xhtml="http://www.w3.org/1999/xhtml">
${entries.join('\n')}
</urlset>
`;
  return new Response(xml, { headers: { 'Content-Type': 'application/xml' } });
};
