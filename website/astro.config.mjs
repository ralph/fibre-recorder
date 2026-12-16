// Fibre Recorder's website (docs/plans/2026-12-16-website.md). Static output; .github/workflows/website.yml builds
// it and publishes dist/ to GitHub Pages.
import { defineConfig } from 'astro/config';
import tailwindcss from '@tailwindcss/vite';

export default defineConfig({
  site: 'https://recorder.saltybytes.de',
  trailingSlash: 'always',
  build: { format: 'directory' },
  devToolbar: { enabled: false },
  vite: { plugins: [tailwindcss()] },
});
