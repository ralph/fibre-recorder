# Website

https://recorder.saltybytes.de, built with Astro and Tailwind v4 (`docs/plans/2026-12-16-website.md`).

- `npm install`, then `npm run dev` for a local server at http://localhost:4321.
- `npm run build` writes the site to `dist/`.
- Texts live in `src/data/`:
  - `home.ts`: the landing page.
  - `docs.ts`: the guide page. It sums up `docs/guide` and links there: when a guide changes, check it.
  - `site.ts`: labels and URLs.
- The legal notice and the privacy policy are on the Fibre Tuner site; the footer links there.

Merging a change to main publishes it: `.github/workflows/website.yml` builds the site and deploys it to GitHub
Pages.
