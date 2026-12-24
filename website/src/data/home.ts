// The landing page's texts (plan decision 5). Facts as in the repository's README and guides.
import type { Lang } from './site';

export type Feature = 'guide' | 'file' | 'home' | 'people';

export const home = {
  en: {
    title: 'Fibre Recorder – records your IPTV for Fibre Tuner',
    description:
      'Fibre Recorder records your IPTV on your NAS, Raspberry Pi or Mac, whether your phone and TV are on or not. You choose and watch in Fibre Tuner. Open on GitHub.',
    status: 'Free and open source',
    headline: 'Records your TV. Even when it’s off.',
    lead: 'Fibre Recorder runs on your NAS, Raspberry Pi or Mac and records from your IPTV playlist, whether your iPhone and Apple TV are on or not. It’s the companion to Fibre Tuner: you choose in the app’s guide, and you watch in the app.',
    start: 'Get started',
    source: 'Source on GitHub',
    heroAlt: 'A small home server with a red recording light. A yellow cable leads from it to a TV.',
    companion: {
      title: 'A companion for Fibre Tuner.',
      text: 'Fibre Recorder has no screen and no app of its own. Fibre Tuner is both: it finds the recorder at home, schedules your recordings and plays them.',
      steps: [
        { title: 'Choose', text: 'Tap a programme in Fibre Tuner’s guide, or record what you’re watching right now.' },
        { title: 'Record', text: 'The recorder fetches the stream itself, at home, at the right time. Your devices can sleep.' },
        { title: 'Watch', text: 'On iPhone, iPad, Mac and Apple TV, even while it’s still recording. Start on one device and carry on where you left off on another.' },
      ],
      link: 'More about Fibre Tuner',
      needs: 'Works with Fibre Tuner 1.0.3 or later. To continue on another device, you need Fibre Tuner 1.0.4 and Fibre Recorder 0.2.0, or later.',
    },
    features: {
      title: 'Small, quiet, and yours.',
      items: [
        { icon: 'guide', title: 'Follows the guide', text: 'Takes your playlist and XMLTV guide, and follows the guide when a programme moves or runs late.' },
        { icon: 'file', title: 'Ordinary files', text: 'Saves MP4 files that also play elsewhere, in a folder you choose.' },
        { icon: 'home', title: 'Stays at home', text: 'Runs on your own device. No account and no cloud: recordings and settings stay there, for your own apps.' },
        { icon: 'people', title: 'For the whole household', text: 'Everyone connects their own app: you let them in from yours, or with a code. Everyone sees and can delete all recordings, or has only their own if you prefer.' },
      ] as { icon: Feature; title: string; text: string }[],
    },
    where: {
      title: 'Where does it run?',
      text: 'On any computer that’s on when the programme is: a NAS with Docker, a Raspberry Pi with a 64-bit system, a Linux server or a Mac that stays awake.',
      items: [
        { name: 'Docker', text: 'Synology and other NAS, Linux, Raspberry Pi', page: 'docker.md' },
        { name: 'Mac', text: 'Apple silicon and Intel', page: 'mac.md' },
        { name: 'Linux', text: 'With systemd, without Docker', page: 'linux.md' },
      ],
      agent: 'An AI agent can install it for you, with updates and backups: it has a guide of its own.',
    },
    channels: {
      title: 'Where do the channels come from?',
      answer: 'From your playlist.',
      text: 'Like Fibre Tuner, the recorder comes with no channels. It records from the M3U playlist and XMLTV guide your TV provider gives you, or from your own server.',
    },
    open: {
      title: 'Open on GitHub.',
      text: 'The source, the releases, the full guides and the API are on GitHub. Found a bug or missing something? Open an issue.',
      link: 'Go to GitHub',
    },
  },
  de: {
    title: 'Fibre Recorder – nimmt dein IPTV für Fibre Tuner auf',
    description:
      'Fibre Recorder nimmt dein IPTV auf deinem NAS, Raspberry Pi oder Mac auf, ob dein iPhone und Fernseher an sind oder nicht. Auswählen und anschauen tust du in Fibre Tuner. Offen auf GitHub.',
    status: 'Kostenlos und Open Source',
    headline: 'Nimmt dein Fernsehen auf. Auch wenn es aus ist.',
    lead: 'Fibre Recorder läuft auf deinem NAS, Raspberry Pi oder Mac und nimmt aus deiner IPTV-Playlist auf, ob dein iPhone und Apple TV an sind oder nicht. Er ist der Begleiter zu Fibre Tuner: Du wählst im Programmguide der App aus, und du schaust in der App.',
    start: 'Loslegen',
    source: 'Quellcode auf GitHub',
    heroAlt: 'Ein kleiner Heimserver mit einem roten Aufnahmelicht. Ein gelbes Kabel führt von ihm zu einem Fernseher.',
    companion: {
      title: 'Der Begleiter zu Fibre Tuner.',
      text: 'Fibre Recorder hat keinen Bildschirm und keine eigene App. Fibre Tuner ist beides: Die App findet den Recorder zu Hause, plant deine Aufnahmen und spielt sie ab.',
      steps: [
        { title: 'Auswählen', text: 'Tipp im Programmguide von Fibre Tuner auf eine Sendung, oder nimm auf, was du gerade schaust.' },
        { title: 'Aufnehmen', text: 'Der Recorder holt den Stream selbst, zu Hause, zur richtigen Zeit. Deine Geräte dürfen schlafen.' },
        { title: 'Anschauen', text: 'Auf iPhone, iPad, Mac und Apple TV, auch schon während der Aufnahme. Fang auf einem Gerät an und schau auf einem anderen an derselben Stelle weiter.' },
      ],
      link: 'Mehr über Fibre Tuner',
      needs: 'Klappt mit Fibre Tuner ab Version 1.0.3. Zum Weiterschauen auf einem anderen Gerät brauchst du Fibre Tuner ab 1.0.4 und Fibre Recorder ab 0.2.0.',
    },
    features: {
      title: 'Klein, leise und deiner.',
      items: [
        { icon: 'guide', title: 'Folgt dem Programm', text: 'Nimmt deine Playlist und deinen XMLTV-Guide und folgt dem Guide, wenn eine Sendung sich verschiebt oder überzieht.' },
        { icon: 'file', title: 'Ganz normale Dateien', text: 'Speichert MP4-Dateien, die auch anderswo laufen, in einem Ordner deiner Wahl.' },
        { icon: 'home', title: 'Bleibt zu Hause', text: 'Läuft auf deinem eigenen Gerät. Kein Konto und keine Cloud: Aufnahmen und Einstellungen bleiben dort, für deine eigenen Apps.' },
        { icon: 'people', title: 'Für den ganzen Haushalt', text: 'Alle verbinden ihre eigene App: Du lässt sie von deiner aus herein oder mit einem Code. Alle sehen und löschen alle Aufnahmen, oder haben auf Wunsch nur ihre eigenen.' },
      ] as { icon: Feature; title: string; text: string }[],
    },
    where: {
      title: 'Wo läuft er?',
      text: 'Auf jedem Computer, der an ist, wenn die Sendung läuft: einem NAS mit Docker, einem Raspberry Pi mit 64-Bit-System, einem Linux-Server oder einem Mac, der wach bleibt.',
      items: [
        { name: 'Docker', text: 'Synology und andere NAS, Linux, Raspberry Pi', page: 'docker.md' },
        { name: 'Mac', text: 'Apple Silicon und Intel', page: 'mac.md' },
        { name: 'Linux', text: 'Mit systemd, ohne Docker', page: 'linux.md' },
      ],
      agent: 'Auch ein KI-Agent kann ihn für dich installieren, mit Updates und Backups: Für ihn gibt es eine eigene Anleitung.',
    },
    channels: {
      title: 'Woher kommen die Sender?',
      answer: 'Aus deiner Playlist.',
      text: 'Wie Fibre Tuner bringt der Recorder keine Sender mit. Er nimmt aus der M3U-Playlist und dem XMLTV-Guide auf, die dir dein TV-Anbieter gibt, oder von deinem eigenen Server.',
    },
    open: {
      title: 'Offen auf GitHub.',
      text: 'Der Quellcode, die Versionen, die ausführlichen Anleitungen und die API liegen auf GitHub. Einen Fehler gefunden oder etwas fehlt? Schreib ein Issue.',
      link: 'Zu GitHub',
    },
  },
} satisfies Record<Lang, unknown>;
