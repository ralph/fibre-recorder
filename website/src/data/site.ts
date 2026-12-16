// The site's pages, links and labels per language (as on the Fibre Tuner site). Every page names its `ref`; the
// switch, the hreflang links and the sitemap find its twin here.
export type Lang = 'en' | 'de';
export type Ref = 'home' | 'docs';

export const routes: Record<Ref, Record<Lang, string>> = {
  home: { en: '/en/', de: '/de/' },
  docs: { en: '/en/docs/', de: '/de/anleitung/' },
};

export const other = (lang: Lang): Lang => (lang === 'de' ? 'en' : 'de');

// The legal notice and the privacy policy are the Fibre Tuner site's: one provider for both sites, and its
// privacy policy covers this site (plan decision 3).
const tuner = 'https://fibretuner.saltybytes.de';
export const tunerURL = { en: `${tuner}/en/`, de: `${tuner}/de/` };
export const legalURL = { en: `${tuner}/en/legal/`, de: `${tuner}/de/impressum/` };
export const privacyURL = { en: `${tuner}/en/privacy/`, de: `${tuner}/de/datenschutz/` };

// Same App Store ID as on the Fibre Tuner site: one app for iPhone, iPad, Mac and Apple TV.
export const appStoreURL = 'https://apps.apple.com/app/id6842379116';

export const repoURL = 'https://github.com/ralph/fibre-recorder';
/** A guide in the repository's docs/guide, e.g. `docker.md`, optionally with `#anchor`. */
export const guideURL = (page: string) => `${repoURL}/blob/main/docs/guide/${page}`;

export const labels = {
  en: {
    name: 'English',
    skip: 'Skip to content',
    nav: 'Main',
    footerNav: 'Footer',
    language: 'Language',
    docs: 'Guide',
    github: 'GitHub',
    tuner: 'Fibre Tuner',
    privacy: 'Privacy policy',
    legal: 'Legal notice',
    appStore: 'Download Fibre Tuner on the App Store',
    trademark:
      'Apple, iPhone, iPad, Mac and Apple TV are trademarks of Apple Inc., registered in the U.S. and other countries. App Store is a service mark of Apple Inc. Docker is a trademark of Docker, Inc. Synology is a trademark of Synology Inc. Raspberry Pi is a trademark of Raspberry Pi Ltd.',
  },
  de: {
    name: 'Deutsch',
    skip: 'Zum Inhalt',
    nav: 'Hauptmenü',
    footerNav: 'Fußzeile',
    language: 'Sprache',
    docs: 'Anleitung',
    github: 'GitHub',
    tuner: 'Fibre Tuner',
    privacy: 'Datenschutz',
    legal: 'Impressum',
    appStore: 'Fibre Tuner im App Store laden',
    trademark:
      'Apple, iPhone, iPad, Mac und Apple TV sind Marken der Apple Inc., die in den USA und weiteren Ländern eingetragen sind. App Store ist eine Dienstleistungsmarke der Apple Inc. Docker ist eine Marke der Docker, Inc. Synology ist eine Marke der Synology Inc. Raspberry Pi ist eine Marke der Raspberry Pi Ltd.',
  },
} as const;
