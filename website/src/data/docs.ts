// The guide page's texts (plan decision 6): the short way through, with the full guides on GitHub for the steps.
// Facts as in the repository's docs/guide; when one changes there, change it here too.
import type { Lang } from './site';

/** A part of a paragraph: text, `code`, or a link to a guide on GitHub (`docker.md#pair-fibre-tuner`). */
export type Run = string | { code: string } | { text: string; guide: string };
export type Section = { id: string; title: string; body: Run[][]; code?: string; list?: Run[][] };

export const docs = {
  en: {
    title: 'Guide',
    description: 'How to install Fibre Recorder on a NAS, Raspberry Pi, Mac or Linux server, pair Fibre Tuner and record.',
    lead: 'The short way through. The full guides, with every step, are on GitHub.',
    contents: 'On this page',
    sections: [
      {
        id: 'needs',
        title: 'What you need',
        body: [],
        list: [
          ['A computer that’s on when the programme is: a NAS with Docker, a Raspberry Pi with a 64-bit system, a Linux server or a Mac that stays awake.'],
          ['Your M3U playlist and an XMLTV guide if you want to record from the guide. Both come from your TV provider or your own server.'],
          ['Fibre Tuner 1.0.3 or later on your iPhone, iPad, Mac or Apple TV, to choose and to watch.'],
        ],
      },
      {
        id: 'install',
        title: 'Install',
        body: [['Pick the guide for your computer:']],
        list: [
          [{ text: 'Docker', guide: 'docker.md' }, ': Synology (DSM 7.4 or later) and other NAS, Linux, Raspberry Pi. 64-bit Intel and ARM.'],
          [{ text: 'Mac', guide: 'mac.md' }, ': runs in the background whenever you’re signed in.'],
          [{ text: 'Linux without Docker', guide: 'linux.md' }, ': with systemd and ffmpeg 9.1 or later.'],
          [{ text: 'With an AI agent', guide: 'agents.md' }, ': a runbook it follows step by step, including nightly updates and backups. It never asks for your passwords.'],
        ],
      },
      {
        id: 'pair',
        title: 'Pair Fibre Tuner',
        body: [
          ['When the recorder starts and no device is paired yet, its log has a pairing code. Enter it in Fibre Tuner. The code is valid for five minutes and works once. For another one, run this with Docker, or the second line on a Mac (Linux: see its ', { text: 'guide', guide: 'linux.md' }, '):'],
        ],
        code: 'docker exec fibre-recorder fibre-recorder pair\nfibre-recorder pair',
        list: [
          ['Fibre Tuner finds the recorder on your network by itself. If it doesn’t, enter its address, e.g. ', { code: '192.168.1.5:8080' }, '.'],
          ['Paired once, it works on all your devices with the same iCloud account.'],
          ['Others in your household pair their own app, each with a name of their own. Their app asks to be let in and shows a number: type it in the app on one of your devices. A code works as well. Everybody sees, plays and deletes all recordings, unless you set ', { text: 'recording.separate', guide: 'configuration.md#recording' }, '.'],
          ['Set up for access from the internet (', { code: 'exposure = "internet"' }, '), the recorder doesn’t announce itself and puts no code in its log: run the command, and enter the address. Over a VPN, everything stays as at home.'],
        ],
      },
      {
        id: 'record',
        title: 'Record and watch',
        body: [
          ['In Fibre Tuner, choose a programme in the guide, or record the channel you’re watching for a while. The recorder starts on time and follows the guide if the programme moves or runs late. Watch the recording in the app, even while it’s still running.'],
          ['The recorder remembers how far you’ve watched, so you can carry on at the same place on your other devices. Everyone in the household has their own place. This needs Fibre Tuner 1.0.4 and Fibre Recorder 0.2.0, or later.'],
          ['If a channel sends subtitles as WebVTT, as many HLS streams do, the recorder keeps them. Once the recording is finished, you can turn them on in the player. This needs Fibre Recorder 0.3.0 or later. Teletext and DVB subtitles aren’t recorded.'],
          ['Recordings are ordinary MP4 files in the folder you chose, so other players can open them as well.'],
        ],
      },
      {
        id: 'settings',
        title: 'Settings',
        body: [
          ['The first start writes ', { code: 'fibre-recorder.toml' }, ' with every setting and its default. Change it and restart the recorder. All settings are in ', { text: 'Configuration', guide: 'configuration.md' }, '.'],
        ],
      },
      {
        id: 'updates',
        title: 'Updates and backup',
        body: [
          ['With Docker, ', { code: 'update.sh' }, ' comes with every release. Run it once a day as a scheduled task: it installs a new version only when nothing is being recorded and nothing starts within 15 minutes. That needs a tag in ', { code: 'compose.yaml' }, ' that moves on, such as ', { code: 'latest' }, '; with a fixed version, nothing changes. See ', { text: 'Updates', guide: 'docker.md#updates' }, ' and ', { text: 'Backup', guide: 'backup.md' }, '.'],
        ],
      },
      {
        id: 'away',
        title: 'Away from home',
        body: [
          ['You don’t need this to watch at home. From outside, a VPN is best, e.g. Tailscale or your router’s: nothing about the recorder changes, and nobody else can reach it. A reverse proxy with https works too; read ', { text: 'Security', guide: 'security.md' }, ' first. Never forward a port of your router to the recorder. By default it refuses everything from the internet, but only as long as it sees who is really calling, which some Docker setups hide. See ', { text: 'Access from the internet', guide: 'internet.md' }, '.'],
        ],
      },
      {
        id: 'api',
        title: 'Without an app',
        body: [
          ['The recorder has an HTTP API, described in ', { text: 'Without an app', guide: 'api.md' }, '. Fibre Tuner uses the same one.'],
        ],
      },
    ] satisfies Section[],
    help: { title: 'Something doesn’t work?', troubleshooting: 'Docker troubleshooting', text: 'Look at the recorder’s log first: it says what it’s missing. The Docker guide lists what else to check. If that doesn’t help, open an issue on GitHub.', link: 'Open an issue', guide: 'docker.md#if-something-is-wrong' },
  },
  de: {
    title: 'Anleitung',
    description: 'So installierst du Fibre Recorder auf einem NAS, Raspberry Pi, Mac oder Linux-Server, verbindest Fibre Tuner und nimmst auf.',
    lead: 'Der kurze Weg. Die ausführlichen Anleitungen mit jedem Schritt liegen auf GitHub, auf Englisch.',
    contents: 'Auf dieser Seite',
    sections: [
      {
        id: 'needs',
        title: 'Was du brauchst',
        body: [],
        list: [
          ['Einen Computer, der an ist, wenn die Sendung läuft: ein NAS mit Docker, einen Raspberry Pi mit 64-Bit-System, einen Linux-Server oder einen Mac, der wach bleibt.'],
          ['Deine M3U-Playlist und einen XMLTV-Guide, wenn du aus dem Programm aufnehmen willst. Beides bekommst du von deinem TV-Anbieter oder deinem eigenen Server.'],
          ['Fibre Tuner ab Version 1.0.3 auf deinem iPhone, iPad, Mac oder Apple TV, zum Auswählen und Anschauen.'],
        ],
      },
      {
        id: 'install',
        title: 'Installieren',
        body: [['Nimm die Anleitung für deinen Computer:']],
        list: [
          [{ text: 'Docker', guide: 'docker.md' }, ': Synology (ab DSM 7.4) und andere NAS, Linux, Raspberry Pi. 64-Bit Intel und ARM.'],
          [{ text: 'Mac', guide: 'mac.md' }, ': läuft im Hintergrund, solange du angemeldet bist.'],
          [{ text: 'Linux ohne Docker', guide: 'linux.md' }, ': mit systemd und ffmpeg ab 9.1.'],
          [{ text: 'Mit einem KI-Agenten', guide: 'agents.md' }, ': eine Anleitung, die er Schritt für Schritt abarbeitet, mit nächtlichen Updates und Backups. Nach deinen Passwörtern fragt er nie.'],
        ],
      },
      {
        id: 'pair',
        title: 'Fibre Tuner verbinden',
        body: [
          ['Ist noch kein Gerät verbunden, schreibt der Recorder beim Start einen Code in sein Log. Gib ihn in Fibre Tuner ein. Der Code gilt fünf Minuten und nur einmal. Für einen neuen nimm mit Docker die erste Zeile, auf dem Mac die zweite (Linux: siehe die ', { text: 'Anleitung', guide: 'linux.md' }, '):'],
        ],
        code: 'docker exec fibre-recorder fibre-recorder pair\nfibre-recorder pair',
        list: [
          ['Fibre Tuner findet den Recorder in deinem Netzwerk von selbst. Wenn nicht, gib seine Adresse ein, etwa ', { code: '192.168.1.5:8080' }, '.'],
          ['Einmal verbunden, klappt es auf allen deinen Geräten mit demselben iCloud-Account.'],
          ['Andere in deinem Haushalt verbinden ihre eigene App, jede mit eigenem Namen. Ihre App bittet um Einlass und zeigt eine Zahl: Tipp sie in der App auf einem deiner Geräte ein. Ein Code geht auch. Alle sehen, spielen und löschen alle Aufnahmen, außer du stellst ', { text: 'recording.separate', guide: 'configuration.md#recording' }, ' ein.'],
          ['Ist der Recorder für den Zugang aus dem Internet eingerichtet (', { code: 'exposure = "internet"' }, '), meldet er sich nicht im Netzwerk und schreibt keinen Code ins Log: Nimm den Befehl, und gib die Adresse ein. Über ein VPN bleibt alles wie zu Hause.'],
        ],
      },
      {
        id: 'record',
        title: 'Aufnehmen und anschauen',
        body: [
          ['Wähl in Fibre Tuner eine Sendung im Programmguide aus, oder nimm den Sender, den du gerade schaust, eine Weile auf. Der Recorder fängt pünktlich an und folgt dem Guide, wenn die Sendung sich verschiebt oder überzieht. Die Aufnahme schaust du in der App, auch schon während sie läuft.'],
          ['Der Recorder merkt sich, wie weit du geschaut hast. So schaust du auf deinen anderen Geräten an derselben Stelle weiter. Jede Person im Haushalt hat ihre eigene Stelle. Dafür brauchst du Fibre Tuner ab 1.0.4 und Fibre Recorder ab 0.2.0.'],
          ['Schickt ein Sender Untertitel als WebVTT mit, wie viele HLS-Streams, nimmt der Recorder sie mit auf. Sobald die Aufnahme fertig ist, kannst du sie im Player einschalten. Dafür brauchst du Fibre Recorder ab 0.3.0. Videotext- und DVB-Untertitel werden nicht aufgenommen.'],
          ['Aufnahmen sind ganz normale MP4-Dateien in dem Ordner, den du gewählt hast. Andere Player öffnen sie also auch.'],
        ],
      },
      {
        id: 'settings',
        title: 'Einstellungen',
        body: [
          ['Der erste Start schreibt ', { code: 'fibre-recorder.toml' }, ' mit jeder Einstellung und ihrem Standardwert. Ändere sie und starte den Recorder neu. Alle Einstellungen stehen unter ', { text: 'Configuration', guide: 'configuration.md' }, '.'],
        ],
      },
      {
        id: 'updates',
        title: 'Updates und Backup',
        body: [
          ['Mit Docker kommt zu jeder Version ', { code: 'update.sh' }, ' mit. Lass es einmal am Tag als geplante Aufgabe laufen: Es installiert eine neue Version nur, wenn gerade nichts aufgenommen wird und in den nächsten 15 Minuten nichts anfängt. Dafür braucht ', { code: 'compose.yaml' }, ' einen Tag, der weiterzieht, etwa ', { code: 'latest' }, '; mit einer festen Version ändert sich nichts. Siehe ', { text: 'Updates', guide: 'docker.md#updates' }, ' und ', { text: 'Backup', guide: 'backup.md' }, '.'],
        ],
      },
      {
        id: 'away',
        title: 'Von unterwegs',
        body: [
          ['Zu Hause brauchst du das nicht. Von draußen geht es am besten über ein VPN, etwa Tailscale oder das deines Routers: Am Recorder ändert sich nichts, und niemand sonst erreicht ihn. Ein Reverse Proxy mit https geht auch; lies vorher ', { text: 'Security', guide: 'security.md' }, '. Gib nie einen Port deines Routers an den Recorder frei. Von sich aus lehnt er alles aus dem Internet ab, aber nur, solange er sieht, wer wirklich anfragt, und manche Docker-Einrichtungen verbergen das. Siehe ', { text: 'Access from the internet', guide: 'internet.md' }, '.'],
        ],
      },
      {
        id: 'api',
        title: 'Ohne App',
        body: [
          ['Der Recorder hat eine HTTP-API, beschrieben unter ', { text: 'Without an app', guide: 'api.md' }, '. Fibre Tuner nutzt dieselbe.'],
        ],
      },
    ] satisfies Section[],
    help: { title: 'Etwas klappt nicht?', troubleshooting: 'Docker: Fehler finden', text: 'Schau zuerst ins Log des Recorders: Dort steht, was ihm fehlt. Was du sonst prüfen kannst, steht in der Docker-Anleitung. Hilft das nicht, schreib ein Issue auf GitHub.', link: 'Issue schreiben', guide: 'docker.md#if-something-is-wrong' },
  },
} satisfies Record<Lang, unknown>;
